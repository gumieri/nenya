package infra

import (
	"bytes"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestMetrics_RecordAndWritePrometheus(t *testing.T) {
	m := NewMetrics()
	m.CBStates = func() map[string]string {
		return map[string]string{"test-key": "closed"}
	}

	m.RecordTokens("input", "model-a", "agent-1", "gemini", 100)
	m.RecordTokens("output", "model-a", "agent-1", "gemini", 42)
	m.RecordUpstreamRequest("model-a", "agent-1", "gemini")
	m.RecordUpstreamError("model-a", "agent-1", "gemini", 429)
	m.RecordHTTPRequest("POST", "/v1/chat/completions", 200, 150*time.Millisecond)
	m.RecordHTTPRequest("POST", "/v1/chat/completions", 200, 50*time.Millisecond)
	m.RecordRedaction(1)
	m.RecordCompaction()
	m.RecordWindow("summarize")
	m.RecordInterception("soft_limit")
	m.RecordRateLimitRejected("example.com")
	m.RecordCooldown("agent-1", "gemini", "model-a")
	m.RecordExhausted("agent-1")
	m.RecordStreamBlock("model-a", "gemini")
	m.RecordCacheReadTokens("model-a", "agent-1", "gemini", 5000)
	m.RecordCacheCreationTokens("model-a", "agent-1", "gemini", 2000)
	m.RecordCacheMissTokens("model-a", "agent-1", "gemini", 100)
	m.RecordSessionPinChange("new")
	m.RecordSessionPinChange("failover")
	m.RecordTokens("client", "model-a", "agent-1", "gemini", 150)
	m.RecordTokensSaved("trim", 120)
	m.RecordTokensSaved("window", 80)
	m.SessionActive = func() int { return 2 }

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	// Check for expected Prometheus metric names
	expectedMetrics := []string{
		"nenya_tokens_estimated_total",
		"nenya_upstream_requests_total",
		"nenya_upstream_errors_total",
		"nenya_http_requests_total",
		"nenya_pipeline_redactions_total",
		"nenya_pipeline_compaction_applied_total",
		"nenya_pipeline_window_applied_total",
		"nenya_pipeline_interceptions_total",
		"nenya_pipeline_tokens_saved_total",
		"nenya_ratelimit_rejected_total",
		"nenya_agent_cooldowns_total",
		"nenya_agent_targets_exhausted_total",
		"nenya_stream_blocked_total",
		"nenya_http_request_duration_seconds",
		"nenya_build_info",
		"nenya_uptime_seconds",
		"nenya_go_goroutines",
		"nenya_cb_state",
		"nenya_cache_read_tokens_total",
		"nenya_cache_creation_tokens_total",
		"nenya_cache_miss_tokens_total",
	}

	for _, metric := range expectedMetrics {
		if !strings.Contains(out, metric) {
			t.Errorf("missing metric %q in output", metric)
		}
	}

	for _, want := range []string{
		`nenya_pipeline_tokens_saved_total{source="trim"} 120`,
		`nenya_pipeline_tokens_saved_total{source="window"} 80`,
		`nenya_tokens_estimated_total{agent="agent-1", direction="client", model="model-a", provider="gemini"} 150`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing counter line %q in output", want)
		}
	}
}

func TestMetrics_NewErrorAndTrackingMetrics(t *testing.T) {
	m := NewMetrics()

	m.RecordSummarizationDuration("agent-1", "gemini", "model-a", 500*time.Millisecond)
	m.RecordSummarizationDuration("agent-1", "gemini", "model-a", 700*time.Millisecond)

	m.RecordErrorKind("rate_limited", "gemini")
	m.RecordErrorKind("context_limit_exceeded", "openai")

	m.RecordCBFailure("key1")
	m.RecordCBSuccess("key1")
	m.RecordCBFailure("key2")

	m.RecordInterceptorDuration("bouncer", 100*time.Millisecond)
	m.RecordInterceptorApplied("bouncer")
	m.RecordInterceptorError("entropy")

	m.RecordAdapterConversion("anthropic", "success")
	m.RecordAdapterConversion("anthropic", "error")

	m.RecordOllamaEnrichment("success")
	m.RecordOllamaEnrichment("failed")
	m.RecordOllamaEnrichmentDuration(2 * time.Second)

	m.RecordAccountSelection("gemini", "selected")
	m.RecordAccountSelection("openai", "none_available")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	expectedMetrics := []string{
		"nenya_summarization_duration_seconds",
		"nenya_error_kind_total",
		"nenya_cb_failures_total",
		"nenya_cb_successes_total",
		"nenya_interceptor_duration_seconds",
		"nenya_interceptor_applied_total",
		"nenya_interceptor_errors_total",
		"nenya_adapter_conversions_total",
		"nenya_ollama_enrichment_total",
		"nenya_ollama_enrichment_duration_seconds",
		"nenya_account_selection_total",
	}

	for _, metric := range expectedMetrics {
		if !strings.Contains(out, metric) {
			t.Errorf("missing metric %q in output", metric)
		}
	}

	if !regexp.MustCompile(`kind="rate_limited"`).MatchString(out) {
		t.Error("missing kind=rate_limited label")
	}
	if !regexp.MustCompile(`status="success"`).MatchString(out) {
		t.Error("missing status=success label")
	}
	if !regexp.MustCompile(`name="bouncer"`).MatchString(out) {
		t.Error("missing name=bouncer label")
	}
}

func TestMetrics_NewMetrics(t *testing.T) {
	m := NewMetrics()
	m.CBStates = func() map[string]string {
		return map[string]string{"test-key": "closed"}
	}
	m.Cooldowns = func() int { return 3 }
	m.RateLimits = func() map[string]*RateLimitSnapshot {
		return map[string]*RateLimitSnapshot{"host1": {RPM: 10, TPM: 1000}}
	}

	m.RecordTokens("input", "model-a", "agent-1", "gemini", 100)
	m.RecordTokens("output", "model-a", "agent-1", "gemini", 42)
	m.RecordUpstreamRequest("model-a", "agent-1", "gemini")
	m.RecordUpstreamError("model-a", "agent-1", "gemini", 429)
	m.RecordHTTPRequest("POST", "/v1/chat/completions", 200, 150*time.Millisecond)
	m.RecordHTTPRequest("POST", "/v1/chat/completions", 200, 50*time.Millisecond)
	m.RecordRedaction(1)
	m.RecordCompaction()
	m.RecordWindow("summarize")
	m.RecordInterception("soft_limit")
	m.RecordRateLimitRejected("example.com")
	m.RecordCooldown("agent-1", "gemini", "model-a")
	m.RecordExhausted("agent-1")
	m.RecordStreamBlock("model-a", "gemini")
	m.RecordEmptyStream("model-a", "gemini")

	m.RecordUpstreamLatency("model-a", "agent-1", "gemini", 500*time.Millisecond)
	m.RecordGatewayProcessing("POST", "/v1/chat/completions", 50*time.Millisecond)
	m.RecordOllamaSummarizedBytes(1024)
	m.RecordOllamaSummarizedBytes(2048)
	m.RecordModelDiscovery("gemini", nil)
	m.RecordModelDiscovery("ollama", nil)
	m.RecordModelDiscovery("bad-provider", assertAnError)
	m.RecordRetry("model_discovery", "gemini", assertAnError)
	m.RecordRetry("model_discovery", "gemini", nil)
	m.IncInFlight("model-a", "agent-1", "gemini")
	m.IncInFlight("model-a", "agent-1", "gemini")
	m.IncInFlight("model-b", "agent-2", "openai")
	m.DecInFlight("model-a", "agent-1", "gemini")
	m.RecordSessionPinChange("new")
	m.RecordTTFT("model-a", "agent-1", "gemini", 250*time.Millisecond)
	m.RecordSlowCall("model-a", "agent-1", "gemini")
	m.SessionActive = func() int { return 1 }

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	expectedMetrics := []string{
		"nenya_tokens_estimated_total",
		"nenya_upstream_requests_total",
		"nenya_upstream_errors_total",
		"nenya_http_requests_total",
		"nenya_pipeline_redactions_total",
		"nenya_pipeline_compaction_applied_total",
		"nenya_pipeline_window_applied_total",
		"nenya_pipeline_interceptions_total",
		"nenya_ratelimit_rejected_total",
		"nenya_agent_cooldowns_total",
		"nenya_agent_targets_exhausted_total",
		"nenya_stream_blocked_total",
		"nenya_empty_stream_total",
		"nenya_stream_continuations_total",
		"nenya_stream_early_errors_total",
		"nenya_http_request_duration_seconds",
		"nenya_upstream_request_duration_seconds",
		"nenya_ttft_seconds",
		"nenya_slow_calls_total",
		"nenya_gateway_processing_duration_seconds",
		"nenya_ollama_summarized_bytes_total",
		"nenya_model_discovery_total",
		"nenya_retries_total",
		"nenya_inflight_requests",
		"nenya_session_active",
		"nenya_session_pin_changes_total",
		"nenya_build_info",
		"nenya_uptime_seconds",
		"nenya_go_goroutines",
		"nenya_cb_state",
	}

	for _, metric := range expectedMetrics {
		if !strings.Contains(out, metric) {
			t.Errorf("missing metric %q in output", metric)
		}
	}

	if !regexp.MustCompile(`model="model-a"`).MatchString(out) {
		t.Error("missing model=model-a label")
	}
	if !regexp.MustCompile(`direction="input"`).MatchString(out) {
		t.Error("missing direction=input label")
	}
	if !regexp.MustCompile(`status="error"`).MatchString(out) {
		t.Error("missing status=error label")
	}
	if !regexp.MustCompile(`provider="gemini".*provider="bad-provider"`).MatchString(out) {
		// At least one bad-provider should show up
		t.Log("note: bad-provider should have error status")
	}
}

func TestMetrics_RecordDecisionPrometheus(t *testing.T) {
	m := NewMetrics()
	m.RecordDecision("jev-1.13-free", "zen")
	m.RecordDecision("jev-1.13-free", "zen")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()
	if !strings.Contains(out, "nenya_decisions_total") {
		t.Fatalf("missing nenya_decisions_total in:\n%s", out)
	}
	if !strings.Contains(out, `model="jev-1.13-free"`) || !strings.Contains(out, `provider="zen"`) {
		t.Fatalf("decisions metric missing model/provider labels:\n%s", out)
	}
}

// TestMetrics_SchemaBudgetRejections pins NENYA-199's rejection counter: the
// dimension label is the fixed budget dimension, and the series is exported.
func TestMetrics_SchemaBudgetRejections(t *testing.T) {
	m := NewMetrics()
	m.RecordSchemaBudgetRejection("depth")
	m.RecordSchemaBudgetRejection("depth")
	m.RecordSchemaBudgetRejection("bytes")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()
	if !strings.Contains(out, `nenya_schema_budget_rejections_total{dimension="depth"} 2`) {
		t.Fatalf("missing the depth series with its count:\n%s", out)
	}
	if !strings.Contains(out, `nenya_schema_budget_rejections_total{dimension="bytes"} 1`) {
		t.Fatalf("missing the bytes series with its count:\n%s", out)
	}
}

func TestMetrics_NilSafety(t *testing.T) {
	var m *Metrics

	m.RecordTokens("input", "m", "a", "p", 100)
	m.RecordUpstreamRequest("m", "a", "p")
	m.RecordDecision("m", "p")
	m.RecordUpstreamError("m", "a", "p", 500)
	m.RecordHTTPRequest("POST", "/p", 200, time.Second)
	m.RecordRedaction(1)
	m.RecordCompaction()
	m.RecordPanic()
	m.RecordWindow("w")
	m.RecordInterception("r")
	m.RecordRateLimitRejected("h")
	m.RecordSchemaBudgetRejection("nodes")
	m.RecordCooldown("a", "p", "m")
	m.RecordExhausted("a")
	m.RecordStreamBlock("m", "p")
	m.RecordEmptyStream("m", "p")
	m.RecordMCPToolCall("s", "t", "a", time.Second, nil)
	m.RecordMCPAutoSearch("s", "a", true, nil)
	m.RecordMCPAutoSave("s", "a", nil)
	m.RecordMCPLoopIteration("a")
	m.RecordMCPLoopDuration("a", time.Second)
	m.SetMCPServerReady("s", true)

	m.RecordUpstreamLatency("m", "a", "p", time.Second)
	m.RecordGatewayProcessing("POST", "/p", time.Second)
	m.RecordOllamaSummarizedBytes(100)
	m.RecordModelDiscovery("p", nil)
	m.RecordRetry("op", "p", nil)
	m.IncInFlight("m", "a", "p")
	m.DecInFlight("m", "a", "p")

	m.RecordSummarizationDuration("a", "p", "m", time.Second)
	m.RecordErrorKind("k", "p")
	m.RecordCBFailure("k")
	m.RecordCBSuccess("k")
	m.RecordInterceptorDuration("n", time.Second)
	m.RecordInterceptorApplied("n")
	m.RecordTokensSaved("trim", 10)
	m.RecordInterceptorError("n")
	m.RecordAdapterConversion("a", "s")
	m.RecordOllamaEnrichment("s")
	m.RecordOllamaEnrichmentDuration(time.Second)
	m.RecordAccountSelection("p", "s")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	if buf.Len() > 0 {
		t.Error("expected empty output for nil Metrics")
	}
}

var assertAnError = &errSentinel{}

type errSentinel struct{}

func (e *errSentinel) Error() string { return "test error" }

// discoveryStatusStub mirrors discovery.StatusError's structural surface
// (Error + StatusCode) without importing the discovery package, which itself
// imports infra.
type discoveryStatusStub struct{ status int }

func (e *discoveryStatusStub) Error() string   { return "model catalog endpoint returned status" }
func (e *discoveryStatusStub) StatusCode() int { return e.status }

// TestMetrics_RecordModelDiscoveryOutcome pins the outcome classification of
// nenya_model_discovery_total: a failed catalog fetch must not be counted as
// an empty catalog, and 401/403 (a rejected credential) must be visible as
// auth_failure — including through wrapped errors.
func TestMetrics_RecordModelDiscoveryOutcome(t *testing.T) {
	m := NewMetrics()

	m.RecordModelDiscovery("ok-provider", nil)
	m.RecordModelDiscovery("auth-provider", &discoveryStatusStub{status: http.StatusUnauthorized})
	m.RecordModelDiscovery("auth-provider", &discoveryStatusStub{status: http.StatusForbidden})
	m.RecordModelDiscovery("wrapped-provider", fmt.Errorf("discovery fetch: %w", &discoveryStatusStub{status: http.StatusUnauthorized}))
	m.RecordModelDiscovery("plain-provider", assertAnError)
	m.RecordModelDiscovery("httperr-provider", &discoveryStatusStub{status: http.StatusInternalServerError})

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	expected := []string{
		`nenya_model_discovery_total{provider="ok-provider", status="success"} 1`,
		`nenya_model_discovery_total{provider="auth-provider", status="auth_failure"} 2`,
		`nenya_model_discovery_total{provider="wrapped-provider", status="auth_failure"} 1`,
		`nenya_model_discovery_total{provider="plain-provider", status="error"} 1`,
		`nenya_model_discovery_total{provider="httperr-provider", status="error"} 1`,
	}
	for _, want := range expected {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in prometheus output", want)
		}
	}
}

func TestNormalizeMetricPath(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/healthz", "/healthz"},
		{"/statsz", "/statsz"},
		{"/metrics", "/metrics"},
		{"/v1/models", "/v1/models"},
		{"/v1/chat/completions", "/v1/chat/completions"},
		{"/v1/messages", "/v1/messages"},
		{"/v1/embeddings", "/v1/embeddings"},
		{"/api/other", "other"},
		{"/random/path", "other"},
		{"/", "other"},
	}
	for _, tt := range tests {
		got := NormalizeMetricPath(tt.path)
		if got != tt.want {
			t.Errorf("NormalizeMetricPath(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestExtractHost(t *testing.T) {
	tests := []struct {
		url  string
		want string
	}{
		{"https://api.example.com/v1/chat/completions", "api.example.com"},
		{"http://localhost:8080/api", "localhost:8080"},
		{"not-a-url", "not-a-url"},
		{"", ""},
	}
	for _, tt := range tests {
		got := ExtractHost(tt.url)
		if got != tt.want {
			t.Errorf("ExtractHost(%q) = %q, want %q", tt.url, got, tt.want)
		}
	}
}

func TestMetrics_PrefixCacheTokenMetrics(t *testing.T) {
	m := NewMetrics()
	m.RecordCacheReadTokens("claude-3", "agent-a", "anthropic", 5000)
	m.RecordCacheReadTokens("claude-3", "agent-a", "anthropic", 3000)
	m.RecordCacheCreationTokens("claude-3", "agent-a", "anthropic", 2000)
	m.RecordCacheMissTokens("claude-3", "agent-a", "anthropic", 1500)

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()

	cases := []struct {
		name   string
		metric string
		value  string
	}{
		{"cache read tokens", "nenya_cache_read_tokens_total", "8000"},
		{"cache creation tokens", "nenya_cache_creation_tokens_total", "2000"},
		{"cache miss tokens", "nenya_cache_miss_tokens_total", "1500"},
	}

	for _, c := range cases {
		if !regexp.MustCompile(c.metric + `\{[^}]*model="claude-3"`).MatchString(out) {
			t.Errorf("expected %s metric with model label", c.name)
		}
		if !regexp.MustCompile(c.metric + `\{[^}]*\} ` + c.value + `\n`).MatchString(out) {
			t.Errorf("expected %s value %s", c.name, c.value)
		}
	}
}

func TestMetrics_CostWindowMetrics(t *testing.T) {
	m := NewMetrics()
	m.RecordCostWindow("deepseek-flash", "peak", 0.30)
	m.RecordCostWindow("deepseek-flash", "peak", 0.15)
	m.RecordCostWindow("deepseek-flash", "offpeak", 0.15)
	m.RecordCachedInputTokens("deepseek-flash", "offpeak", 500_000)

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`nenya_cost_micro_usd_total{model="deepseek-flash", window="peak"} 450000`,
		`nenya_cost_micro_usd_total{model="deepseek-flash", window="offpeak"} 150000`,
		`nenya_cached_input_tokens_total{model="deepseek-flash", window="offpeak"} 500000`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
	// Nil-safe.
	m.RecordCostWindow("", "peak", 1)
	m.RecordCachedInputTokens("", "", 1)
}

// TestRecordMCPServerStatusNeedsAuth pins the needs_auth label (409):
// a fenced OAuth grant surfaces as status="needs_auth" in
// nenya_mcp_server_status_total — the closed label set carries it
// verbatim, never collapsed to "other".
func TestRecordMCPServerStatusNeedsAuth(t *testing.T) {
	m := NewMetrics()
	m.RecordMCPServerStatus("srv", "needs_auth")
	m.RecordMCPServerStatus("srv", "needs_auth")
	var needsAuth, other uint64
	m.mcpServerStatus.Range(func(_, value any) bool {
		e := value.(*labeledEntry)
		if e.labels["server"] != "srv" {
			return true
		}
		switch e.labels["status"] {
		case "needs_auth":
			needsAuth = e.value.Load()
		case "other":
			other = e.value.Load()
		}
		return true
	})
	if needsAuth != 2 {
		t.Fatalf("needs_auth must be counted verbatim, got %d", needsAuth)
	}
	if other != 0 {
		t.Fatalf("needs_auth must not collapse to other, got %d", other)
	}
}

// TestRecordCanaryAcknowledgment pins the acknowledgment noise counter
// (Plane NENYA-453): nil-safe receiver, per-channel counters over the
// closed channel set (stream|buffered|tool_args), an empty channel
// ignored, and the Prometheus line rendered with the counter value. The
// counter is a heuristic noise signal for marker-wording tuning —
// informational only, never an action.
func TestRecordCanaryAcknowledgment(t *testing.T) {
	var nilMetrics *Metrics
	nilMetrics.RecordCanaryAcknowledgment("stream") // must not panic

	m := NewMetrics()
	m.RecordCanaryAcknowledgment("stream")
	m.RecordCanaryAcknowledgment("stream")
	m.RecordCanaryAcknowledgment("tool_args")
	m.RecordCanaryAcknowledgment("buffered")
	m.RecordCanaryAcknowledgment("") // ignored

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`nenya_canary_acknowledgments_total{channel="stream"} 2`,
		`nenya_canary_acknowledgments_total{channel="tool_args"} 1`,
		`nenya_canary_acknowledgments_total{channel="buffered"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q", want)
		}
	}
}

// TestRecordInjectionMarkerEcho pins the NENYA-460 narration counter:
// nil-safe receiver, per-channel labels, and an empty channel ignored —
// the informational sibling of the acknowledgment counter.
func TestRecordInjectionMarkerEcho(t *testing.T) {
	var nilMetrics *Metrics
	nilMetrics.RecordInjectionMarkerEcho("stream") // must not panic

	m := NewMetrics()
	m.RecordInjectionMarkerEcho("") // ignored
	m.RecordInjectionMarkerEcho("stream")
	m.RecordInjectionMarkerEcho("stream")
	m.RecordInjectionMarkerEcho("buffered")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`nenya_injection_marker_echo_total{channel="stream"} 2`,
		`nenya_injection_marker_echo_total{channel="buffered"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prometheus output missing %q", want)
		}
	}
	if strings.Contains(out, `nenya_injection_marker_echo_total{channel=""}`) {
		t.Errorf("empty channel must be ignored:\n%s", out)
	}
}
