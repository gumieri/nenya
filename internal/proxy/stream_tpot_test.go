package proxy

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
