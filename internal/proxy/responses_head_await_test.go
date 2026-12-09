package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/testutil"
)

// Gateway Hardening II (work item e0b02d44): /v1/responses must await the
// first effective frame before the first client write. A pre-content failure
// (an error payload at the stream head) must re-enter the dispatch retry
// budget and charge only the guilty attempt — never reach the client as a
// poisoned 200 carrying the error frame.

func responsesSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, f := range frames {
		_, _ = fmt.Fprint(w, f)
	}
}

func responsesEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

// TestResponsesStreamHeadAwaitRecoversErrorHead pins the failover: the first
// upstream attempt opens with an error payload; the second attempt is
// healthy. The client must see ONLY the healthy stream — the error head is
// consumed by the retry budget, the 200 is committed after the first
// effective frame of the good attempt.
func TestResponsesStreamHeadAwaitRecoversErrorHead(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			responsesSSE(w,
				responsesEvent("error", `{"type":"error","code":"upstream_crash","message":"head failure"}`))
			return
		}
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_2"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`),
			responsesEvent("response.completed", `{"type":"response.completed","response":{"status":"completed"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (the error head must re-enter the retry budget)", got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if strings.Contains(out, "upstream_crash") {
		t.Fatalf("the error head leaked to the client as a poisoned 200:\n%s", out)
	}
	if !strings.Contains(out, `"hello"`) || !strings.Contains(out, "response.completed") {
		t.Fatalf("healthy stream incomplete:\n%s", out)
	}
}

// TestResponsesStreamHeadAwaitExhaustionSurfacesStructuredError pins the
// exhaustion: every attempt fails at the head, so the client gets a
// structured 502 — never a committed 200 carrying the error frame. The
// attempt count is EXACT (the DoWithRetryResp budget), so a budget shrink
// or a nested-budget regression fails here.
func TestResponsesStreamHeadAwaitExhaustionSurfacesStructuredError(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		responsesSSE(w,
			responsesEvent("error", `{"type":"error","code":"upstream_crash","message":"head failure"}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 3 {
		t.Fatalf("upstream hits = %d, want exactly the retry budget (3)", got)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("poisoned 200 committed; body:\n%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "error_kind") {
		t.Fatalf("status %d without a structured error payload: %s", rec.Code, rec.Body.String())
	}
}

// TestResponsesStreamHeadAwaitRefusalRecovers pins the NENYA-191 branch: a
// policy refusal at the head re-enters the retry budget WITHOUT a
// provider-fault charge (the model declining content is not a fault), and a
// healthy second attempt serves normally.
func TestResponsesStreamHeadAwaitRefusalRecovers(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			responsesSSE(w, responsesEvent("", `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`))
			return
		}
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_9"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"fine"}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (refusal re-enters the budget)", got)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fine"`) {
		t.Fatalf("status %d, body:\n%s", rec.Code, rec.Body.String())
	}
}

// TestResponsesStreamHeadAwaitRefusalExhaustionKind pins the honest error
// kind: a refusal-exhausted budget surfaces error_kind=policy_refusal (502),
// not network_error.
func TestResponsesStreamHeadAwaitRefusalExhaustionKind(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		responsesSSE(w, responsesEvent("", `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 3 {
		t.Fatalf("upstream hits = %d, want the full budget", got)
	}
	if !strings.Contains(rec.Body.String(), `"error_kind":"policy_refusal"`) {
		t.Fatalf("status %d body %s, want policy_refusal kind", rec.Code, rec.Body.String())
	}
}

// TestAwaitStreamHeadCommitsAtByteBudget pins the budget bound (unit): an
// undetermined head larger than headAwaitBudgetBytes commits at the budget
// instead of buffering unboundedly.
func TestAwaitStreamHeadCommitsAtByteBudget(t *testing.T) {
	p := &Proxy{}
	gw := &gateway.NenyaGateway{Config: config.Config{}, Logger: infra.SetupLogger(false)}
	frame := "data: " + `{"type":"response.created","response":{"id":"x"}}` + "\n\n"
	src := strings.NewReader(strings.Repeat(frame, (headAwaitBudgetBytes/len(frame))+4))
	ha := beginHeadAwait(context.Background(), gw, src, "test-provider")
	defer ha.teardown(nil)

	replay, verdict := p.awaitStreamHead(context.Background(), gw, ha.stall)
	if verdict != headAwaitCommit {
		t.Fatalf("verdict = %v, want commit at the budget", verdict)
	}
	if len(replay) < headAwaitBudgetBytes {
		t.Fatalf("replay = %d bytes, want >= the budget", len(replay))
	}
}

// TestAwaitStreamHeadCommitsAtHoldDeadline pins the time bound (unit): a
// still-undecided head commits when stream_bootstrap_max_hold_seconds
// elapses instead of waiting for the next frame.
func TestAwaitStreamHeadCommitsAtHoldDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: "+`{"type":"response.created","response":{"id":"slow"}}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(3 * time.Second) // the next frame arrives after the hold ceiling
		_, _ = fmt.Fprint(w, "data: "+`{"type":"response.output_text.delta","delta":"late"}`+"\n\n")
	}))
	defer upstream.Close()

	httpResp, err := http.Get(upstream.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	p := &Proxy{}
	cfg := config.Config{}
	cfg.Governance.StreamBootstrapMaxHoldSeconds = 1
	gw := &gateway.NenyaGateway{Config: cfg, Logger: infra.SetupLogger(false)}

	start := time.Now()
	ha := beginHeadAwait(context.Background(), gw, httpResp.Body, "test-provider")
	defer ha.teardown(nil)
	replay, verdict := p.awaitStreamHead(context.Background(), gw, ha.stall)
	elapsed := time.Since(start)

	if verdict != headAwaitCommit {
		t.Fatalf("verdict = %v, want commit at the hold deadline", verdict)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("await waited %v, want the ~1s hold ceiling", elapsed)
	}
	if !strings.Contains(string(replay), "response.created") {
		t.Fatalf("replay missing the buffered handshake: %q", replay[:min(200, len(replay))])
	}
}

// TestResponsesStreamHeadAwaitReplaysBufferedHead pins byte integrity: a
// healthy stream commits after its first effective frame and the buffered
// head replays ahead of the live tail — the client sees the complete frame
// sequence, handshake first.
func TestResponsesStreamHeadAwaitReplaysBufferedHead(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_3"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"first"}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":" second"}`),
			responsesEvent("response.completed", `{"type":"response.completed","response":{"status":"completed"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	created := strings.Index(out, "response.created")
	delta := strings.Index(out, `"first"`)
	done := strings.Index(out, "response.completed")
	if created < 0 || delta < 0 || done < 0 || created >= delta || delta >= done {
		t.Fatalf("frame sequence broken (created=%d delta=%d done=%d):\n%s", created, delta, done, out)
	}
}
