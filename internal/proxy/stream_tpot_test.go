package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/testutil"
)

// NENYA-492 pins: TPOT (decode-time-per-output-token) is recorded once per
// COMPLETED streaming attempt that reported usage — (stream end − first
// effective output) / (completion − 1) — on streaming paths only; a stream
// without usage observes nothing.

func TestStreamingRequestRecordsTPOT(t *testing.T) {
	const handshakeToContentDelay = 60 * time.Millisecond
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Handshake frames: they must NOT open the decode window.
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(handshakeToContentDelay)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n")
		// The terminal usage frame closes the decode window: 4 completion
		// tokens over the post-delay residual (the window opened at the
		// first content frame above, NOT at the handshake).
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":4}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	p := newChatProxy(t, upstream.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	gw := p.Gateway()
	ml, ok := gw.LatencyTracker.Get("test-model", "test-provider")
	if !ok {
		t.Fatal("no latency record for (test-model, test-provider)")
	}
	if ml.TPOTSampleSize != 1 {
		t.Fatalf("TPOT samples = %d, want 1", ml.TPOTSampleSize)
	}
	// The decode window opens at the FIRST CONTENT frame — AFTER the
	// handshake→content delay — and closes at the usage frame, so a correct
	// observation divides only the small post-delay residual by three
	// tokens. A window that (wrongly) opened at a HANDSHAKE frame would
	// include the sleep and read ≈ delay/3 ≈ 20ms: the upper bound
	// discriminates the two (review r1 — the old "> 0" check passed for
	// both). The positive lower bound guards a degenerate zero window.
	if ml.MedianTPOT <= 0 {
		t.Fatalf("MedianTPOT = %v, want > 0", ml.MedianTPOT)
	}
	if ml.MedianTPOT >= handshakeToContentDelay/3 {
		t.Fatalf("MedianTPOT = %v, want < %v (a handshake-opened window would include the sleep)",
			ml.MedianTPOT, handshakeToContentDelay/3)
	}
	if ml.MedianTPOT > handshakeToContentDelay+2*time.Second {
		t.Fatalf("MedianTPOT = %v, implausibly large", ml.MedianTPOT)
	}

	statsRec := httptest.NewRecorder()
	p.ServeHTTP(statsRec, testutil.NewTestRequest(t, http.MethodGet, "/statsz", nil))
	statsBody := statsRec.Body.String()
	if !strings.Contains(statsBody, "median_tpot_ms") || !strings.Contains(statsBody, "tpot_sample_size") {
		t.Fatalf("/statsz does not expose the TPOT dimension: %s", statsBody)
	}

	var metrics bytes.Buffer
	gw.Metrics.WritePrometheus(&metrics)
	if !strings.Contains(metrics.String(), `nenya_tpot_seconds_count{agent="test-agent", model="test-model", provider="test-provider"} 1`) {
		t.Fatalf("nenya_tpot_seconds was not observed for the streamed request: %s", metrics.String())
	}
}

func TestStreamWithoutUsageRecordsNoTPOT(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	p := newChatProxy(t, upstream.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	gw := p.Gateway()
	ml, ok := gw.LatencyTracker.Get("test-model", "test-provider")
	if ok && ml.TPOTSampleSize != 0 {
		t.Fatalf("usage-less stream must record no TPOT, got %d samples", ml.TPOTSampleSize)
	}
}

// tpotFlushReader builds a transforming reader over an SSE payload for the
// flush-gate pins (modeled on the keepalive fixtures).
func tpotFlushReader(t *testing.T, p *Proxy, payload string) *stream.SSETransformingReader {
	t.Helper()
	gw := p.Gateway()
	tr, _, _ := p.setupTransformingReader(gw, transformReaderOpts{
		target:    routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"},
		agentName: "test-agent",
		action:    upstreamAction{Resp: &http.Response{Body: io.NopCloser(strings.NewReader(payload))}},
		ctx:       context.Background(),
	})
	return tr
}

// tpotTPOTSamples returns the TPOT sample count recorded for the pin's
// (model, provider) pair.
func tpotTPOTSamples(t *testing.T, gw *gateway.NenyaGateway) int {
	t.Helper()
	ml, ok := gw.LatencyTracker.Get("test-model", "test-provider")
	if !ok {
		return 0
	}
	return ml.TPOTSampleSize
}

// TestTPOTFlush_CleanCompletionRecords is the positive control for the
// flush-gate pins: marked clock + observed usage + clean end records
// exactly one sample.
func TestTPOTFlush_CleanCompletionRecords(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	tr := tpotFlushReader(t, p, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"+
		"data: {\"choices\":[{\"delta\":{}}],\"usage\":{\"completion_tokens\":4}}\n\n"+
		"data: [DONE]\n\n")
	clock := newStreamDecodeClock()
	clock.mark()
	clock.observe(4)

	p.flushTPOTIfCompleted(gw, nil, tr, nil, clock,
		routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"}, "test-agent")
	if got := tpotTPOTSamples(t, gw); got != 1 {
		t.Fatalf("clean completion must record exactly one TPOT sample, got %d", got)
	}
}

// TestTPOTFlush_CutContinuationRecordsNothing pins review r2's [M1] gate: a
// stream cut mid-generation (content seen, no finish_reason, no [DONE], a
// continuation pending) never flushes, even though its clock was marked —
// the continuation attempt gets a FRESH clock that never marks, so the
// split stream records nothing.
//
// Fixture note: over an in-memory payload, draining the content-only stream
// also injects the gateway_error terminal (a live cut has no EOF yet), so
// suppression here fires through the terminal gate as well — the predicate
// assertion pins that this shape IS classified as a cut regardless, and the
// live mid-generation path is covered by the same gate before any EOF.
func TestTPOTFlush_CutContinuationRecordsNothing(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	tr := tpotFlushReader(t, p, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	sc := bufio.NewScanner(tr)
	for sc.Scan() {
	}
	if !isStreamCut(&streamContinuation{}, tr, nil) {
		t.Fatal("fixture broken: drained content-without-[DONE] must classify as a stream cut")
	}
	clock := newStreamDecodeClock()
	clock.mark()
	clock.observe(4)

	p.flushTPOTIfCompleted(gw, &streamContinuation{}, tr, nil, clock,
		routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"}, "test-agent")
	if got := tpotTPOTSamples(t, gw); got != 0 {
		t.Fatalf("a cut attempt must record no TPOT, got %d samples", got)
	}
}

// TestTPOTFlush_AbortedStreamRecordsNothing pins the copyErr gate: a
// transport error / client disconnect aborts the attempt — no measurement,
// even with a marked clock and observed usage.
func TestTPOTFlush_AbortedStreamRecordsNothing(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	tr := tpotFlushReader(t, p, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"+
		"data: {\"choices\":[{\"delta\":{}}],\"usage\":{\"completion_tokens\":4}}\n\n")
	clock := newStreamDecodeClock()
	clock.mark()
	clock.observe(4)

	p.flushTPOTIfCompleted(gw, nil, tr, io.ErrUnexpectedEOF, clock,
		routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"}, "test-agent")
	if got := tpotTPOTSamples(t, gw); got != 0 {
		t.Fatalf("an aborted stream must record no TPOT, got %d samples", got)
	}
}

// TestTPOTFlush_TruncatedCleanEOFRecordsNothing pins review r2's residual
// hole: a continuation-DISABLED request whose upstream saw content and
// usage but ended on a clean EOF with no finish_reason/[DONE] — the reader
// injects the gateway_error terminal, and the flush must treat it as an
// incomplete attempt (usage usually rides the terminal frame, so this is
// narrow, but the gate must not depend on that).
func TestTPOTFlush_TruncatedCleanEOFRecordsNothing(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	tr := tpotFlushReader(t, p, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"+
		"data: {\"choices\":[{\"delta\":{}}],\"usage\":{\"completion_tokens\":4}}\n\n")
	// Drain so the reader processes the clean EOF and injects the terminal.
	sc := bufio.NewScanner(tr)
	for sc.Scan() {
	}
	if !tr.InjectedError() {
		t.Fatal("fixture broken: clean EOF without [DONE] must inject the gateway_error terminal")
	}
	clock := newStreamDecodeClock()
	clock.mark()
	clock.observe(4)

	p.flushTPOTIfCompleted(gw, nil, tr, nil, clock,
		routing.UpstreamTarget{Model: "test-model", Provider: "test-provider"}, "test-agent")
	if got := tpotTPOTSamples(t, gw); got != 0 {
		t.Fatalf("a truncated clean-EOF stream must record no TPOT, got %d samples", got)
	}
}
