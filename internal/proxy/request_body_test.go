package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/testutil"
)

// Gateway Hardening II (work item f52630ed): clients compress large request
// bodies (Content-Encoding: gzip). Body reads transparently decompress so
// every downstream payload cap bounds the DECOMPRESSED size — compression
// cannot bypass the cap — with bomb guards, budget backpressure, and
// auth-before-decode ordering.

// gzippedBody compresses body at the given level.
func gzippedBody(t *testing.T, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// capturingChatUpstream records the proxy→upstream request (headers +
// body) and answers with a clean chat stream.
type capturingChatUpstream struct {
	mu     sync.Mutex
	body   string
	header http.Header
	srv    *httptest.Server
}

func newCapturingChatUpstream(t *testing.T) *capturingChatUpstream {
	t.Helper()
	c := &capturingChatUpstream{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.body = string(raw)
		c.header = r.Header.Clone()
		c.mu.Unlock()
		writeCleanChatStream(w)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *capturingChatUpstream) snapshot() (string, http.Header) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.body, c.header
}

const gzipTestBody = `{"model":"test-agent","messages":[{"role":"user","content":"compress me please, this body is fairly large so gzip helps: AAAA"}]}`

func gzipChatRequest(t *testing.T, p *Proxy, body []byte, extraHeader http.Header) (*httptest.ResponseRecorder, *Proxy) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range extraHeader {
		req.Header.Set(k, v[0])
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec, p
}

// TestGzipRequestRoundTrip pins the headline: a gzip'd /v1/chat/completions
// body round-trips end-to-end — the upstream receives the DECODED payload
// and no Content-Encoding header (the transport framing no longer
// describes the decoded body).
func TestGzipRequestRoundTrip(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	compressed := gzippedBody(t, gzipTestBody)

	rec, _ := gzipChatRequest(t, p, compressed, http.Header{"Content-Encoding": {"gzip"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body, header := up.snapshot()
	if !strings.Contains(body, "compress me please") {
		t.Fatalf("the upstream received compressed/lossy bytes:\n%s", body)
	}
	if header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding leaked upstream: %q", header.Get("Content-Encoding"))
	}
}

// TestGzipBombRejected413 pins the bomb guard: a small wire body expanding
// past the payload cap is refused with 413 payload_too_large — compression
// cannot bypass the cap.
func TestGzipBombRejected413(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL) // MaxBodyBytes = 10 MiB
	// ~64 KiB of zeros gzip to ~100 bytes and decompress to 64 MiB — past
	// both the 200x ratio (12.8 MiB) and the payload cap.
	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20))
	compressed := gzippedBody(t, strings.Repeat("\x00", 64<<20))
	_ = compressed

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bomb))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), string(infra.ErrorKindPayloadTooLarge)) {
		t.Fatalf("error kind missing: %s", rec.Body.String())
	}
}

// TestUnauthenticatedGzipBombIsUnauthorized pins the ordering: decode
// happens AFTER authentication — an unauthenticated gzip bomb 401s without
// decompressing a single byte (LiteLLM #47418 / GoModel #1259).
func TestUnauthenticatedGzipBombIsUnauthorized(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bomb))
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (auth precedes decompression): %s", rec.Code, rec.Body.String())
	}
}

// TestUnsupportedEncoding415 pins the decoder boundary: encodings without
// a decoder (zstd — the stdlib has none and dependencies require human
// authorization — deflate, brotli) are refused with 415, not decoded
// garbage.
func TestUnsupportedEncoding415(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	for _, encoding := range []string{"zstd", "deflate", "br"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(gzipTestBody))
		req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
		req.Header.Set("Content-Encoding", encoding)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("encoding %s: status = %d, want 415: %s", encoding, rec.Code, rec.Body.String())
		}
	}
}

// TestCorruptGzip400 pins the stream validation: a body that is not valid
// gzip under Content-Encoding: gzip is a 400, not a decode panic.
func TestCorruptGzip400(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader("this is not gzip at all"))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// TestDecodedBudgetBackpressure503 pins the budget backpressure: when the
// decoded-bytes budget multiplier is zeroed, any decompressed request is
// refused with 503 instead of decompressing.
func TestDecodedBudgetBackpressure503(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	prev := decodedBudgetMultiplier
	decodedBudgetMultiplier = 0
	t.Cleanup(func() { decodedBudgetMultiplier = prev })

	compressed := gzippedBody(t, gzipTestBody)
	rec, _ := gzipChatRequest(t, p, compressed, http.Header{"Content-Encoding": {"gzip"}})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 backpressure: %s", rec.Code, rec.Body.String())
	}
}

// TestIdentityEncodingUntouched pins the no-op path: no Content-Encoding
// (or identity) reads exactly as before.
func TestIdentityEncodingUntouched(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	rec, _ := gzipChatRequest(t, p, []byte(gzipTestBody), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if body, _ := up.snapshot(); !strings.Contains(body, "compress me please") {
		t.Fatalf("the identity path broke the round trip")
	}
}

// TestGzipDecodeFailureBudgetReleased pins the reservation release: a
// request whose decode fails mid-flight (bomb) must release its budget
// reservation — a follow-up request decompresses normally.
func TestGzipDecodeFailureBudgetReleased(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bomb))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if inFlight := decodedInFlight.Load(); inFlight != 0 {
		t.Fatalf("decoded budget leaked: %d bytes still reserved", inFlight)
	}
	// The next decompressed request must succeed (the budget freed).
	compressed := gzippedBody(t, gzipTestBody)
	rec2, _ := gzipChatRequest(t, p, compressed, http.Header{"Content-Encoding": {"gzip"}})
	if rec2.Code != http.StatusOK {
		t.Fatalf("follow-up status = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}
}

// TestCompressionMetricCountsDecoded pins the outcome counter.
func TestCompressionMetricCountsDecoded(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	compressed := gzippedBody(t, gzipTestBody)
	rec, _ := gzipChatRequest(t, p, compressed, http.Header{"Content-Encoding": {"gzip"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_request_compression_total{encoding="gzip", outcome="decoded"}`) {
		t.Fatalf("the decoded outcome is not counted:\n%s", buf.String())
	}
}

// TestDecodeRequestEnvelopeFramingReset pins the framing reset directly on
// the decoder (the dispatcher never forwards Content-Encoding, so the
// end-to-end pin cannot observe it): after decode, r carries no
// Content-Encoding, no Content-Length, and ContentLength -1.
func TestDecodeRequestEnvelopeFramingReset(t *testing.T) {
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	gw := gateway.New(context.Background(), *cfg, &config.SecretsConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Proxy{}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewReader(gzippedBody(t, gzipTestBody)))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Content-Length", "123")
	req.ContentLength = 123

	if herr := p.decodeRequestEnvelope(gw, httptest.NewRecorder(), req, 10<<20); herr != nil {
		t.Fatalf("decode: %v", herr)
	}
	if req.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding survived the decode")
	}
	if req.Header.Get("Content-Length") != "" {
		t.Fatalf("Content-Length survived the decode")
	}
	if req.ContentLength != -1 {
		t.Fatalf("ContentLength = %d, want -1", req.ContentLength)
	}
	// The body yields the DECODED bytes.
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read decoded: %v", err)
	}
	if !strings.Contains(string(raw), "compress me please") {
		t.Fatalf("the body is not the decoded payload: %q", string(raw)[:min(80, len(raw))])
	}
}
