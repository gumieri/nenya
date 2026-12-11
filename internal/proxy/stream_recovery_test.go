package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

func TestContinuationCapture_MaxBytes(t *testing.T) {
	c := newContinuationCapture(10)
	if _, err := c.Write([]byte("0123456789")); err != nil {
		t.Fatalf("Write < limit failed: %v", err)
	}
	if c.exceeded {
		t.Fatal("should not be exceeded at limit")
	}
	if _, err := c.Write([]byte("X")); err != nil {
		t.Fatalf("Write at limit+1 failed: %v", err)
	}
	if !c.exceeded {
		t.Fatal("should be exceeded after limit+1")
	}
	if c.buf.Len() != 0 {
		t.Fatalf("buffer should be reset on exceed, got %d bytes", c.buf.Len())
	}
}

func TestContinuationCapture_Reset(t *testing.T) {
	c := newContinuationCapture(100)
	_, _ = c.Write([]byte("hello"))
	c.exceeded = true
	c.reset()
	if c.buf.Len() != 0 {
		t.Fatalf("buffer should be empty after reset, got %d bytes", c.buf.Len())
	}
	if c.exceeded {
		t.Fatal("exceeded should be false after reset")
	}
}

func TestBuildContinuationMessage_ToolCallInFlight(t *testing.T) {
	p := &Proxy{}
	gw := &gateway.NenyaGateway{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: infra.NewMetrics(),
	}

	cont := &streamContinuation{
		capture:          newContinuationCapture(1024),
		includeReasoning: true,
	}
	cont.capture.buf.WriteString("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"add\",\"arguments\":\"{\"}}]}}]}\n\n")

	msg, reason := p.buildContinuationMessage(context.Background(), gw, cont)
	if msg != nil {
		t.Fatalf("expected nil message, got %v", msg)
	}
	if reason != "gave_up_tool_call" {
		t.Fatalf("expected gave_up_tool_call, got %q", reason)
	}
}

func TestBuildContinuationMessage_ContentPartial(t *testing.T) {
	p := &Proxy{}
	gw := &gateway.NenyaGateway{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: infra.NewMetrics(),
	}

	cont := &streamContinuation{
		capture:          newContinuationCapture(1024),
		includeReasoning: true,
	}
	cont.capture.buf.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")

	msg, reason := p.buildContinuationMessage(context.Background(), gw, cont)
	if msg == nil {
		t.Fatalf("expected message, got nil with reason %q", reason)
	}
	if reason != "" {
		t.Fatalf("expected empty reason, got %q", reason)
	}
	if msg["role"] != "assistant" {
		t.Fatalf("expected role=assistant, got %q", msg["role"])
	}
	if msg["content"] != "hello" {
		t.Fatalf("expected content=hello, got %q", msg["content"])
	}
}

func TestBuildContinuationMessage_CaptureExceededGivesUp(t *testing.T) {
	p := &Proxy{}
	gw := &gateway.NenyaGateway{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: infra.NewMetrics(),
	}

	cont := &streamContinuation{
		capture:          newContinuationCapture(4),
		includeReasoning: true,
	}
	cont.capture.exceeded = true
	cont.capture.buf.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"way too long\"}}]}\n\n")

	msg, reason := p.buildContinuationMessage(context.Background(), gw, cont)
	if msg != nil {
		t.Fatalf("expected nil message, got %v", msg)
	}
	if reason != "gave_up_no_content" {
		t.Fatalf("expected gave_up_no_content, got %q", reason)
	}
}

func TestAppendAssistantMessage(t *testing.T) {
	payload := map[string]any{
		"model":    "test",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	msg := map[string]any{"role": "assistant", "content": "hello"}

	appendAssistantMessage(payload, msg)

	msgs, ok := payload["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	got, ok := msgs[1].(map[string]any)
	if !ok || got["role"] != "assistant" || got["content"] != "hello" {
		t.Fatalf("expected appended assistant message, got %v", msgs[1])
	}
}

func TestNewStreamContinuation_Disabled(t *testing.T) {
	p := &Proxy{}
	cfg := config.Config{}
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled: config.PtrTo(false),
	}
	gw := &gateway.NenyaGateway{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	opts := streamResponseOpts{
		gw:           gw,
		target:       routing.UpstreamTarget{Provider: "p", Model: "m"},
		sourceFormat: "openai",
	}
	cont := p.newStreamContinuation(gw, opts)
	if cont != nil {
		t.Fatal("expected nil when disabled")
	}
}

func TestNewStreamContinuation_AnthropicTarget(t *testing.T) {
	p := &Proxy{}
	cfg := config.Config{}
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled: config.PtrTo(true),
	}
	gw := &gateway.NenyaGateway{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	opts := streamResponseOpts{
		gw:           gw,
		target:       routing.UpstreamTarget{Provider: "provider", Model: "m", Format: "anthropic"},
		sourceFormat: "openai",
	}
	cont := p.newStreamContinuation(gw, opts)
	if cont != nil {
		t.Fatal("expected nil for Anthropic format")
	}

	opts2 := streamResponseOpts{
		gw:           gw,
		target:       routing.UpstreamTarget{Provider: "provider", Model: "m"},
		sourceFormat: "anthropic",
	}
	cont = p.newStreamContinuation(gw, opts2)
	if cont != nil {
		t.Fatal("expected nil for Anthropic source format")
	}
}

func TestNewStreamContinuation_RespectsMaxAttempts(t *testing.T) {
	p := &Proxy{}
	cfg := config.Config{}
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled:     config.PtrTo(true),
		MaxAttempts: 1,
	}
	gw := &gateway.NenyaGateway{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	opts := streamResponseOpts{
		gw:           gw,
		target:       routing.UpstreamTarget{Provider: "provider", Model: "m"},
		sourceFormat: "openai",
	}
	if cont := p.newStreamContinuation(gw, opts); cont != nil {
		t.Fatal("expected nil when max_attempts < 2")
	}

	cfg.Governance.StreamContinuation.MaxAttempts = 3
	cont := p.newStreamContinuation(gw, opts)
	if cont == nil {
		t.Fatal("expected continuation when max_attempts >= 2")
	}
	if cont.maxAttempts != 3 {
		t.Fatalf("expected maxAttempts=3, got %d", cont.maxAttempts)
	}
}
func newContinuationProxy(t *testing.T, upstreamURL string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(60)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled:       config.PtrTo(true),
		MaxAttempts:   2,
		SameModelOnly: config.PtrTo(true),
	}
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider": {
			URL:       upstreamURL + "/v1/chat/completions",
			AuthStyle: "none",
		},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models: []config.AgentModel{
				{Provider: "test-provider", Model: "test-model"},
			},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken: "test-token",
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.Default())
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

func TestNewStreamContinuation_SameModelOnly(t *testing.T) {
	p := &Proxy{}
	newGw := func() *gateway.NenyaGateway {
		return &gateway.NenyaGateway{
			Config: config.Config{},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	}
	opts := streamResponseOpts{
		gw:           nil,
		target:       routing.UpstreamTarget{Provider: "p", Model: "m"},
		sourceFormat: "openai",
	}

	// Accessor defaults: absent section -> same_model_only=true.
	gw := newGw()
	opts.gw = gw
	if !gw.Config.Governance.StreamContinuationSameModelOnly() {
		t.Fatal("expected same_model_only=true when section absent")
	}

	// newStreamContinuation requires an enabled section to build state.
	gw.Config.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled:       config.PtrTo(true),
		SameModelOnly: config.PtrTo(true),
	}
	if cont := p.newStreamContinuation(gw, opts); cont == nil {
		t.Fatal("expected continuation when same_model_only=true")
	}

	// Accessor: explicit false is honored even when the section is present.
	gw.Config.Governance.StreamContinuation.SameModelOnly = config.PtrTo(false)
	if gw.Config.Governance.StreamContinuationSameModelOnly() {
		t.Fatal("expected same_model_only=false when explicitly set")
	}
	// 345cedc3: same_model_only=false now opts INTO cross-target
	// continuation (the pre-feature behavior opted OUT entirely).
	cont := p.newStreamContinuation(gw, opts)
	if cont == nil {
		t.Fatal("expected continuation when same_model_only=false (cross-target eligible)")
	}
	if !cont.crossTarget {
		t.Fatal("expected crossTarget=true when same_model_only=false")
	}

	// Accessor: nil field (defaults not yet applied) still reads as true.
	gw.Config.Governance.StreamContinuation.SameModelOnly = nil
	if !gw.Config.Governance.StreamContinuationSameModelOnly() {
		t.Fatal("expected same_model_only=true when field unset")
	}
}

// assertInflightGaugeZero fails when any nenya_concurrency_inflight series
// is non-zero after a completed request (AUD-05): a leaked continuation
// slot shows up as the gauge stuck at 1. The scan fails when NO series
// exists at all, so a future refactor dropping the unconditional Inc/Dec
// cannot turn the assertion vacuous.
func assertInflightGaugeZero(t *testing.T, gw *gateway.NenyaGateway) {
	t.Helper()
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	saw := false
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.HasPrefix(line, "nenya_concurrency_inflight{") {
			continue
		}
		saw = true
		if !strings.HasSuffix(line, " 0") {
			t.Fatalf("continuation slot leaked (in-flight gauge not zero): %s", line)
		}
	}
	if !saw {
		t.Fatal("no nenya_concurrency_inflight series emitted: the slot-leak assertion is vacuous")
	}
}

// TestStreamResponse_ContinuationResumesCutStream verifies that when an
// upstream SSE stream is cut mid-generation (content seen, no finish_reason, no
// [DONE]), the proxy appends the partial assistant message, re-dispatches the
// same target, and the client receives the full content across both attempts.
func TestStreamResponse_ContinuationResumesCutStream(t *testing.T) {
	var calls atomic.Int32
	var secondBody atomic.Pointer[[]byte]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n")
			return
		}
		body, _ := io.ReadAll(r.Body)
		secondBody.Store(&body)
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"world\"}}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	p := newContinuationProxy(t, upstream.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	respBody := rec.Body.String()
	if !strings.Contains(respBody, "hello ") {
		t.Errorf("expected partial content 'hello ', got: %s", respBody)
	}
	if !strings.Contains(respBody, "world") {
		t.Errorf("expected continued content 'world', got: %s", respBody)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 upstream calls (original + continuation), got %d", got)
	}

	// The continuation request must carry the partial assistant message so the
	// upstream can resume from where the stream was cut.
	contReq := secondBody.Load()
	if contReq == nil {
		t.Fatal("expected continuation request body")
	}
	var contPayload map[string]any
	if err := json.Unmarshal(*contReq, &contPayload); err != nil {
		t.Fatalf("failed to parse continuation request body: %v", err)
	}
	msgs, ok := contPayload["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("expected 2 messages in continuation payload, got %d", len(msgs))
	}
	assistant, ok := msgs[1].(map[string]any)
	if !ok || assistant["role"] != "assistant" {
		t.Fatalf("expected assistant message appended, got %v", msgs[1])
	}
	if assistant["content"] != "hello " {
		t.Fatalf("expected appended content 'hello ', got %q", assistant["content"])
	}

	var buf bytes.Buffer
	gw := p.Gateway()
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_stream_continuations_total{model="test-model", provider="test-provider", reason="recovered"} 1`) {
		t.Errorf("expected recovered metric, got: %s", buf.String())
	}

	// NENYA-178: the logical request's time-to-first-token is measured once.
	// Both attempts produced content, so a regression that re-measured the
	// continuation (inflated by the whole cut stream) would record 2 samples.
	ml, ok := gw.LatencyTracker.Get("test-model", "test-provider")
	if !ok {
		t.Fatal("no latency record after a continued stream")
	}
	if ml.TTFTSampleSize != 1 {
		t.Fatalf("TTFT samples = %d, want 1 (only the first attempt is measured)", ml.TTFTSampleSize)
	}

	// AUD-05: the continuation's admission slot must be released. The gauge
	// decrements on the wrapped release, so a leaked continuation slot shows
	// up as nenya_concurrency_inflight 1 after the request completes.
	buf.Reset()
	assertInflightGaugeZero(t, gw)
}

// TestTTFTDispatchAtFor pins the clock's start per streaming attempt
// (NENYA-178): the first attempt uses the dispatch instant, every continuation
// attempt returns the zero time so the recorder skips it.
func TestTTFTDispatchAtFor(t *testing.T) {
	dispatch := time.Now()
	if got := ttftDispatchAtFor(0, dispatch); !got.Equal(dispatch) {
		t.Errorf("attempt 0 = %v, want the dispatch instant %v", got, dispatch)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if got := ttftDispatchAtFor(attempt, dispatch); !got.IsZero() {
			t.Errorf("attempt %d = %v, want the zero time (no measurement)", attempt, got)
		}
	}
}

// TestStreamResponse_NoContinuationWhenCutOnExhaustedAttempt verifies that when
// the max attempts are exhausted the proxy gives up and indicates it.
func TestStreamResponse_ContinuationExhaustedGivesUp(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial \"}}]}\n\n")
		if n == 1 {
			w.(http.Flusher).Flush()
			return
		}
		// Second attempt also cuts, which is the final attempt with max_attempts=2.
		// The client sees gateway_error + [DONE] because suppressCutError=false.
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()

	p := newContinuationProxy(t, upstream.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	respBody := rec.Body.String()
	if !strings.Contains(respBody, "partial ") {
		t.Errorf("expected partial content, got: %s", respBody)
	}
	// Expect exactly 2 upstream calls because max_attempts=2 means one continuation retry.
	// Both attempts cut, so the second attempt writes the final gateway_error terminator.
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", got)
	}
	if !strings.Contains(respBody, "gateway_error") {
		t.Errorf("expected final gateway_error terminator, got: %s", respBody)
	}
	var buf bytes.Buffer
	gw := p.Gateway()
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `reason="gave_up_exhausted"`) {
		t.Errorf("expected gave_up_exhausted metric, got: %s", buf.String())
	}

	// AUD-05: no slot may leak on the exhausted path either.
	assertInflightGaugeZero(t, gw)
}

// TestStreamResponse_ContinuationFailedRedispatchReleasesSlot pins the
// give-up path's slot release (AUD-05): when the continuation re-dispatch
// fails (non-stream action), its concurrency slot and gauge must be
// released before the cut terminator is written — previously the failed
// action's slot leaked per resume.
func TestStreamResponse_ContinuationFailedRedispatchReleasesSlot(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial \"}}]}\n\n")
			w.(http.Flusher).Flush()
			return
		}
		// The continuation re-dispatch fails with a plain 500: the give-up
		// path takes the non-stream action branch.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"upstream exploded","type":"server_error"}}`)
	}))
	defer upstream.Close()

	p := newContinuationProxy(t, upstream.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 upstream calls (original + failed continuation), got %d", got)
	}
	if !strings.Contains(rec.Body.String(), "gateway_error") {
		t.Fatalf("expected the cut terminator after the failed re-dispatch: %s", rec.Body.String())
	}

	var buf bytes.Buffer
	gw := p.Gateway()
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `reason="gave_up_redispatch"`) {
		t.Fatalf("expected gave_up_redispatch metric, got: %s", buf.String())
	}
	assertInflightGaugeZero(t, gw)
}

func TestNewStreamContinuation_CrossTargetFlag(t *testing.T) {
	p := &Proxy{}
	newGw := func(sameModelOnly *bool) *gateway.NenyaGateway {
		cfg := config.Config{}
		cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
			Enabled:       config.PtrTo(true),
			MaxAttempts:   2,
			SameModelOnly: sameModelOnly,
		}
		return &gateway.NenyaGateway{Config: cfg, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	}
	opts := streamResponseOpts{
		gw:           nil,
		target:       routing.UpstreamTarget{Provider: "p", Model: "m"},
		sourceFormat: "openai",
	}
	opts.gw = newGw(config.PtrTo(true))
	if cont := p.newStreamContinuation(opts.gw, opts); cont != nil && cont.crossTarget {
		t.Fatal("same_model_only=true must not set crossTarget")
	}
	opts.gw = newGw(config.PtrTo(false))
	cont := p.newStreamContinuation(opts.gw, opts)
	if cont == nil {
		t.Fatal("same_model_only=false must stay eligible")
	}
	if !cont.crossTarget {
		t.Fatal("same_model_only=false must set crossTarget")
	}
}

func TestResolveCrossTargetContinuation(t *testing.T) {
	targets := []routing.UpstreamTarget{
		{Provider: "p", Model: "m1"},
		{Provider: "p", Model: "m2", Format: "anthropic"},
		{Provider: "p", Model: "m3", Format: routing.FormatOpenAIResponses},
		{Provider: "p", Model: "m4", Format: "gemini"},
		{Provider: "p", Model: "m5"},
	}
	// hop 1 from m1: anthropic and responses candidates skipped; the
	// gemini candidate is eligible (fresh per-attempt transformer).
	c, ci, ok := resolveCrossTargetContinuation(targets, 0, targets[0])
	if !ok || c.Model != "m4" || ci != 3 {
		t.Fatalf("candidate = %+v@%d ok=%v, want m4@3 (anthropic and responses skipped, gemini eligible)", c, ci, ok)
	}
	// hop 2 (multi-hop A→B→C): the CURRENT target is skipped even though
	// the scan re-starts after the original index — anchoring to idx
	// alone would re-offer the current target and record a same-target
	// resume as cross-target (round-1 M).
	c, ci, ok = resolveCrossTargetContinuation(targets, 0, targets[3])
	if !ok || c.Model != "m5" || ci != 4 {
		t.Fatalf("candidate = %+v@%d ok=%v, want m5@4 (the current target skipped)", c, ci, ok)
	}
	// candidates are resolved strictly AFTER the current index
	c, ci, ok = resolveCrossTargetContinuation(targets, 3, targets[3])
	if !ok || c.Model != "m5" || ci != 4 {
		t.Fatalf("candidate = %+v@%d ok=%v, want m5@4 (strictly after idx)", c, ci, ok)
	}
	// no eligible candidate: fall back to the same target
	if _, _, ok = resolveCrossTargetContinuation(targets[:2], 0, targets[0]); ok {
		t.Fatal("an anthropic-only tail must fall back (ok=false)")
	}
	if _, _, ok = resolveCrossTargetContinuation(targets, 4, targets[4]); ok {
		t.Fatal("the last index has no candidates (ok=false)")
	}
}

// newTwoProviderContinuationProxy builds the full-dispatch harness with a
// fallback chain across two upstreams (345cedc3): the cross-target
// continuation resolves the second provider's target when
// same_model_only=false.
func newTwoProviderContinuationProxy(t *testing.T, urlA, urlB string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(60)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled:       config.PtrTo(true),
		MaxAttempts:   2,
		SameModelOnly: config.PtrTo(false),
	}
	cfg.Providers = map[string]config.ProviderConfig{
		"prov-a": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
		"prov-b": {URL: urlB + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models: []config.AgentModel{
				{Provider: "prov-a", Model: "model-a"},
				{Provider: "prov-b", Model: "model-b"},
			},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken: "test-token",
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.Default())
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// TestStreamResponse_ContinuationCrossTarget pins the cross-target
// continuation end-to-end (345cedc3): a cut stream on target A resumes on
// target B with the partial answer prefilled — A sees exactly one call
// (no same-target re-dispatch), B sees exactly one (the continuation),
// and B's request carries the appended partial assistant message.
func TestStreamResponse_ContinuationCrossTarget(t *testing.T) {
	var callsA, callsB atomic.Int32
	var bodyB atomic.Pointer[[]byte]
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		// the cut stream: content seen, no finish_reason, no [DONE]
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n")
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsB.Add(1)
		body, _ := io.ReadAll(r.Body)
		bodyB.Store(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"world\"}}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer upstreamB.Close()

	P := newTwoProviderContinuationProxy(t, upstreamA.URL, upstreamB.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	P.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	respBody := rec.Body.String()
	if !strings.Contains(respBody, "hello ") || !strings.Contains(respBody, "world") {
		t.Errorf("expected the spliced cross-target answer, got: %s", respBody)
	}
	if got := callsA.Load(); got != 1 {
		t.Fatalf("expected exactly 1 call on the cut target, got %d", got)
	}
	if got := callsB.Load(); got != 1 {
		t.Fatalf("expected exactly 1 call on the cross target, got %d", got)
	}
	if bodyB.Load() == nil {
		t.Fatal("expected the cross-target continuation request")
	}
	var contPayload map[string]any
	if err := json.Unmarshal(*bodyB.Load(), &contPayload); err != nil {
		t.Fatalf("failed to parse the cross-target request body: %v", err)
	}
	msgs, ok := contPayload["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("expected 2 messages in the cross-target payload, got %d", len(msgs))
	}
	assistant, ok := msgs[1].(map[string]any)
	if !ok || assistant["role"] != "assistant" || assistant["content"] != "hello " {
		t.Fatalf("expected the partial-answer prefill, got %v", msgs[1])
	}
	// The usage attribution follows the SWAPPED target (round-0 lesson:
	// the swap was unpinned until this assertion existed — dropping it
	// silently credited model-a with model-b's spend).
	var prom bytes.Buffer
	P.Gateway().Metrics.WritePrometheus(&prom)
	if !strings.Contains(prom.String(), `nenya_tokens_estimated_total{agent="test-agent", direction="input", model="model-b", provider="prov-b"} 11`) {
		t.Fatalf("expected model-b usage attribution, got: %s", prom.String())
	}
	// The breaker credit is the strongest swap observable: the FINAL
	// outcome records on the RESOLVED target — dropping the swap credits
	// model-a with model-b's success (the original attempt on A released
	// its slot without an outcome, so A must show none).
	if !strings.Contains(prom.String(), `nenya_cb_successes_total{key="test-agent:prov-b:model-b"} 1`) {
		t.Fatalf("expected the breaker success on the resolved target, got: %s", prom.String())
	}
	assertInflightGaugeZero(t, P.Gateway())
}

// newThreeProviderContinuationProxy builds the full-dispatch harness with
// a THREE-target fallback chain and room for two hops (345cedc3 round-2):
// the loop-level hop-2 threading (the resolver invoked with the SWAPPED
// target) only binds when the chain has a candidate after the first
// cross-target resume.
func newThreeProviderContinuationProxy(t *testing.T, urlA, urlB, urlC string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(60)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.StreamContinuation = &config.StreamContinuationConfig{
		Enabled:       config.PtrTo(true),
		MaxAttempts:   3,
		SameModelOnly: config.PtrTo(false),
	}
	cfg.Providers = map[string]config.ProviderConfig{
		"prov-a": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
		"prov-b": {URL: urlB + "/v1/chat/completions", AuthStyle: "none"},
		"prov-c": {URL: urlC + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models: []config.AgentModel{
				{Provider: "prov-a", Model: "model-a"},
				{Provider: "prov-b", Model: "model-b"},
				{Provider: "prov-c", Model: "model-c"},
			},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken: "test-token",
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.Default())
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// TestStreamResponse_ContinuationCrossTargetMultiHop pins the loop-level
// hop-2 threading (345cedc3 round-2): a cut on A resumes on B, a second
// cut on B resumes on C — the resolver must be invoked with the SWAPPED
// target (anchoring to the original would re-offer B and never reach C),
// and the final outcome credits the LAST resolved target.
func TestStreamResponse_ContinuationCrossTargetMultiHop(t *testing.T) {
	var callsA, callsB, callsC atomic.Int32
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"alpha \"}}]}\n\n")
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"beta \"}}]}\n\n")
	}))
	defer upstreamB.Close()
	upstreamC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsC.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"gamma\"}}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer upstreamC.Close()

	P := newThreeProviderContinuationProxy(t, upstreamA.URL, upstreamB.URL, upstreamC.URL)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()

	P.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	respBody := rec.Body.String()
	for _, frag := range []string{"alpha ", "beta ", "gamma"} {
		if !strings.Contains(respBody, frag) {
			t.Errorf("expected the three-hop spliced answer fragment %q, got: %s", frag, respBody)
		}
	}
	if got := callsA.Load(); got != 1 {
		t.Fatalf("expected exactly 1 call on target A, got %d", got)
	}
	if got := callsB.Load(); got != 1 {
		t.Fatalf("expected exactly 1 call on target B (the hop-2 resolver must not re-offer it), got %d", got)
	}
	if got := callsC.Load(); got != 1 {
		t.Fatalf("expected exactly 1 call on target C, got %d", got)
	}
	// the final outcome credits the LAST resolved target
	var prom bytes.Buffer
	P.Gateway().Metrics.WritePrometheus(&prom)
	if !strings.Contains(prom.String(), `nenya_cb_successes_total{key="test-agent:prov-c:model-c"} 1`) {
		t.Fatalf("expected the breaker success on the final resolved target, got: %s", prom.String())
	}
	assertInflightGaugeZero(t, P.Gateway())
}
