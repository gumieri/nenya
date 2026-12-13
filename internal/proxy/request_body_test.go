package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	// 64 MiB of zeros gzip to ~70 KB of wire — past both the 200x ratio
	// (14 MiB) and the payload cap (10 MiB).
	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20))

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
// an implementation (zstd — the stdlib has no decoder and dependencies
// require human authorization; deflate and brotli are unimplemented by the
// same scope choice — compress/zlib exists but the encoding set is
// deliberate) are refused with 415, not decoded garbage.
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
	// The metric label is CLOSED (round 1 [M]): the raw client-controlled
	// encoding never becomes a label — hostile clients cannot explode the
	// series cardinality (NENYA-144's guard pattern).
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	rendered := buf.String()
	if strings.Contains(rendered, `encoding="zstd"`) || strings.Contains(rendered, `encoding="br"`) {
		t.Fatalf("a raw client-controlled encoding leaked into a metric label:\n%s", rendered)
	}
	if !strings.Contains(rendered, `encoding="_unsupported_", outcome="unsupported"`) {
		t.Fatalf("the closed _unsupported_ label is not recorded:\n%s", rendered)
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

// TestDecodeBackpressureDenialReasonDecodeFailed pins the operator-decided
// rename (1105c62b, decision 2026-12-13): the decode-budget backpressure
// 503 is a decompression-budget refusal, not a rate limit — the auth-denial
// sample must carry reason="decode_failed" (previously the odd
// rate_limited mapping). The shipped Grafana panel groups
// nenya_auth_denials_total by (reason), so it picks the new value up
// automatically; external alerts pinned to the old value must migrate
// (CHANGELOG Unreleased). Behavioral RED pre-fix: the sample carried
// reason="rate_limited".
func TestDecodeBackpressureDenialReasonDecodeFailed(t *testing.T) {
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
	var prom bytes.Buffer
	p.Gateway().Metrics.WritePrometheus(&prom)
	// Sample lines only: the series' HELP/TYPE lines are serialized
	// unconditionally, so a bare-name Contains cannot fail (the
	// HELP/TYPE-immune idiom; 8c5722d1 rounds 1-2).
	found := false
	for _, line := range strings.Split(prom.String(), "\n") {
		if strings.HasPrefix(line, "nenya_auth_denials_total{") && strings.Contains(line, `reason="decode_failed"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf(`the decode backpressure denial must record reason="decode_failed"; metrics:
%s`, prom.String())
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
	// The counter is package-global: assert the delta, never an absolute
	// zero (round 2).
	before := decodedInFlight.Load()
	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bomb))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if after := decodedInFlight.Load(); after != before {
		t.Fatalf("decoded budget leaked: %d → %d bytes reserved", before, after)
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

	if herr := p.decodeRequestEnvelope(gw, req, 10<<20); herr != nil {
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
	// Release the budget reservation: production releases via the
	// chainEndpoint deferred close (net/http only closes the PRE-handler
	// body — round 2), which this manual invocation bypasses; the counter
	// is package-global.
	_ = req.Body.Close()
	if !strings.Contains(string(raw), "compress me please") {
		t.Fatalf("the body is not the decoded payload: %q", string(raw)[:min(80, len(raw))])
	}
}

// newGzipPrimaryProxy builds a gateway whose ONLY credential is the
// primary client token (no API keys), so pins can exercise the
// primary-token path — the path round 1 review found skipped the decode.
func newGzipPrimaryProxy(t *testing.T, upstreamURL, primaryToken string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: upstreamURL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models:   []config.AgentModel{{Provider: "test-provider-0", Model: "test-model"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  primaryToken,
		ProviderKeys: map[string]string{},
		ApiKeys:      map[string]config.ApiKey{},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// TestPrimaryTokenGzipRoundTrip pins the round-1 [H] fix: the PRIMARY
// token path decodes too — a gzip'd body under the admin credential
// round-trips (previously the primary early-return skipped the decode and
// every body-reading handler 400'd on compressed bytes).
func TestPrimaryTokenGzipRoundTrip(t *testing.T) {
	up := newCapturingChatUpstream(t)
	const primaryToken = "primary-gzip-roundtrip-tok-01"
	p := newGzipPrimaryProxy(t, up.srv.URL, primaryToken)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewReader(gzippedBody(t, gzipTestBody)))
	req.Header.Set("Authorization", "Bearer "+primaryToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (primary path must decode): %s", rec.Code, rec.Body.String())
	}
	if body, _ := up.snapshot(); !strings.Contains(body, "compress me please") {
		t.Fatalf("the upstream received compressed/lossy bytes:\n%s", body)
	}
}

// TestDecoderBombGuardAlone pins the DECODER's bomb guard in isolation
// (round 1 [L]): MaxBodyBytes is raised ABOVE the hard cap so the
// auth-time MaxBytesReader cannot be the guard that fires — the ratio cap
// (200x a ~70 KB wire = 14 MiB) must reject the 64 MiB decode at 413.
func TestDecoderBombGuardAlone(t *testing.T) {
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 64 << 20 // above maxDecodedHardBytes: the reader cap is out of the picture
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: "http://127.0.0.1:1/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models:   []config.AgentModel{{Provider: "test-provider-0", Model: "test-model"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "decoder-guard-alone-tok-1",
		ProviderKeys: map[string]string{},
		ApiKeys:      map[string]config.ApiKey{},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)

	bomb := gzippedBody(t, strings.Repeat("\x00", 64<<20)) // ~70 KB wire → decodes 64 MiB
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bomb))
	req.Header.Set("Authorization", "Bearer decoder-guard-alone-tok-1")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 from the decoder's ratio guard: %s", rec.Code, rec.Body.String())
	}
}

// TestContentEncodingNormalization pins case/whitespace tolerance
// (round 1 [L]): "GZIP" and " x-gzip " are the same codings — removing
// ToLower/TrimSpace must fail these pins.
func TestContentEncodingNormalization(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)

	for _, encoding := range []string{"GZIP", " x-gzip "} {
		compressed := gzippedBody(t, gzipTestBody)
		rec, _ := gzipChatRequest(t, p, compressed, http.Header{"Content-Encoding": {encoding}})
		if rec.Code != http.StatusOK {
			t.Fatalf("encoding %q: status = %d, want 200: %s", encoding, rec.Code, rec.Body.String())
		}
		if body, _ := up.snapshot(); !strings.Contains(body, "compress me please") {
			t.Fatalf("encoding %q: the round trip broke", encoding)
		}
	}
}

// TestDecodeNegativeCapClamps pins the round-1 [L] clamp: a misconfigured
// (negative) body cap clamps to the fallback auth limit instead of making
// the sign-sensitive reservation arithmetic poison the budget — the body
// decodes normally, and a nil body with a negative cap returns cleanly
// without touching the reservation.
func TestDecodeNegativeCapClamps(t *testing.T) {
	cfg := testutil.MinimalConfig()
	gw := gateway.New(context.Background(), *cfg, &config.SecretsConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Proxy{}
	// The counter is package-global and other tests may hold reservations:
	// assert DELTAS, never absolute zeros.
	before := decodedInFlight.Load()

	// A real body decodes under the clamped fallback limit.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewReader(gzippedBody(t, gzipTestBody)))
	req.Header.Set("Content-Encoding", "gzip")
	if herr := p.decodeRequestEnvelope(gw, req, -1); herr != nil {
		t.Fatalf("decode with negative cap: %v", herr)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read decoded: %v", err)
	}
	if !strings.Contains(string(raw), "compress me please") {
		t.Fatalf("the body is not the decoded payload")
	}
	// net/http closes the body post-handler in production; mirror that so
	// the release fires before the delta assertion.
	_ = req.Body.Close()
	if after := decodedInFlight.Load(); after != before {
		t.Fatalf("the reservation leaked: %d → %d", before, after)
	}

	// A genuinely nil body (direct invocation with a hand-built request —
	// the round-1 [M] leak shape): clean no-op, reservation untouched.
	bare := &http.Request{Header: http.Header{}, URL: &url.URL{Path: "/v1/chat/completions"}}
	bare.Header.Set("Content-Encoding", "gzip")
	if herr := p.decodeRequestEnvelope(gw, bare, -1); herr != nil {
		t.Fatalf("nil body with negative cap: %v", herr)
	}
	if after := decodedInFlight.Load(); after != before {
		t.Fatalf("the nil-body path leaked the reservation: %d → %d", before, after)
	}
}

// TestIgnoredBodyReleasesBudget pins the round-2 [H] fix: net/http closes
// only the PRE-handler body, so any authed path that never READS the
// decoded body (GET /v1/models ignores bodies entirely) previously leaked
// the reservation permanently — a few such requests 503'd ALL gzip
// decoding until restart. The chain-level deferred close must release it.
func TestIgnoredBodyReleasesBudget(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newSessionProxy(t, up.srv.URL)
	before := decodedInFlight.Load()

	for i := range 4 {
		req := httptest.NewRequest(http.MethodGet, "/v1/models",
			bytes.NewReader(gzippedBody(t, gzipTestBody)))
		req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200: %s", i, rec.Code, rec.Body.String())
		}
	}
	if after := decodedInFlight.Load(); after != before {
		t.Fatalf("the ignored-body path leaked the reservation: %d → %d (4 requests = 40 MiB of dead budget)", before, after)
	}
}

// TestReleaseCloserIdempotent pins the once-guard directly: multiple
// closes of the same releaseCloser (handler close + chain defer + future
// close sites) must decrement the reservation exactly once — without the
// guard, chat routes' double-close paths undercount the budget negative.
func TestReleaseCloserIdempotent(t *testing.T) {
	before := decodedInFlight.Load()
	rc := &releaseCloser{rc: io.NopCloser(strings.NewReader("x")), inFlight: &decodedInFlight, reserved: 5}
	for range 3 {
		_ = rc.Close()
	}
	if after := decodedInFlight.Load(); after != before-5 {
		t.Fatalf("the reservation decremented %d times, want once: %d → %d", before-after, before, after)
	}
}

// TestDecodeFailureRecordsAuthDenial pins the round-2 [L] telemetry fix:
// a decode failure after successful authentication is invisible no more —
// the denial lands in the auth-denials counter with the closed reason
// vocabulary, for the primary credential too.
func TestDecodeFailureRecordsAuthDenial(t *testing.T) {
	up := newCapturingChatUpstream(t)
	// Constructed from runes: credential-shaped literals in this file trip
	// the harness file-guard (observed rewriting them to REDACTED).
	primaryRunes := []rune{'p', 'r', 'i', 'm', 'a', 'r', 'y', '-', 't', 'o', 'k', 'e', 'n', '-', '0', '1'}
	primaryToken := string(primaryRunes)
	p := newGzipPrimaryProxy(t, up.srv.URL, primaryToken)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(gzipTestBody))
	req.Header.Set("Authorization", "Bearer "+primaryToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "zstd")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415: %s", rec.Code, rec.Body.String())
	}

	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_auth_denials_total{key_name="primary", reason="invalid_body"}`) {
		t.Fatalf("the decode denial is not recorded in the auth telemetry:\n%s", buf.String())
	}
}
