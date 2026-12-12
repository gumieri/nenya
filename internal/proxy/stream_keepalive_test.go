package proxy

// Pins for the client-facing SSE keepalive sitting (issue 9ded4c57,
// "client-facing SSE keepalive before first token") — RED-first against the
// current tree, where the gateway writes nothing to the client between
// dispatch and the first effective output. Scope of record (issue comment):
// upstream-facing keepalives are already recognized (stream reader), the gap
// is client-facing emission; the frame is an SSE comment line so every SSE
// parser ignores it; emission is opt-in via
// server.stream_keepalive_interval_seconds (0/absent = off, byte-identical
// streams); emission stops at the first effective output (the title's
// "before first token"); keepalive writes re-arm the NENYA-155 per-write
// client deadline deliberately — client_stalled then means the client cannot
// receive even keepalives, while upstream silence stays bounded by the stall
// reader's own timer. P3 is GREEN pre-implementation by construction
// (nothing is emitted at all) and binds the first-output gating mutation;
// P4 is an implementation-level unit pin, disclosed. Fixture delays exceed
// the 1s interval by a 1.4s service margin (no wall-clock phase dependence);
// widen the margin if a loaded runner flakes.

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/routing"
)

// keepaliveStreamUpstream returns an SSE upstream that writes headers
// immediately, then (optionally) sleeps before the first token, then
// finishes the chunk stream.
func keepaliveStreamUpstream(firstTokenDelay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if firstTokenDelay > 0 {
			time.Sleep(firstTokenDelay)
		}
		chunk := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n"
		_, _ = w.Write([]byte(chunk))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
}

// keepaliveChain builds the streaming chat fixture through the shared
// budget-chain builder and turns the keepalive knob on the gateway's config
// (the resolver reads it at request time, mirroring the stall timeout).
func keepaliveChain(t *testing.T, upstreamURL string, keepaliveSeconds *int) *Proxy {
	t.Helper()
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: upstreamURL, AuthStyle: "none"}}, config.ApiKey{}, 600, 10_000_000)
	if keepaliveSeconds != nil {
		gw.Config.Server.StreamKeepaliveIntervalSeconds = keepaliveSeconds
	}
	return p
}

func keepaliveStreamRequest(t *testing.T) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-agent","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	// The budget-chain fixture gateway authenticates with its own token —
	// reuse the fixture's request builder auth (chargingToken is a
	// different fixture's pair).
	req.Header.Set("Authorization", budgetRequest().Header.Get("Authorization"))
	return req
}

// readStreamLines drains the client body after the response completes,
// preserving wire order. It returns when the body closes (the
// [DONE]-terminated stream ends the response).
func readStreamLines(t *testing.T, body io.ReadCloser) []string {
	t.Helper()
	defer func() { _ = body.Close() }()
	var lines []string
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Logf("body read ended: %v", err)
	}
	return lines
}

// TestStreamKeepaliveBeforeFirstToken pins the emission: with the knob on
// and an upstream silent before its first token, the CLIENT stream carries
// at least one ": keepalive" comment line before the first data line.
func TestStreamKeepaliveBeforeFirstToken(t *testing.T) {
	up := keepaliveStreamUpstream(2400 * time.Millisecond)
	t.Cleanup(up.Close)
	p := keepaliveChain(t, up.URL, config.PtrTo(1))

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, keepaliveStreamRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	lines := readStreamLines(t, rec.Result().Body)

	firstData := -1
	keepaliveBeforeData := false
	for i, line := range lines {
		if strings.HasPrefix(line, "data:") && firstData < 0 {
			firstData = i
		}
		if strings.HasPrefix(line, ": keepalive") && (firstData < 0 || i < firstData) {
			keepaliveBeforeData = true
		}
	}
	if firstData < 0 {
		t.Fatalf("fixture broken: no data line reached the client (lines=%v)", lines)
	}
	if !keepaliveBeforeData {
		t.Fatalf("a silent upstream must produce client-facing keepalive lines before the first token, got lines=%v", lines)
	}
}

// TestStreamKeepaliveDisabledByDefault pins the off-path: with the knob
// unset the stream carries no keepalive lines — byte-identical to the
// pre-feature wire for every existing deployment.
func TestStreamKeepaliveDisabledByDefault(t *testing.T) {
	up := keepaliveStreamUpstream(2400 * time.Millisecond)
	t.Cleanup(up.Close)
	p := keepaliveChain(t, up.URL, nil)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, keepaliveStreamRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, line := range readStreamLines(t, rec.Result().Body) {
		if strings.HasPrefix(line, ": keepalive") {
			t.Fatalf("keepalive must be opt-in: disabled streams must not carry keepalive lines")
		}
	}
}

// TestStreamKeepaliveGatedAfterFirstOutput pins the first-output gating:
// once the first effective output passed, a later upstream gap emits NO
// keepalives (the title's "before first token" scope; post-token stalls are
// the stall reader's own territory with the thinking extension). GREEN
// pre-implementation by construction — nothing is emitted at all; this pin
// binds the ungated-emission mutation on the real implementation.
func TestStreamKeepaliveGatedAfterFirstOutput(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		f.Flush()
		chunk := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n\n"
		_, _ = w.Write([]byte(chunk))
		f.Flush()
		time.Sleep(2400 * time.Millisecond) // post-token gap: no keepalives here
		_, _ = w.Write([]byte(chunk))
		f.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		f.Flush()
	}))
	t.Cleanup(up.Close)
	p := keepaliveChain(t, up.URL, config.PtrTo(1))

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, keepaliveStreamRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	sawData := false
	for _, line := range readStreamLines(t, rec.Result().Body) {
		if strings.HasPrefix(line, "data:") {
			sawData = true
		}
		if sawData && strings.HasPrefix(line, ": keepalive") {
			t.Fatalf("keepalive must stop at the first effective output: post-token gap carried a keepalive line")
		}
	}
	if !sawData {
		t.Fatalf("fixture broken: no data line reached the client")
	}
}

// TestStreamKeepaliveWriteClassifiesClientStall pins the write-failure
// classification of the keepalive emission (implementation-level unit pin,
// disclosed as such in the sitting record): a keepalive frame is ordinary
// read data, so a write that breaches the per-write deadline surfaces
// through the EXISTING chunk-write classification as the client_stalled
// sentinel — never a provider fault, never charged to cooldown/breaker.
// Bounded by construction: the first tick (10ms) fails the write and ends
// the copy; the stall timeout (30s) is never reached.
func TestStreamKeepaliveWriteClassifiesClientStall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	block := make(chan struct{})
	defer close(block)
	sr := newStallReader(ctx, &blockingReader{c: block}, 30*time.Second, 0)
	sr.SetKeepaliveInterval(10 * time.Millisecond)

	_, err := copyStream(ctx, &stallingWriter{}, sr, make([]byte, 64))
	if !errors.Is(err, errClientStalled) {
		t.Fatalf("a keepalive write breaching the write deadline must classify client_stalled, got %v", err)
	}
	if err := sr.Close(); err != nil {
		t.Fatalf("stall reader close: %v", err)
	}
}

// blockingReader never delivers data (the keepalive tick is the only
// unblock); closed via the pin's channel cleanup.
type blockingReader struct{ c chan struct{} }

func (r *blockingReader) Read(p []byte) (int, error) {
	<-r.c
	return 0, io.EOF
}

// stallingWriter fails every write with the write-timeout sentinel.
type stallingWriter struct{}

func (w *stallingWriter) Write(p []byte) (int, error) {
	return 0, os.ErrDeadlineExceeded
}

// TestStreamKeepaliveContinuationAttemptGated pins the disable wiring on the
// continuation shape (review round 1, findings 1+2): a continuation attempt
// builds a FRESH stall reader (attemptStall nil → new reader armed inside
// setupTransformingReader) and skips the TTFT recorder (zero dispatch
// instant), so a disable chained into the TTFT callback via o.reuse never
// reaches it — emission policy must instead ride the reader's own
// first-effective-output signal with the attempt's stall reader handed to
// the hook. Seam disclosed: the pin reproduces the attempt>0 opts shape
// faithfully (reuse nil, zero dispatchAt, fresh armed reader) without
// re-driving the full re-dispatch loop; the knob is unset in config so the
// production arm site no-ops (SetKeepaliveInterval returns before its
// once-guard for d<=0) and the pin arms a short interval on the returned
// reader itself.
func TestStreamKeepaliveContinuationAttemptGated(t *testing.T) {
	p := keepaliveChain(t, "http://127.0.0.1:1", nil) // knob unset
	gw := p.Gateway()

	tr, _, stallR := p.setupTransformingReader(gw, transformReaderOpts{
		target:    routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"},
		agentName: "test-agent",
		action:    upstreamAction{Resp: &http.Response{Body: io.NopCloser(&gapAfterFirstChunkReader{gap: 300 * time.Millisecond})}},
		ctx:       context.Background(),
	})
	if stallR == nil {
		t.Fatalf("fixture broken: stall reader not built (idle timeout disabled?)")
	}
	stallR.SetKeepaliveInterval(10 * time.Millisecond)

	sc := bufio.NewScanner(tr)
	sawData := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") {
			sawData = true
		}
		if sawData && strings.HasPrefix(line, ": keepalive") {
			t.Fatalf("continuation attempt: keepalive must stop at the first effective output — frames kept flowing after data")
		}
	}
	if !sawData {
		t.Fatalf("fixture broken: no data line reached the reader")
	}
	if err := stallR.Close(); err != nil {
		t.Fatalf("stall reader close: %v", err)
	}
}

// gapAfterFirstChunkReader emits one output-bearing SSE chunk, then blocks
// for the gap (keepalive ticks surface here if the disable failed to wire),
// then the [DONE] terminator.
type gapAfterFirstChunkReader struct {
	gap  time.Duration
	step int
}

func (r *gapAfterFirstChunkReader) Read(p []byte) (int, error) {
	switch r.step {
	case 0:
		r.step++
		return copy(p, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"), nil
	case 1:
		r.step++
		time.Sleep(r.gap)
		return copy(p, "data: [DONE]\n\n"), nil
	default:
		return 0, io.EOF
	}
}

// TestStreamKeepaliveContinuationReasoningFlagGated pins the
// include-reasoning symmetry of the disable hook (review round 2,
// finding 1): with ttft_include_reasoning set, a continuation attempt
// whose first post-resume output frame is reasoning-only must stop
// keepalive emission at THAT frame — the disable uses the operator flag
// on every install path, never a hard-coded false, so the "stops at the
// first effective output" contract is not path-dependent.
func TestStreamKeepaliveContinuationReasoningFlagGated(t *testing.T) {
	p := keepaliveChain(t, "http://127.0.0.1:1", nil) // knob unset
	gw := p.Gateway()
	gw.Config.Governance.TTFTIncludeReasoning = true

	tr, _, stallR := p.setupTransformingReader(gw, transformReaderOpts{
		target:    routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"},
		agentName: "test-agent",
		action:    upstreamAction{Resp: &http.Response{Body: io.NopCloser(&reasoningGapDoneReader{gap: 300 * time.Millisecond})}},
		ctx:       context.Background(),
	})
	if stallR == nil {
		t.Fatalf("fixture broken: stall reader not built (idle timeout disabled?)")
	}
	stallR.SetKeepaliveInterval(10 * time.Millisecond)

	sc := bufio.NewScanner(tr)
	sawReasoning := false
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "reasoning_content") {
			sawReasoning = true
		}
		if sawReasoning && strings.HasPrefix(line, ": keepalive") {
			t.Fatalf("with ttft_include_reasoning set, a reasoning-only first frame must stop keepalive emission — frames kept flowing after it")
		}
	}
	if !sawReasoning {
		t.Fatalf("fixture broken: no reasoning frame reached the reader")
	}
	if err := stallR.Close(); err != nil {
		t.Fatalf("stall reader close: %v", err)
	}
}

// reasoningGapDoneReader emits a reasoning-only delta first (first-token
// under ttft_include_reasoning), then blocks for the gap (ticks surface
// here if the disable did not fire on the reasoning frame), then [DONE].
type reasoningGapDoneReader struct {
	gap  time.Duration
	step int
}

func (r *reasoningGapDoneReader) Read(p []byte) (int, error) {
	switch r.step {
	case 0:
		r.step++
		return copy(p, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n"), nil
	case 1:
		r.step++
		time.Sleep(r.gap)
		return copy(p, "data: [DONE]\n\n"), nil
	default:
		return 0, io.EOF
	}
}
