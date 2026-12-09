package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/resilience"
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
	ha := beginHeadAwait(context.Background(), gw, io.NopCloser(src), "test-provider")
	defer ha.teardown(nil)

	replay, verdict := p.awaitStreamHead(context.Background(), ha, 0)
	if verdict != headAwaitCommit {
		t.Fatalf("verdict = %v, want commit at the budget", verdict)
	}
	if len(replay) < headAwaitBudgetBytes {
		t.Fatalf("replay = %d bytes, want >= the budget", len(replay))
	}
}

// TestAwaitStreamHeadFailsOverAtHoldDeadline pins the time bound (unit,
// round 3 semantics): when stream_bootstrap_max_hold_seconds elapses with
// the head still undecided, the attempt FAILOVERS into the retry budget —
// an undecided head past the ceiling never commits, and a committed stream
// is bounded only by the idle stall timeout.
func TestAwaitStreamHeadFailsOverAtHoldDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		if f != nil {
			f.Flush()
		}
		// Trickle undecided handshake frames forever: the maxHold ceiling
		// (checked between reads) must abandon the attempt even though the
		// stream never stalls silent.
		for i := 0; ; i++ {
			_, _ = fmt.Fprint(w, "data: "+fmt.Sprintf(`{"type":"response.created","response":{"id":"slow-%d"}}`, i)+"\n\n")
			if f != nil {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(400 * time.Millisecond):
			}
		}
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

	parent := context.Background()
	start := time.Now()
	ha := beginHeadAwait(parent, gw, httpResp.Body, "test-provider")
	defer ha.teardown(nil)
	_, verdict := p.awaitStreamHead(parent, ha, time.Second)
	elapsed := time.Since(start)

	if verdict != headAwaitFailover {
		t.Fatalf("verdict = %v, want failover at the hold ceiling (an undecided head past maxHold abandons the attempt)", verdict)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("await waited %v, want the ~1s hold ceiling", elapsed)
	}
}

// TestAwaitStreamHeadZeroIdleTimeoutReadsRaw pins the disabled-stall config
// (round 2 [H]): stream_idle_timeout_seconds = 0 disables stall detection —
// the await must read the raw body (newStallReader with timeout 0 would arm
// an instantly-firing timer and 502 every request).
func TestAwaitStreamHeadZeroIdleTimeoutReadsRaw(t *testing.T) {
	p := &Proxy{}
	cfg := config.Config{}
	cfg.Governance.StreamIdleTimeoutSeconds = config.PtrTo(0)
	gw := &gateway.NenyaGateway{Config: cfg, Logger: infra.SetupLogger(false)}

	body := "data: " + `{"type":"response.created","response":{"id":"x"}}` + "\n\n" +
		"data: " + `{"type":"response.output_text.delta","delta":"ok"}` + "\n\n"
	ha := beginHeadAwait(context.Background(), gw, io.NopCloser(strings.NewReader(body)), "test-provider")
	defer ha.teardown(nil)
	if ha.stall != nil {
		t.Fatalf("stall reader built for a 0 idle timeout — it would fire immediately")
	}
	replay, verdict := p.awaitStreamHead(context.Background(), ha, 0)
	if verdict != headAwaitCommit {
		t.Fatalf("verdict = %v, want commit", verdict)
	}
	if !strings.Contains(string(replay), `"ok"`) {
		t.Fatalf("replay missing the output frame: %q", replay)
	}
}

// TestAwaitStreamHeadZeroReadCutoff pins the NENYA-332-class guard (round 2):
// a source returning (0, nil) forever cannot spin the loop unbounded.
func TestAwaitStreamHeadZeroReadCutoff(t *testing.T) {
	p := &Proxy{}
	gw := &gateway.NenyaGateway{Config: config.Config{}, Logger: infra.SetupLogger(false)}

	ha := beginHeadAwait(context.Background(), gw, io.NopCloser(&zeroReadSource{}), "test-provider")
	defer ha.teardown(nil)
	done := make(chan headAwaitVerdict, 1)
	go func() {
		_, verdict := p.awaitStreamHead(context.Background(), ha, 0)
		done <- verdict
	}()
	select {
	case v := <-done:
		if v != headAwaitFailover {
			t.Fatalf("verdict = %v, want failover at the zero-read cutoff", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("awaitStreamHead spun past the zero-read cutoff")
	}
}

// zeroReadSource returns (0, nil) forever.
type zeroReadSource struct{}

func (z *zeroReadSource) Read(p []byte) (int, error) { return 0, nil }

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

// TestResponsesStreamOutlivesMaxHold pins the round-3 [H] fix at the route
// level: the maxHold ceiling abandons only UNDECIDED heads — a committed
// stream keeps flowing past the ceiling (its reader runs on the parent
// context, bounded only by the idle stall timeout).
func TestResponsesStreamOutlivesMaxHold(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_live"}}`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(1500 * time.Millisecond) // past a 1s ceiling
		_, _ = fmt.Fprint(w, responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"after ceiling"}`))
		time.Sleep(200 * time.Millisecond)
		_, _ = fmt.Fprint(w, responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":" still flowing"}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, func(c *config.Config) {
		c.Governance.StreamBootstrapMaxHoldSeconds = 1
	})
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (the verdict was decidable; body: %s)", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, "after ceiling") || !strings.Contains(out, "still flowing") {
		t.Fatalf("committed stream truncated past the maxHold ceiling:\n%s", out)
	}
}

// TestResponsesDispatchGatedByOpenCircuit pins the fail-fast gate (round 3):
// with the head-await circuit forced open, the dispatch fails with ZERO
// upstream hits — the charge gates, it does not merely count.
func TestResponsesDispatchGatedByOpenCircuit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		responsesSSE(w, responsesEvent("response.created", `{"type":"response.created"}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	p.Gateway().AgentState.CB.ForceOpen(headAwaitCBKey("responses", "test-provider"), time.Minute)

	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0 (open circuit fails fast)", got)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("status = 200 through an open circuit")
	}
}

// TestResponsesCircuitRecoversAfterHalfOpenCommit pins the round-3 [H]
// pairing fix: Allow consumes a half-open probe slot and the charge opens
// circuits — without RecordSuccess on commit a RECOVERED provider would
// stick HalfOpen forever and refuse every subsequent request. After the
// cooldown lapses, the first request commits through the half-open slot
// and every later request passes with the circuit closed.
func TestResponsesCircuitRecoversAfterHalfOpenCommit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_ok"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"healthy"}`))
	}))
	defer upstream.Close()

	// HalfOpenMaxRequests = 1: the half-open probe budget admits exactly
	// ONE request — a leaked slot wedges the circuit and the second
	// request 502s (round 4: the round-3 pin passed its own mutation
	// because the default budget of 3 absorbed the leak).
	p := responsesTestProxy(t, upstream.URL, func(c *config.Config) {
		c.Governance.HalfOpenMaxRequests = 1
	})
	key := headAwaitCBKey("responses", "test-provider")
	p.Gateway().AgentState.CB.ForceOpen(key, 50*time.Millisecond)
	time.Sleep(120 * time.Millisecond) // cooldown lapses → next Allow is the half-open probe

	for i := 1; i <= 2; i++ {
		body := `{"model":"test-agent","input":"hi","stream":true}`
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200 (circuit must close after the half-open commit; body: %s)", i, rec.Code, rec.Body.String())
		}
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (both requests served)", got)
	}
	if state := p.Gateway().AgentState.CB.State(key); state != resilience.StateClosed {
		t.Fatalf("circuit state = %v, want closed after the committed probe", state)
	}
}

// TestPassthroughDispatchGatedByOpenCircuit pins the initial-dispatch gate
// on the passthrough route (round 4): an open circuit → ZERO upstream
// dispatches and a structured 502.
func TestPassthroughDispatchGatedByOpenCircuit(t *testing.T) {
	var hits atomic.Int32
	srv, _ := passthroughSSEUpstream(t, func(w http.ResponseWriter, _ *atomic.Int32) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"type":"message_start"}`+"\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})
	p.Gateway().AgentState.CB.ForceOpen(headAwaitCBKey("proxy", provider.Name), time.Minute)

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0 (open circuit fails fast)", got)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("status = 200 through an open circuit")
	}
}

// TestPassthroughNonSSERetryHandback pins the degraded-retry relay path
// (round 4): an SSE error head followed by a healthy JSON response — the
// client receives the JSON body via the buffered relay (not the SSE pipe)
// and the committed attempt resolves the breaker slot.
func TestPassthroughNonSSERetryHandback(t *testing.T) {
	srv, hits := passthroughSSEUpstream(t, func(w http.ResponseWriter, hits *atomic.Int32) {
		if hits.Load() == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"type":"error","error":{"type":"overloaded_error"}}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"answer":"json body"}`)
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"json body"`) || strings.Contains(out, "overloaded_error") {
		t.Fatalf("handback body wrong:\n%s", out)
	}
}

// TestResponsesRefusalLeavesCircuitUntouched pins the NENYA-191 no-charge
// invariant (round 5 mutation gap): flipping the refusal resolution to
// RecordFailure must fail here — a refusal verdict leaves the circuit's
// failure counters and state exactly as it found them.
func TestResponsesRefusalLeavesCircuitUntouched(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responsesSSE(w, responsesEvent("", `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	key := headAwaitCBKey("responses", "test-provider")

	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if rec.Code == http.StatusOK {
		t.Fatalf("a refusal-exhausted budget must not commit (status = 200)")
	}
	if state := p.Gateway().AgentState.CB.State(key); state != resilience.StateClosed {
		t.Fatalf("circuit state = %v after a refusal-only sequence, want closed (a refusal is not a provider fault)", state)
	}
	// Round 5: assert the COUNTER, not just the state — a refusal→failure
	// mutation charges 3 consecutive failures, below the default threshold
	// of 5, so the state alone never moves and the pin passed its own
	// mutation. The counter must stay exactly 0.
	if n := getFailureCountFromSnapshot(p.Gateway().AgentState.CB.SnapshotDetailed(), key); n != 0 {
		t.Fatalf("failure_count = %d after a refusal-only sequence, want 0 (NENYA-191: a refusal is not a provider fault)", n)
	}
}
