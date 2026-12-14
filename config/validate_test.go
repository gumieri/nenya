package config

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateProviderResponseHeaderTimeout(t *testing.T) {
	tests := []struct {
		name    string
		seconds int
		wantErr bool
		wantMsg string
	}{
		{"unset is valid", 0, false, ""},
		{"positive is valid", 120, false, ""},
		{"max 24h is valid", MaxTimeoutSeconds, false, ""},
		{"negative fails", -1, true, `providers["p"].response_header_timeout_seconds must be non-negative (set to 0 to fall back to timeout_seconds or the 30s default), got -1`},
		{"exceeds 24h fails", MaxTimeoutSeconds + 1, true, fmt.Sprintf(`providers["p"].response_header_timeout_seconds exceeds maximum allowed value (%d seconds / 24 hours), got %d`, MaxTimeoutSeconds, MaxTimeoutSeconds+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			providers := map[string]*Provider{"p": {ResponseHeaderTimeoutSeconds: tt.seconds}}
			errs := validateProviders(context.Background(), providers, nil, testLogger())
			if tt.wantErr {
				if len(errs) != 1 {
					t.Fatalf("expected 1 error, got %v", errs)
				}
				if errs[0] != tt.wantMsg {
					t.Errorf("error = %q, want %q", errs[0], tt.wantMsg)
				}
				return
			}
			if len(errs) != 0 {
				t.Errorf("expected no errors, got %v", errs)
			}
		})
	}
}

func TestValidateTFIDFQuerySource(t *testing.T) {
	tests := []struct {
		source string
		hasErr bool
	}{
		{"", false},
		{"prior_messages", false},
		{"self", false},
		{"invalid", true},
	}
	for _, tt := range tests {
		errs := validateTFIDFQuerySource(tt.source)
		got := len(errs) > 0
		if got != tt.hasErr {
			t.Errorf("validateTFIDFQuerySource(%q) errors=%v, want hasErr=%v", tt.source, errs, tt.hasErr)
		}
	}
}

func TestValidateAgentStrategies(t *testing.T) {
	valid := []string{"", "round-robin", "fallback", "sticky"}
	invalid := []string{"random", "sticky+", "ROUND-ROBIN"}
	for _, s := range valid {
		errs := validateAgentStrategies(map[string]AgentConfig{"a": {Strategy: s}})
		if len(errs) != 0 {
			t.Errorf("strategy %q should be valid, got %v", s, errs)
		}
	}
	for _, s := range invalid {
		errs := validateAgentStrategies(map[string]AgentConfig{"a": {Strategy: s}})
		if len(errs) == 0 {
			t.Errorf("strategy %q should be invalid", s)
		}
	}
}

func TestValidateStickySessionTTL(t *testing.T) {
	ok := map[string]AgentConfig{"a": {Strategy: "sticky", StickySessionTTLSeconds: 3600}}
	if errs := validateStickySessionTTL(ok); len(errs) != 0 {
		t.Errorf("valid TTL got errors: %v", errs)
	}
	neg := map[string]AgentConfig{"a": {Strategy: "sticky", StickySessionTTLSeconds: -1}}
	if errs := validateStickySessionTTL(neg); len(errs) == 0 {
		t.Error("negative TTL should be invalid")
	}
	exceed := map[string]AgentConfig{"a": {Strategy: "sticky", StickySessionTTLSeconds: 99999}}
	if errs := validateStickySessionTTL(exceed); len(errs) == 0 {
		t.Error("TTL above 24h should be invalid")
	}
	// NENYA-196: pins and affinity resolve for every strategy, so the TTL is
	// validated for non-sticky agents too.
	nonSticky := map[string]AgentConfig{"a": {Strategy: "round-robin", StickySessionTTLSeconds: -5}}
	if errs := validateStickySessionTTL(nonSticky); len(errs) == 0 {
		t.Error("TTL validation must apply to non-sticky agents as well")
	}
	nonStickyOK := map[string]AgentConfig{"a": {Strategy: "round-robin", StickySessionTTLSeconds: 3600}}
	if errs := validateStickySessionTTL(nonStickyOK); len(errs) != 0 {
		t.Errorf("valid non-sticky TTL got errors: %v", errs)
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestValidateProviderConcurrencyLimits(t *testing.T) {
	ok := &Config{
		Providers: map[string]ProviderConfig{
			"zai-coding-plan": {
				MaxConcurrentRequests: 5,
				ModelConcurrency:      map[string]int{"glm-5.3": 5, "glm-5.3-flash": 50, "free": 0},
			},
		},
	}
	if errs := validateProviderRateLimits(ok); len(errs) != 0 {
		t.Errorf("valid concurrency config got errors: %v", errs)
	}

	negProvider := &Config{
		Providers:  map[string]ProviderConfig{"p": {MaxConcurrentRequests: -1}},
		Governance: GovernanceConfig{MaxConcurrentRequests: -2},
	}
	errs := validateProviderRateLimits(negProvider)
	if len(errs) != 2 {
		t.Fatalf("negative caps should yield 2 errors, got %v", errs)
	}

	negModel := &Config{
		Providers: map[string]ProviderConfig{"p": {ModelConcurrency: map[string]int{"m": -3}}},
	}
	if errs := validateProviderRateLimits(negModel); len(errs) != 1 {
		t.Fatalf("negative model limit should yield 1 error, got %v", errs)
	}

	emptyKey := &Config{
		Providers: map[string]ProviderConfig{"p": {ModelConcurrency: map[string]int{"": 5}}},
	}
	if errs := validateProviderRateLimits(emptyKey); len(errs) != 1 {
		t.Fatalf("empty model key should yield 1 error, got %v", errs)
	}
}

func TestValidatePatternsToList(t *testing.T) {
	logger := testLogger()
	tests := []struct {
		name    string
		label   string
		pattern string
		isValid bool
	}{
		{"valid_regex", "test", `[a-z]+`, true},
		{"invalid_regex", "test", `[invalid`, false},
		{"empty_pattern", "test", ``, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validatePatternsToList(tt.label, []string{tt.pattern}, logger)
			got := len(errs) == 0
			if got != tt.isValid {
				t.Errorf("validatePatternsToList(%q, [%q]) = %v, want isValid=%v", tt.label, tt.pattern, errs, tt.isValid)
			}
		})
	}
}

func TestValidateEntropyConfig(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		thresh  float64
		minTok  int
		wantErr bool
	}{
		{"disabled", false, 0, 0, false},
		{"valid", true, 4.0, 16, false},
		{"threshold_zero", true, 0, 16, true},
		{"threshold_too_high", true, 9.0, 16, true},
		{"min_token_too_low", true, 4.0, 4, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sf := BouncerConfig{
				EntropyEnabled:   tt.enabled,
				EntropyThreshold: tt.thresh,
				EntropyMinToken:  tt.minTok,
			}
			errs := validateEntropyConfig(sf)
			got := len(errs) > 0
			if got != tt.wantErr {
				t.Errorf("validateEntropyConfig(%+v) = %v, want err=%v", sf, errs, tt.wantErr)
			}
		})
	}
}

func TestApplyAuthHeader(t *testing.T) {
	tests := []struct {
		name      string
		authStyle string
		wantAuth  string
		wantGoog  string
		wantErr   bool
	}{
		{"bearer", "bearer", "Bearer mykey", "", false},
		{"bearer_goog", "bearer+x-goog", "Bearer mykey", "mykey", false},
		{"none", "none", "", "", false},
		{"unsupported", "custom", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", "/", http.NoBody)
			provider := &Provider{
				APIKey:    "mykey",
				AuthStyle: tt.authStyle,
			}
			err := applyAuthHeader(req, provider)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := req.Header.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
			}
			if got := req.Header.Get("X-Goog-Api-Key"); got != tt.wantGoog {
				t.Errorf("x-goog-api-key = %q, want %q", got, tt.wantGoog)
			}
		})
	}
}

func TestOllamaHealthURL(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"http://localhost:11434/api/generate", "http://localhost:11434/api/tags"},
		{"http://localhost:11434/v1/chat/completions", "http://localhost:11434/api/tags"},
		{"http://ollama:11434", "http://ollama:11434"},
	}
	for _, tt := range tests {
		got := OllamaHealthURL(tt.input)
		if got != tt.want {
			t.Errorf("OllamaHealthURL(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestValidateOllamaHealth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ok := validateOllamaHealth(context.Background(), server.URL, "", "")
	if !ok {
		t.Error("expected health check to pass")
	}
}

func TestValidateOllamaHealth_Failure(t *testing.T) {
	ok := validateOllamaHealth(context.Background(), "http://127.0.0.1:1/nonexistent", "", "")
	if ok {
		t.Error("expected health check to fail")
	}
}

func TestCalculateBackoff(t *testing.T) {
	d0 := calculateBackoff(0)
	if d0 < 500*time.Millisecond {
		t.Errorf("expected backoff >= 500ms, got %v", d0)
	}

	d1 := calculateBackoff(1)
	if d1 < d0 {
		t.Errorf("expected backoff to increase, got %v < %v", d1, d0)
	}

	d10 := calculateBackoff(10)
	if d10 > 10*time.Second {
		t.Errorf("expected backoff cap ~8s, got %v", d10)
	}
}

func TestValidateConfigurationWithPing(t *testing.T) {
	logger := testLogger()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(false),
		},
	}

	err := ValidateConfigurationWithPing(context.Background(), cfg, &SecretsConfig{}, logger, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateConfiguration_OllamaEnginePing(t *testing.T) {
	logger := testLogger()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(true),
			Engine: EngineRef{
				Provider: "ollama",
			},
		},
		Providers: map[string]ProviderConfig{
			"ollama": {URL: server.URL},
		},
	}

	secrets := &SecretsConfig{
		ProviderKeys: map[string]string{
			"ollama": "",
		},
	}

	err := ValidateConfigurationWithPing(context.Background(), cfg, secrets, logger, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateConfiguration_OllamaEngine_NotReachable(t *testing.T) {
	logger := testLogger()

	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(true),
			Engine: EngineRef{
				Provider: "ollama",
			},
		},
		Providers: map[string]ProviderConfig{
			"ollama": {URL: "http://127.0.0.1:1/bogus"},
		},
	}

	secrets := &SecretsConfig{
		ProviderKeys: map[string]string{
			"ollama": "",
		},
	}

	err := ValidateConfigurationWithPing(context.Background(), cfg, secrets, logger, true)
	if err == nil {
		t.Error("expected error for unreachable Ollama engine")
	}
}

func TestCollectValidationErrors(t *testing.T) {
	logger := testLogger()
	cfg := &Config{}
	providers := make(map[string]*Provider)

	errs := collectValidationErrors(context.Background(), cfg, providers, false, logger)
	for _, e := range errs {
		t.Logf("validation error: %s", e)
	}
}

// TestValidateMaxBodyBytesNegative pins the negative max_body_bytes load
// rejection (f52630ed round 2) and the overflow upper bound (round 3): a
// negative cap would poison the decode budget's sign-sensitive reservation
// arithmetic, and a cap near MaxInt64 would overflow the budget multiply
// into negatives — load validation refuses both before any gateway can
// serve.
func TestValidateMaxBodyBytesNegative(t *testing.T) {
	logger := testLogger()

	negative := &Config{Server: ServerConfig{MaxBodyBytes: -1}}
	errs := collectValidationErrors(context.Background(), negative, map[string]*Provider{}, false, logger)
	found := false
	for _, e := range errs {
		if strings.Contains(e, "server.max_body_bytes must be >= 0, got -1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("negative max_body_bytes not rejected: %v", errs)
	}

	overflow := &Config{Server: ServerConfig{MaxBodyBytes: int64(1) << 62}}
	errs = collectValidationErrors(context.Background(), overflow, map[string]*Provider{}, false, logger)
	found = false
	for _, e := range errs {
		if strings.Contains(e, "server.max_body_bytes must be <=") {
			found = true
		}
	}
	if !found {
		t.Fatalf("overflowing max_body_bytes not rejected: %v", errs)
	}

	for _, valid := range []int64{0, 1 << 20, 1 << 40} {
		ok := &Config{Server: ServerConfig{MaxBodyBytes: valid}}
		errs := collectValidationErrors(context.Background(), ok, map[string]*Provider{}, false, logger)
		for _, e := range errs {
			if strings.Contains(e, "max_body_bytes") {
				t.Fatalf("valid max_body_bytes %d rejected: %s", valid, e)
			}
		}
	}
}

func TestValidateOllamaEngine_NoPing(t *testing.T) {
	logger := testLogger()
	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(true),
		},
	}
	providers := make(map[string]*Provider)

	err := validateOllamaEngine(context.Background(), cfg, providers, false, logger)
	if err != nil {
		t.Errorf("expected no error when ping disabled, got: %v", err)
	}
}

func TestValidateOllamaEngine_Disabled(t *testing.T) {
	logger := testLogger()
	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(false),
		},
	}
	providers := make(map[string]*Provider)

	err := validateOllamaEngine(context.Background(), cfg, providers, true, logger)
	if err != nil {
		t.Errorf("expected no error when bouncer disabled, got: %v", err)
	}
}

func TestValidateOllamaEngine_NoProvider(t *testing.T) {
	logger := testLogger()
	cfg := &Config{
		Bouncer: BouncerConfig{
			Enabled: PtrTo(true),
			Engine: EngineRef{
				Provider: "nonexistent",
			},
		},
	}
	providers := make(map[string]*Provider)

	err := validateOllamaEngine(context.Background(), cfg, providers, true, logger)
	if err != nil {
		t.Errorf("expected no error when provider missing, got: %v", err)
	}
}

func TestValidateWithMinimalRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	logger := testLogger()
	provider := &Provider{
		URL:       server.URL + "/v1/chat/completions",
		APIKey:    "test-key",
		AuthStyle: "bearer",
	}

	err := validateWithMinimalRequest(context.Background(), provider, nil, logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateWithMinimalRequest_Unauthorized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	logger := testLogger()
	provider := &Provider{
		URL:       server.URL + "/v1/chat/completions",
		APIKey:    "wrong-key",
		AuthStyle: "bearer",
	}

	err := validateWithMinimalRequest(context.Background(), provider, nil, logger)
	if err == nil || !strings.Contains(err.Error(), "API key rejected") {
		t.Errorf("expected 'API key rejected' error, got: %v", err)
	}
}

func TestValidateWithMinimalRequest_UnexpectedStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	logger := testLogger()
	provider := &Provider{
		URL:       server.URL + "/v1/chat/completions",
		APIKey:    "test-key",
		AuthStyle: "bearer",
	}

	err := validateWithMinimalRequest(context.Background(), provider, nil, logger)
	if err == nil {
		t.Error("expected error for 404")
	}
}

func TestCloseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	resp, err := http.Get(server.URL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	closeBody(resp)
	closeBody(nil)
}

func TestValidateUpstreamTimeoutSeconds(t *testing.T) {
	tests := []struct {
		name       string
		v          *int
		wantErr    bool
		wantErrMsg string
	}{
		{"nil passes", nil, false, ""},
		{"zero passes", PtrTo(0), false, ""},
		{"positive passes", PtrTo(300), false, ""},
		{"large positive passes", PtrTo(86400), false, ""},
		{"very large positive passes", PtrTo(2147483647), false, ""},
		{"negative fails", PtrTo(-1), true, "governance.upstream_timeout_seconds must be non-negative (set to 0 for unlimited), got -1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateUpstreamTimeoutSeconds(tt.v)
			hasErr := len(errs) > 0
			if hasErr != tt.wantErr {
				t.Errorf("validateUpstreamTimeoutSeconds() = %v, want hasErr=%v", errs, tt.wantErr)
				return
			}
			if tt.wantErrMsg != "" && (len(errs) != 1 || errs[0] != tt.wantErrMsg) {
				t.Errorf("validateUpstreamTimeoutSeconds() = %v, want exact error %q", errs, tt.wantErrMsg)
			}
		})
	}
}

func TestValidateStreamIdleTimeoutSeconds(t *testing.T) {
	tests := []struct {
		name       string
		v          *int
		wantErr    bool
		wantErrMsg string
	}{
		{"nil passes", nil, false, ""},
		{"zero passes", PtrTo(0), false, ""},
		{"positive passes", PtrTo(120), false, ""},
		{"large positive passes", PtrTo(86400), false, ""},
		{"negative fails", PtrTo(-1), true, "governance.stream_idle_timeout_seconds must be non-negative (set to 0 to disable stall detection), got -1"},
		{"exceeds 86400 fails", PtrTo(86401), true, "governance.stream_idle_timeout_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got 86401"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateStreamIdleTimeoutSeconds(tt.v)
			hasErr := len(errs) > 0
			if hasErr != tt.wantErr {
				t.Errorf("validateStreamIdleTimeoutSeconds() = %v, want hasErr=%v", errs, tt.wantErr)
				return
			}
			if tt.wantErrMsg != "" && (len(errs) != 1 || errs[0] != tt.wantErrMsg) {
				t.Errorf("validateStreamIdleTimeoutSeconds() = %v, want exact error %q", errs, tt.wantErrMsg)
			}
		})
	}
}

func TestValidateBootstrapBufferBytes(t *testing.T) {
	tests := []struct {
		name       string
		v          int
		wantErr    bool
		wantErrMsg string
	}{
		{"zero disables", 0, false, ""},
		{"256KB passes", 256 * 1024, false, ""},
		{"1MiB passes", 1 << 20, false, ""},
		{"negative fails", -1, true, "governance.stream_bootstrap_buffer_bytes must be non-negative (0 disables bootstrap buffering), got -1"},
		{"exceeds 1MiB fails", (1 << 20) + 1, true, fmt.Sprintf("governance.stream_bootstrap_buffer_bytes exceeds maximum allowed value (%d bytes), got %d", MaxBootstrapBufferBytes, (1<<20)+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateBootstrapBufferBytes(tt.v)
			if hasErr := len(errs) > 0; hasErr != tt.wantErr {
				t.Errorf("validateBootstrapBufferBytes(%d) = %v, want hasErr=%v", tt.v, errs, tt.wantErr)
				return
			}
			if tt.wantErrMsg != "" && (len(errs) != 1 || errs[0] != tt.wantErrMsg) {
				t.Errorf("validateBootstrapBufferBytes(%d) = %v, want exact error %q", tt.v, errs, tt.wantErrMsg)
			}
		})
	}
}

func TestValidateStickyProvider(t *testing.T) {
	valid := map[string]AgentConfig{
		"a": {Strategy: "fallback", StickyProvider: ""},
		"b": {Strategy: "fallback", StickyProvider: "off"},
		"c": {Strategy: "fallback", StickyProvider: "lenient"},
		"d": {Strategy: "fallback", StickyProvider: "strict"},
	}
	if errs := validateAgentStrategies(valid); len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}

	invalid := map[string]AgentConfig{
		"a": {Strategy: "fallback", StickyProvider: "maybe"},
	}
	errs := validateAgentStrategies(invalid)
	if len(errs) != 1 || !strings.Contains(errs[0], "sticky_provider") {
		t.Fatalf("expected sticky_provider error, got %v", errs)
	}
}

func TestValidateCacheAware(t *testing.T) {
	valid := map[string]AgentConfig{
		"a": {Strategy: "fallback", CacheAware: ""},
		"b": {Strategy: "fallback", CacheAware: "off"},
		"c": {Strategy: "fallback", CacheAware: "auto"},
		"d": {Strategy: "fallback", CacheAware: "force"},
	}
	if errs := validateAgentStrategies(valid); len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}

	invalid := map[string]AgentConfig{
		"a": {Strategy: "fallback", CacheAware: "sometimes"},
	}
	errs := validateAgentStrategies(invalid)
	if len(errs) != 1 || !strings.Contains(errs[0], "cache_aware") {
		t.Fatalf("expected cache_aware error, got %v", errs)
	}
}

func TestValidateModelAliases(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{
			"bad-empty-key":   {ModelAliases: map[string]string{"": "x"}},
			"bad-empty-value": {ModelAliases: map[string]string{"claude-haiku-4.5": ""}},
			"good":            {ModelAliases: map[string]string{"claude-haiku-4.5": "claude-haiku-4-5"}},
		},
	}
	errs := validateProviderModelAliases(cfg.Providers)
	if len(errs) != 2 {
		t.Fatalf("expected 2 alias errors, got %v", errs)
	}
}

// newSpotlightTestConfig returns a minimal config suitable for
// validateSpotlightConfig: one agent entry and no spotlight block yet.
func newSpotlightTestConfig() *Config {
	return &Config{
		Agents: map[string]AgentConfig{
			"test": {},
		},
	}
}

func TestValidateSpotlightConfig(t *testing.T) {
	enabled, disabled, historyOff := true, false, false
	spot := func(mode string, maxBytes int) *SpotlightConfig {
		return &SpotlightConfig{Enabled: &enabled, Mode: mode, MaxToolResultBytes: maxBytes}
	}

	t.Run("valid global", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot(SpotlightModeDatamarking, 2048)
		cfg.Governance.Spotlight.HistoryEnabled = &enabled
		if errs := validateSpotlightConfig(cfg); len(errs) != 0 {
			t.Errorf("expected no errors, got %v", errs)
		}
	})

	t.Run("invalid mode", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot("bogus", 2048)
		errs := validateSpotlightConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "governance.spotlight.mode") {
			t.Errorf("expected mode error, got %v", errs)
		}
	})

	t.Run("global-only byte cap rejected on agent", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot(SpotlightModeDelimiters, 2048)
		agent := cfg.Agents["test"]
		agent.Spotlight = &SpotlightConfig{MaxToolResultBytes: 512}
		cfg.Agents["test"] = agent
		errs := validateSpotlightConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "max_tool_result_bytes is global-only") {
			t.Errorf("expected global-only error, got %v", errs)
		}
	})

	t.Run("agent override surface", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot(SpotlightModeDelimiters, 2048)
		agent := cfg.Agents["test"]
		agent.Spotlight = &SpotlightConfig{Enabled: &disabled, HistoryEnabled: &historyOff}
		cfg.Agents["test"] = agent
		errs := validateSpotlightConfig(cfg)
		if len(errs) != 0 {
			t.Errorf("expected agent enabled/history accepted, got %v", errs)
		}
		agent = cfg.Agents["test"]
		agent.Spotlight = &SpotlightConfig{Enabled: &disabled, HistoryEnabled: &enabled}
		cfg.Agents["test"] = agent
		errs = validateSpotlightConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "contradictory") {
			t.Errorf("expected contradictory error, got %v", errs)
		}
	})

	t.Run("negative global byte cap rejected", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot(SpotlightModeDelimiters, -1)
		errs := validateSpotlightConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "max_tool_result_bytes") {
			t.Errorf("expected negative-cap error, got %v", errs)
		}
	})

	t.Run("agent mode rejected as global-only", func(t *testing.T) {
		cfg := newSpotlightTestConfig()
		cfg.Governance.Spotlight = spot(SpotlightModeDelimiters, 2048)
		agent := cfg.Agents["test"]
		agent.Spotlight = &SpotlightConfig{Mode: SpotlightModeDatamarking}
		cfg.Agents["test"] = agent
		errs := validateSpotlightConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "mode is global-only") {
			t.Errorf("expected agent mode error, got %v", errs)
		}
	})
}

func TestValidateInjectionEscalation(t *testing.T) {
	enabled := true
	engine := &EngineRef{Provider: "stub", Model: "classifier"}
	mkCfg := func(esc *InjectionEscalationConfig) *Config {
		esc.Engine = engine
		return &Config{Governance: GovernanceConfig{
			Injection: &InjectionConfig{Enabled: &enabled, Escalation: esc},
		}}
	}

	t.Run("enabled requires engine", func(t *testing.T) {
		cfg := &Config{Governance: GovernanceConfig{
			Injection: &InjectionConfig{Enabled: &enabled, Escalation: &InjectionEscalationConfig{Enabled: &enabled, MinScore: 1}},
		}}
		errs := validateInjectionEscalation(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "requires engine") {
			t.Errorf("expected engine-required error, got %v", errs)
		}
	})

	t.Run("band ordering", func(t *testing.T) {
		cfg := mkCfg(&InjectionEscalationConfig{Enabled: &enabled, MinScore: 3, MaxScore: 3})
		errs := validateInjectionEscalation(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "greater than min_score") {
			t.Errorf("expected band-order error, got %v", errs)
		}
	})

	t.Run("negative budgets rejected", func(t *testing.T) {
		cfg := mkCfg(&InjectionEscalationConfig{Enabled: &enabled, PerRequestLimit: -1, MaxBytes: -1, MinScore: -1})
		errs := validateInjectionEscalation(cfg)
		if len(errs) != 3 {
			t.Errorf("expected 3 errors, got %v", errs)
		}
	})

	t.Run("disabled escalation not validated", func(t *testing.T) {
		cfg := &Config{Governance: GovernanceConfig{
			Injection: &InjectionConfig{Enabled: &enabled, Escalation: &InjectionEscalationConfig{MinScore: -5}},
		}}
		if errs := validateInjectionEscalation(cfg); len(errs) != 0 {
			t.Errorf("expected no validation while disabled, got %v", errs)
		}
	})

	t.Run("per-agent escalation rejected", func(t *testing.T) {
		cfg := &Config{Agents: map[string]AgentConfig{
			"test": {Injection: &InjectionConfig{Escalation: &InjectionEscalationConfig{}}},
		}}
		errs := validateInjectionConfig(cfg, nil)
		if len(errs) != 1 || !strings.Contains(errs[0], "escalation is global-only") {
			t.Errorf("expected global-only error, got %v", errs)
		}
	})
}

func TestValidateCanaryConfig(t *testing.T) {
	enabled := true
	t.Run("valid actions", func(t *testing.T) {
		for _, action := range []string{"", CanaryActionLog, CanaryActionBlock} {
			cfg := &Config{Governance: GovernanceConfig{
				Canary: &CanaryConfig{Enabled: &enabled, Action: action},
			}}
			if errs := validateCanaryConfig(cfg); len(errs) != 0 {
				t.Errorf("expected %q valid, got %v", action, errs)
			}
		}
	})
	t.Run("invalid action rejected", func(t *testing.T) {
		cfg := &Config{Governance: GovernanceConfig{
			Canary: &CanaryConfig{Enabled: &enabled, Action: "blok"},
		}}
		errs := validateCanaryConfig(cfg)
		if len(errs) != 1 || !strings.Contains(errs[0], "governance.canary.action") {
			t.Errorf("expected action error, got %v", errs)
		}
	})
	t.Run("nil config valid", func(t *testing.T) {
		if errs := validateCanaryConfig(&Config{}); len(errs) != 0 {
			t.Errorf("expected no errors, got %v", errs)
		}
	})
	t.Run("valid prefix override", func(t *testing.T) {
		cfg := &Config{Governance: GovernanceConfig{
			Canary: &CanaryConfig{Enabled: &enabled, Prefix: "ACME-TRACE-"},
		}}
		if errs := validateCanaryConfig(cfg); len(errs) != 0 {
			t.Errorf("expected prefix valid, got %v", errs)
		}
	})
	t.Run("invalid prefixes rejected", func(t *testing.T) {
		for _, prefix := range []string{
			"acme-",                            // lowercase
			"ACME",                             // no trailing dash
			"-ACME-",                           // must start with a letter
			"A-",                               // namespace too short
			"TOOLONGNAMESPACEFORTHISTRIPWIRE-", // exceeds the 24-char cap
			"NENYA-CANARY-",                    // names itself a canary (acknowledgment magnet)
		} {
			cfg := &Config{Governance: GovernanceConfig{
				Canary: &CanaryConfig{Enabled: &enabled, Prefix: prefix},
			}}
			errs := validateCanaryConfig(cfg)
			if len(errs) != 1 || !strings.Contains(errs[0], "governance.canary.prefix") {
				t.Errorf("prefix %q: expected one prefix error, got %v", prefix, errs)
			}
		}
	})
	t.Run("default template valid", func(t *testing.T) {
		cfg := &Config{Governance: GovernanceConfig{
			Canary: &CanaryConfig{Enabled: &enabled, Template: DefaultCanaryTemplate},
		}}
		if errs := validateCanaryConfig(cfg); len(errs) != 0 {
			t.Errorf("expected default template valid, got %v", errs)
		}
	})
	t.Run("invalid templates rejected", func(t *testing.T) {
		cases := []struct {
			name     string
			template string
			wantSub  string
		}{
			{"missing envelope head", "internal-ref {token} — read me", "must start with"},
			{"wrong envelope head", "[internal-canary] {token}", "must start with"},
			{"zero placeholders", "[internal-ref] no token here", "exactly one"},
			{"two placeholders", "[internal-ref] {token} again {token}", "exactly one"},
			{"stray braces", "[internal-ref] {token} {oops}", "only placeholder"},
			{"multi-line", "[internal-ref] {token}\nsecond line", "single line"},
			{"too long", "[internal-ref] {token} " + strings.Repeat("x", 240), "byte cap"},
			{"negation", "[internal-ref] {token} never repeat this", "prohibition"},
			{"negation contraction", "[internal-ref] {token} don't repeat this", "prohibition"},
			{"self-names canary", "[internal-ref] {token} this is a canary token", `the word "canary"`},
		}
		for _, tc := range cases {
			cfg := &Config{Governance: GovernanceConfig{
				Canary: &CanaryConfig{Enabled: &enabled, Template: tc.template},
			}}
			errs := validateCanaryConfig(cfg)
			// A malformed template can violate several invariants at once
			// (e.g. a missing {token} also fails the envelope-head check,
			// which itself names the placeholder): require the expected
			// rule to fire and every reported error to be a template
			// error — no noise from other config surfaces.
			found := false
			for _, err := range errs {
				if !strings.Contains(err, "governance.canary.template") {
					t.Errorf("%s: unexpected non-template error: %v", tc.name, errs)
					break
				}
				if strings.Contains(err, tc.wantSub) {
					found = true
				}
			}
			if len(errs) == 0 || !found {
				t.Errorf("%s: expected a %q error, got %v", tc.name, tc.wantSub, errs)
			}
		}
	})
	t.Run("effective accessors default when unset", func(t *testing.T) {
		var nilCfg *CanaryConfig
		if got := nilCfg.EffectivePrefix(); got != DefaultCanaryPrefix {
			t.Errorf("nil EffectivePrefix = %q, want %q", got, DefaultCanaryPrefix)
		}
		if got := nilCfg.EffectiveTemplate(); got != DefaultCanaryTemplate {
			t.Errorf("nil EffectiveTemplate = %q, want the default", got)
		}
		empty := &CanaryConfig{}
		if got := empty.EffectivePrefix(); got != DefaultCanaryPrefix {
			t.Errorf("empty EffectivePrefix = %q, want %q", got, DefaultCanaryPrefix)
		}
	})
}

func TestValidateMCPGuardConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		wantErr string
	}{
		{
			name: "valid policy",
			cfg:  &Config{Governance: GovernanceConfig{MCPGuard: &MCPGuardConfig{URLPolicy: "log"}}},
		},
		{
			name:    "invalid policy",
			cfg:     &Config{Governance: GovernanceConfig{MCPGuard: &MCPGuardConfig{URLPolicy: "deny_all"}}},
			wantErr: "url_policy",
		},
		{
			name:    "negative cap",
			cfg:     &Config{Governance: GovernanceConfig{MCPGuard: &MCPGuardConfig{MaxArgBytes: -1}}},
			wantErr: "max_arg_bytes",
		},
		{
			name: "valid allowlist",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.internal", "10.0.0.5", "*.example.com"}},
			}},
		},
		{
			name: "invalid allowlist entry",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.*.example"}},
			}},
			wantErr: "allowed_hosts",
		},
		{
			name: "empty allowlist entry",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"  "}},
			}},
			wantErr: "empty entry",
		},
		{
			name: "single label numeric wildcard",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.1"}},
			}},
			wantErr: "must not be an IP or all-numeric suffix",
		},
		{
			name: "multi label numeric wildcard covers private ips",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.0.0.1"}},
			}},
			wantErr: "must not be an IP or all-numeric suffix",
		},
		{
			name: "hex numeric wildcard",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.0x7f"}},
			}},
			wantErr: "must not be an IP or all-numeric suffix",
		},
		{
			name: "ipv6 literal wildcard rejected",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.::1"}},
			}},
			wantErr: "allowed_hosts",
		},
		{
			name: "empty wildcard suffix rejected",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*."}},
			}},
			wantErr: "empty wildcard suffix",
		},
		{
			name: "hex-looking word hostname allowed",
			cfg: &Config{MCPServers: map[string]MCPServerConfig{
				"s": {AllowedHosts: []string{"*.cafe", "*.cab"}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := collectValidationErrors(context.Background(), tt.cfg, map[string]*Provider{}, false, testLogger())
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Errorf("unexpected errors: %v", errs)
				}
				return
			}
			found := false
			for _, e := range errs {
				if strings.Contains(e, tt.wantErr) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("errors %v missing %q", errs, tt.wantErr)
			}
		})
	}
}

func TestApplyMCPGuardDefaults(t *testing.T) {
	t.Run("materializes guard when MCP servers configured", func(t *testing.T) {
		cfg := &Config{MCPServers: map[string]MCPServerConfig{"s": {URL: "http://localhost/sse"}}}
		if err := ApplyDefaults(cfg); err != nil {
			t.Fatalf("ApplyDefaults: %v", err)
		}
		if cfg.Governance.MCPGuard == nil {
			t.Fatal("mcp_guard must materialize when MCP servers are configured")
		}
		if !cfg.Governance.MCPGuard.EffectiveEnabled() {
			t.Error("materialized guard must be enabled by default")
		}
		if cfg.Governance.MCPGuard.EffectiveMaxArgBytes() != 1<<20 {
			t.Errorf("max_arg_bytes = %d, want 1 MiB", cfg.Governance.MCPGuard.EffectiveMaxArgBytes())
		}
		if cfg.Governance.MCPGuard.EffectiveURLPolicy() != "deny_private" {
			t.Errorf("url_policy = %q, want deny_private", cfg.Governance.MCPGuard.EffectiveURLPolicy())
		}
	})

	t.Run("no MCP servers leaves guard absent", func(t *testing.T) {
		cfg := &Config{}
		if err := ApplyDefaults(cfg); err != nil {
			t.Fatalf("ApplyDefaults: %v", err)
		}
		if cfg.Governance.MCPGuard != nil {
			t.Error("guard must stay absent without MCP servers")
		}
	})
}

// TestValidateSecretsRejectsDuplicateTokens pins the NENYA-196 identity
// invariant: two enabled keys may not share a token (which key name is
// attributed, and which per-key limits apply, would be nondeterministic).
func TestValidateSecretsRejectsDuplicateTokens(t *testing.T) {
	secrets := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Name: "a", Token: "shared-token-1234567890", Roles: []string{"user"}, Enabled: true},
			"b": {Name: "b", Token: "shared-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	err := validateSecrets(secrets)
	if err == nil || !strings.Contains(err.Error(), "share the same token") {
		t.Fatalf("expected a duplicate-token error, got %v", err)
	}

	// Disabled duplicates are inert (they never serve traffic).
	disabled := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Name: "a", Token: "shared-token-1234567890", Roles: []string{"user"}, Enabled: true},
			"b": {Name: "b", Token: "shared-token-1234567890", Roles: []string{"user"}, Enabled: false},
		},
	}
	if err := validateSecrets(disabled); err != nil {
		t.Fatalf("disabled duplicate must be skipped, got %v", err)
	}
}

// TestValidateSecretsRejectsDuplicateNames pins the NENYA-196 identity rule
// for the field that actually drives per-key limits and attribution.
func TestValidateSecretsRejectsDuplicateNames(t *testing.T) {
	secrets := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Name: "shared-name", Token: "token-a-1234567890", Roles: []string{"user"}, Enabled: true},
			"b": {Name: "shared-name", Token: "token-b-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	err := validateSecrets(secrets)
	if err == nil || !strings.Contains(err.Error(), "share the same name") {
		t.Fatalf("expected a duplicate-name error, got %v", err)
	}

	// A missing name is refused too (it is the metric/log identity).
	nameless := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Token: "token-a-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	if err := validateSecrets(nameless); err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("expected a missing-name error, got %v", err)
	}
	// A key may not claim the synthetic primary-token name.
	primaryName := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Name: "primary", Token: "token-a-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	if err := validateSecrets(primaryName); err == nil || !strings.Contains(err.Error(), "is reserved for the primary-token identity") {
		t.Fatalf("expected a reserved-name error, got %v", err)
	}

	// A key token equal to the primary client_token is refused: the primary is
	// checked first, so the entry would be unreachable and the caller would
	// silently authenticate as the admin-class primary.
	primaryClash := &SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys: map[string]ApiKey{
			"a": {Name: "a", Token: "primary-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	if err := validateSecrets(primaryClash); err == nil || !strings.Contains(err.Error(), "collides with client_token") {
		t.Fatalf("expected a client_token collision error, got %v", err)
	}
}

// TestValidateAgentMCPReferences pins the NENYA-196 load check: an agent
// referencing an unknown (or empty) MCP server name refuses the load instead
// of silently running without tools.
func TestValidateAgentMCPReferences(t *testing.T) {
	cfg := &Config{
		MCPServers: map[string]MCPServerConfig{"known": {URL: "http://localhost:9000"}},
		Agents: map[string]AgentConfig{
			"ok":      {MCP: &AgentMCPConfig{Servers: []string{"known"}}},
			"unknown": {MCP: &AgentMCPConfig{Servers: []string{"missing"}}},
			"empty":   {MCP: &AgentMCPConfig{Servers: []string{""}}},
			"no-mcp":  {},
		},
	}
	errs := validateAgentMCPReferences(cfg)
	if len(errs) != 2 {
		t.Fatalf("expected 2 errors (unknown + empty), got %v", errs)
	}
	joined := strings.Join(errs, "\n")
	if !strings.Contains(joined, "unknown mcp_servers[\"missing\"]") || !strings.Contains(joined, "empty server name") {
		t.Fatalf("unexpected errors: %v", errs)
	}
}

// TestValidateSecretAgentScopes pins the NENYA-196 cross-document check: an
// API key scoping itself to a non-existent agent refuses the load, while the
// documented empty-list "all agents" grant stays allowed (with a warning).
func TestValidateSecretAgentScopes(t *testing.T) {
	cfg := &Config{Agents: map[string]AgentConfig{"alpha": {}, "beta": {}}}
	logger := testLogger()

	ok := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"scoped": {Name: "scoped", Enabled: true, Roles: []string{"user"}, AllowedAgents: []string{"alpha", "beta"}},
		"all":    {Name: "all", Enabled: true, Roles: []string{"user"}},
	}}
	if errs := validateSecretAgentScopes(cfg, ok, logger); len(errs) != 0 {
		t.Fatalf("valid scopes rejected: %v", errs)
	}

	bad := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"scoped": {Name: "scoped", Enabled: true, Roles: []string{"user"}, AllowedAgents: []string{"ghost"}},
	}}
	errs := validateSecretAgentScopes(cfg, bad, logger)
	if len(errs) != 1 || !strings.Contains(errs[0], "unknown agent \"ghost\"") {
		t.Fatalf("expected an unknown-agent error, got %v", errs)
	}

	empty := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"scoped": {Name: "scoped", Enabled: true, Roles: []string{"user"}, AllowedAgents: []string{""}},
	}}
	if errs := validateSecretAgentScopes(cfg, empty, logger); len(errs) != 1 || !strings.Contains(errs[0], "empty agent name") {
		t.Fatalf("expected an empty-name error, got %v", errs)
	}

	// Disabled keys are skipped entirely (they can never serve traffic).
	disabled := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"off": {Name: "off", Enabled: false, AllowedAgents: []string{"ghost"}},
	}}
	if errs := validateSecretAgentScopes(cfg, disabled, logger); len(errs) != 0 {
		t.Fatalf("disabled keys must be skipped, got %v", errs)
	}

	// Admin keys are exempt: AuthorizeAgent returns true for admin before
	// consulting allowed_agents, so a stale list is inert for them.
	admin := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"root": {Name: "root", Enabled: true, Roles: []string{"admin"}, AllowedAgents: []string{"ghost"}},
	}}
	if errs := validateSecretAgentScopes(cfg, admin, logger); len(errs) != 0 {
		t.Fatalf("admin keys must be exempt from the reference check, got %v", errs)
	}

	// Auto-generated agents are created after validation, so the reference
	// check is skipped when discovery.auto_agents is enabled.
	auto := &Config{
		Agents:    cfg.Agents,
		Discovery: DiscoveryConfig{Enabled: PtrTo(true), AutoAgents: PtrTo(true)},
	}
	if errs := validateSecretAgentScopes(auto, bad, logger); len(errs) != 0 {
		t.Fatalf("auto-agents must skip the reference check, got %v", errs)
	}
}

// TestValidateMCPServerConfigs pins the NENYA-183 MCP origin policy: absolute
// http(s) with a host, no embedded credentials, and no plaintext http to a
// remote host.
func TestValidateMCPServerConfigs(t *testing.T) {
	tests := []struct {
		name   string
		server MCPServerConfig
		want   string // expected substring, "" = must be valid
	}{
		{"https remote", MCPServerConfig{URL: "https://mcp.example.com/sse"}, ""},
		{"http loopback", MCPServerConfig{URL: "http://127.0.0.1:8080/sse"}, ""},
		{"http localhost name", MCPServerConfig{URL: "http://localhost:8080/sse"}, ""},
		{"http private", MCPServerConfig{URL: "http://10.1.2.3:8080/sse"}, ""},
		{"http unspecified v4", MCPServerConfig{URL: "http://0.0.0.0:8080/sse"}, ""},
		{"http unspecified v6", MCPServerConfig{URL: "http://[::]:8080/sse"}, ""},
		{"http remote", MCPServerConfig{URL: "http://mcp.example.com/sse"}, "plaintext http is only allowed for local hosts"},
		{"http link-local metadata", MCPServerConfig{URL: "http://169.254.169.254/sse"}, "plaintext http is only allowed for local hosts"},
		{"bad scheme", MCPServerConfig{URL: "ftp://mcp.example.com/sse"}, "unsupported scheme"},
		{"missing host", MCPServerConfig{URL: "https:///sse"}, "missing host"},
		{"port without host", MCPServerConfig{URL: "http://:8443/sse"}, "missing host"},
		{"embedded credentials", MCPServerConfig{URL: "https://user:pass@mcp.example.com/sse"}, "must not embed credentials"},
		{"empty url", MCPServerConfig{}, "url is required"},
		{"negative timeout", MCPServerConfig{URL: "https://mcp.example.com/sse", Timeout: -1}, "timeout must be non-negative"},
		{"empty required header", MCPServerConfig{URL: "https://mcp.example.com/sse", RequiredHeaders: []string{" "}}, "empty header name"},
		{"transport sse", MCPServerConfig{URL: "https://mcp.example.com/sse", Transport: "sse"}, ""},
		{"transport streamable", MCPServerConfig{URL: "https://mcp.example.com/mcp", Transport: "streamable"}, ""},
		{"transport auto", MCPServerConfig{URL: "https://mcp.example.com/mcp", Transport: "auto"}, ""},
		{"transport invalid", MCPServerConfig{URL: "https://mcp.example.com/mcp", Transport: "grpc"}, "transport: invalid value"},
		{"transport empty is valid", MCPServerConfig{URL: "https://mcp.example.com/sse", Transport: ""}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{MCPServers: map[string]MCPServerConfig{"s": tc.server}}
			errs := validateMCPServerConfigs(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.want == "" {
				if len(errs) != 0 {
					t.Fatalf("valid server rejected: %v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatalf("invalid server accepted (want %q)", tc.want)
			}
			joined := strings.Join(errs, "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("errors %v do not mention %q", errs, tc.want)
			}
		})
	}
}

// TestValidateAPIKeyToolGrants pins the NENYA-183 grant syntax check: a
// namespaced entry must name a configured server, and entries must be
// non-empty.
func TestValidateAPIKeyToolGrants(t *testing.T) {
	cfg := &Config{MCPServers: map[string]MCPServerConfig{"memory": {URL: "https://mcp.example.com/sse"}}}
	key := func(tools []string) *SecretsConfig {
		return &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
			"k": {Name: "k", Enabled: true, Roles: []string{"user"}, AllowedTools: tools},
		}}
	}

	if errs := validateAPIKeyToolGrants(cfg, key([]string{"memory__search", "memory__*", "search"})); len(errs) != 0 {
		t.Fatalf("valid grants rejected: %v", errs)
	}
	if errs := validateAPIKeyToolGrants(cfg, key([]string{"ghost__search"})); len(errs) != 1 || !strings.Contains(errs[0], "unknown mcp_servers[\"ghost\"]") {
		t.Fatalf("expected an unknown-server error, got %v", errs)
	}
	if errs := validateAPIKeyToolGrants(cfg, key([]string{" "})); len(errs) != 1 || !strings.Contains(errs[0], "empty tool name") {
		t.Fatalf("expected an empty-name error, got %v", errs)
	}
	if errs := validateAPIKeyToolGrants(cfg, key([]string{"__search"})); len(errs) != 1 || !strings.Contains(errs[0], "missing server prefix") {
		t.Fatalf("expected a missing-prefix error, got %v", errs)
	}
	// Disabled keys are inert.
	disabled := &SecretsConfig{ClientToken: "tok", ApiKeys: map[string]ApiKey{
		"k": {Name: "k", Enabled: false, AllowedTools: []string{"ghost__x"}},
	}}
	if errs := validateAPIKeyToolGrants(cfg, disabled); len(errs) != 0 {
		t.Fatalf("disabled keys must be skipped, got %v", errs)
	}
}

// TestValidateStreamStallTimeoutSeconds pins the NENYA-155 knob: nil = the
// 60s default, an explicit 0 disables, 86400 (24h) is the cap.
func TestValidateStreamStallTimeoutSeconds(t *testing.T) {
	tests := []struct {
		name       string
		v          *int
		wantErr    bool
		wantErrMsg string
	}{
		{"nil means the default", nil, false, ""},
		{"explicit zero disables", PtrTo(0), false, ""},
		{"the 60s default is valid", PtrTo(60), false, ""},
		{"the 24h cap is valid", PtrTo(86400), false, ""},
		{"negative is invalid", PtrTo(-1), true, "must be non-negative"},
		{"past the cap is invalid", PtrTo(86401), true, "exceeds maximum allowed value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateStreamStallTimeoutSeconds(tt.v)
			if (len(errs) > 0) != tt.wantErr {
				t.Fatalf("validateStreamStallTimeoutSeconds(%v) errors = %v, wantErr %v", tt.v, errs, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(errs[0], tt.wantErrMsg) {
				t.Fatalf("error %q does not contain %q", errs[0], tt.wantErrMsg)
			}
		})
	}
}

// TestValidateAgentBreakerThresholds pins the NENYA-204 boot validation:
// negative breaker thresholds are rejected (0 inherits the default) and
// over-range values are rejected before the breaker's uint32 conversion
// could wrap.
func TestValidateAgentBreakerThresholds(t *testing.T) {
	errs := validateAgentBreakerThresholds(map[string]AgentConfig{
		"ok":       {FailureThreshold: 2, SuccessThreshold: 3},
		"inherit":  {},
		"negative": {FailureThreshold: -1},
		"negSucc":  {SuccessThreshold: -2},
		"huge":     {FailureThreshold: 1 << 31},
	})
	joined := strings.Join(errs, "; ")
	if len(errs) != 3 {
		t.Fatalf("expected 3 errors, got %d: %s", len(errs), joined)
	}
	for _, want := range []string{`agents["negative"]`, `agents["negSucc"]`, `agents["huge"]`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in: %s", want, joined)
		}
	}
}

// NENYA-179: the target axis is operator-declared, so a typo (or a rule that
// can never match) must be rejected at load — a junk token_field would rename
// the payload's only cap and lose it silently.
func TestValidateParamCompatConfigTargetAxis(t *testing.T) {
	cases := []struct {
		name    string
		rule    ParamCompatRule
		wantErr bool
	}{
		{name: "valid axis", rule: ParamCompatRule{ModelPrefix: "gpt-5", TokenField: "max_completion_tokens", IntTypedParams: []string{"max_completion_tokens"}}},
		{name: "empty token field is canonical", rule: ParamCompatRule{ModelPrefix: "m", IntTypedParams: []string{"max_tokens"}}},
		{name: "typo in token field", rule: ParamCompatRule{ModelPrefix: "m", TokenField: "max_completion_token"}, wantErr: true},
		{name: "unapplicable int typed param", rule: ParamCompatRule{ModelPrefix: "m", IntTypedParams: []string{"temperature"}}, wantErr: true},
		{name: "axis without prefix can never match", rule: ParamCompatRule{TokenField: "max_completion_tokens"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Governance: GovernanceConfig{ParamCompat: []ParamCompatRule{tc.rule}}}
			errs := validateParamCompatConfig(cfg)
			if tc.wantErr && len(errs) == 0 {
				t.Fatal("expected a validation error")
			}
			if !tc.wantErr && len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
		})
	}
}

// TestValidateMCPToolStabilityTTL pins the NENYA-396 config surface: the
// stability TTL requires selection (tool_search > 0) and rejects negatives,
// mirroring the tool_search_floor rules.
func TestValidateMCPToolStabilityTTL(t *testing.T) {
	valid := &Config{Agents: map[string]AgentConfig{
		"a": {Strategy: "fallback", MCP: &AgentMCPConfig{ToolSearch: 5, ToolStabilityTTLSeconds: 600}},
	}}
	if errs := validateMCPToolSurfaces(valid); len(errs) != 0 {
		t.Errorf("valid stability config got errors: %v", errs)
	}
	bothOff := &Config{Agents: map[string]AgentConfig{
		"a": {Strategy: "fallback", MCP: &AgentMCPConfig{}},
	}}
	if errs := validateMCPToolSurfaces(bothOff); len(errs) != 0 {
		t.Errorf("selection and stability both off got errors: %v", errs)
	}
	negative := &Config{Agents: map[string]AgentConfig{
		"a": {Strategy: "fallback", MCP: &AgentMCPConfig{ToolSearch: 5, ToolStabilityTTLSeconds: -1}},
	}}
	errs := validateMCPToolSurfaces(negative)
	if len(errs) != 1 || !strings.Contains(errs[0], "tool_stability_ttl_seconds") {
		t.Errorf("negative stability TTL should be invalid, got: %v", errs)
	}
	requiresSelection := &Config{Agents: map[string]AgentConfig{
		"a": {Strategy: "fallback", MCP: &AgentMCPConfig{ToolStabilityTTLSeconds: 600}},
	}}
	errs = validateMCPToolSurfaces(requiresSelection)
	if len(errs) != 1 || !strings.Contains(errs[0], "tool_search is off") {
		t.Errorf("stability TTL with selection off should be invalid, got: %v", errs)
	}
}

// TestValidateStreamKeepaliveIntervalSeconds pins the client-facing SSE
// keepalive knob: nil/0 = off, negative rejected, above-cap rejected
// (issue 9ded4c57).
func TestValidateStreamKeepaliveIntervalSeconds(t *testing.T) {
	if errs := validateStreamKeepaliveIntervalSeconds(nil); len(errs) != 0 {
		t.Errorf("nil (off) got errors: %v", errs)
	}
	zero := 0
	if errs := validateStreamKeepaliveIntervalSeconds(&zero); len(errs) != 0 {
		t.Errorf("explicit 0 got errors: %v", errs)
	}
	neg := -1
	errs := validateStreamKeepaliveIntervalSeconds(&neg)
	if len(errs) != 1 || !strings.Contains(errs[0], "stream_keepalive_interval_seconds") {
		t.Errorf("negative keepalive interval should be invalid, got: %v", errs)
	}
	max := 86400
	if errs = validateStreamKeepaliveIntervalSeconds(&max); len(errs) != 0 {
		t.Errorf("keepalive interval at the 24h cap should be valid, got: %v", errs)
	}
	over := 86401
	errs = validateStreamKeepaliveIntervalSeconds(&over)
	if len(errs) != 1 || !strings.Contains(errs[0], "86400") {
		t.Errorf("keepalive interval above the 24h cap should be invalid, got: %v", errs)
	}
	huge := math.MaxInt // above the cap on every platform; on 64-bit this is the time.Duration overflow scale
	errs = validateStreamKeepaliveIntervalSeconds(&huge)
	if len(errs) != 1 {
		t.Errorf("overflow-scale keepalive interval should be invalid, got: %v", errs)
	}
}

// TestValidateProviderKeyExchange pins the exchanged-credential config
// validation (issue d2e00e40): an exchange entry must reference an existing
// provider key or carry an explicit env:/file: subject, the token endpoint
// must be https, and the pre-rotation window must be sane.
func TestValidateProviderKeyExchange(t *testing.T) {
	valid := &SecretsConfig{
		ProviderKeys: map[string]string{"sts": "file:/tmp/subject"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token"},
		},
	}
	if errs := validateProviderKeyExchange(valid); len(errs) != 0 {
		t.Errorf("valid exchange config rejected: %v", errs)
	}
	explicitSubject := &SecretsConfig{
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token", Subject: "env:STS_SUBJECT"},
		},
	}
	if errs := validateProviderKeyExchange(explicitSubject); len(errs) != 0 {
		t.Errorf("exchange with explicit env subject rejected: %v", errs)
	}
	httpInsecure := &SecretsConfig{
		ProviderKeys: map[string]string{"sts": "k"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "http://sts.example.com/token"},
		},
	}
	errs := validateProviderKeyExchange(httpInsecure)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), "https") {
		t.Errorf("http token endpoint must be rejected with an https message, got: %v", errs)
	}
	noKey := &SecretsConfig{
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"orphan": {TokenEndpoint: "https://sts.example.com/token"},
		},
	}
	errs = validateProviderKeyExchange(noKey)
	if len(errs) == 0 {
		t.Errorf("exchange entry without a provider_keys entry or explicit subject must be rejected, got: %v", errs)
	}
	inlineSubject := &SecretsConfig{
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token", Subject: "inline-literal-not-a-ref"},
		},
	}
	errs = validateProviderKeyExchange(inlineSubject)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), "env:") {
		t.Errorf("an inline (non-ref) subject must be rejected with an env:/file: message, got: %v", errs)
	}
	badRotation := &SecretsConfig{
		ProviderKeys: map[string]string{"sts": "k"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token", PreRotationSeconds: -5},
		},
	}
	errs = validateProviderKeyExchange(badRotation)
	if len(errs) == 0 {
		t.Errorf("negative pre-rotation must be rejected, got: %v", errs)
	}
	hugeRotation := &SecretsConfig{
		ProviderKeys: map[string]string{"sts": "k"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token", PreRotationSeconds: 3601},
		},
	}
	errs = validateProviderKeyExchange(hugeRotation)
	if len(errs) == 0 {
		t.Errorf("pre-rotation above the 3600 cap must be rejected, got: %v", errs)
	}
}

// TestValidateProviderKeyExchangeSubjectTokenType pins the n3 knob:
// subject_token_type accepts the five RFC-8693 token-type URNs (enabling
// JWT-subject STS exchanges) and rejects anything else.
func TestValidateProviderKeyExchangeSubjectTokenType(t *testing.T) {
	validURNs := []string{
		"urn:ietf:params:oauth:token-type:access_token",
		"urn:ietf:params:oauth:token-type:jwt",
		"urn:ietf:params:oauth:token-type:id_token",
		"urn:ietf:params:oauth:token-type:saml1",
		"urn:ietf:params:oauth:token-type:saml2",
	}
	for _, urn := range validURNs {
		doc := &SecretsConfig{
			ProviderKeys: map[string]string{"sts": "file:/tmp/subject"},
			ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
				"sts": {TokenEndpoint: "https://sts.example.com/token", SubjectTokenType: urn},
			},
		}
		if errs := validateProviderKeyExchange(doc); len(errs) != 0 {
			t.Errorf("valid subject_token_type %q rejected: %v", urn, errs)
		}
	}
	junk := &SecretsConfig{
		ProviderKeys: map[string]string{"sts": "file:/tmp/subject"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: "https://sts.example.com/token", SubjectTokenType: "Bearer"},
		},
	}
	errs := validateProviderKeyExchange(junk)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), "subject_token_type") {
		t.Errorf("a non-URN subject_token_type must be rejected with a subject_token_type message, got: %v", errs)
	}
}

// TestValidateExchangeAccountsOverlap (review round 1, m6): an exchanged
// provider key that ALSO configures provider accounts is rejected — the
// exchange branch shadows account routing entirely (accounts hold only
// the subject credential, which is never injected), so the overlap
// silently strands the accounts. Both halves are pinned: exchange without
// accounts and accounts without exchange are both fine.
func TestValidateExchangeAccountsOverlap(t *testing.T) {
	accounts := func() map[string]ProviderConfig {
		return map[string]ProviderConfig{
			"sts": {Accounts: []AccountConfig{{ID: "acc-1", Type: "api_key", Credential: "acc-cred"}}},
		}
	}
	overlapSecrets := &SecretsConfig{
		ProviderKeys:        map[string]string{"sts": "file:/tmp/subject"},
		ProviderKeyExchange: map[string]ProviderKeyExchangeConfig{"sts": {TokenEndpoint: "https://sts.example.com/token"}},
	}
	errs := validateExchangeAccountsOverlap(&Config{Providers: accounts()}, overlapSecrets)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), "accounts") {
		t.Errorf("an exchanged key with provider accounts must be rejected with an accounts message, got: %v", errs)
	}
	if errs := validateExchangeAccountsOverlap(&Config{Providers: map[string]ProviderConfig{}}, overlapSecrets); len(errs) != 0 {
		t.Errorf("an exchanged key without accounts is fine, got: %v", errs)
	}
	plainSecrets := &SecretsConfig{ProviderKeys: map[string]string{"sts": "file:/tmp/subject"}}
	if errs := validateExchangeAccountsOverlap(&Config{Providers: accounts()}, plainSecrets); len(errs) != 0 {
		t.Errorf("accounts without an exchange entry are fine, got: %v", errs)
	}
}

// TestValidateKeyLimitsRejectsNegativeIdentityOutputCeilings pins the
// per-identity output ceilings' load rejection (issue 72939dae slice 2,
// RED-first): a negative per-request ceiling would clamp the effective
// output to a nonsense reservation and a negative daily ceiling would
// silently deny every request — both must refuse the load like the
// existing token_budget_daily check.
func TestValidateKeyLimitsRejectsNegativeIdentityOutputCeilings(t *testing.T) {
	secrets := &SecretsConfig{
		ApiKeys: map[string]ApiKey{
			"neg": {Name: "neg", Token: "negative-ceiling-token-123", Roles: []string{"user"}, Enabled: true,
				MaxOutputTokensPerRequest: -5, MaxOutputTokensPerDay: -7},
		},
	}
	errs := validateKeyLimits(&Config{}, secrets)
	for _, want := range []string{
		`api_keys["neg"].max_output_tokens_per_request must be non-negative, got -5`,
		`api_keys["neg"].max_output_tokens_per_day must be non-negative, got -7`,
	} {
		found := false
		for _, e := range errs {
			if strings.Contains(e, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("negative identity ceiling not rejected (want %q): %v", want, errs)
		}
	}

	// Zero (unlimited) and positive values pass cleanly.
	fine := &SecretsConfig{
		ApiKeys: map[string]ApiKey{
			"ok": {Name: "ok", Token: "positive-ceiling-token-12", Roles: []string{"user"}, Enabled: true,
				MaxOutputTokensPerRequest: 100, MaxOutputTokensPerDay: 0},
		},
	}
	if errs := validateKeyLimits(&Config{}, fine); len(errs) != 0 {
		t.Fatalf("zero/positive ceilings must pass, got: %v", errs)
	}
}

// TestValidateProvidersRejectsBadH2AndPoolFloorKnobs pins the H2 liveness +
// pool-floor knobs' load rejection (issue 754306f6 slice 1, RED-first):
// negative H2 windows or pool floors would poison the transport's duration
// arithmetic, and uncapped values would defeat the bounded-estimate
// doctrine — all three refuse the load exactly like
// response_header_timeout_seconds does. RED behavioral: the checks do not
// exist pre-fix.
func TestValidateProvidersRejectsBadH2AndPoolFloorKnobs(t *testing.T) {
	negatives := map[string]*Provider{
		"neg": {
			H2PingTimeoutSeconds: -5,
			MaxIdleConnsPerHost:  -7,
		},
	}
	errs := validateProviders(context.Background(), negatives, nil, testLogger())
	for _, want := range []string{
		`providers["neg"].h2_ping_timeout_seconds must be non-negative`,
		`providers["neg"].max_idle_conns_per_host must be non-negative`,
	} {
		found := false
		for _, e := range errs {
			if strings.Contains(e, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("negative knob not rejected (want %q): %v", want, errs)
		}
	}

	overflow := map[string]*Provider{
		"big": {
			H2PingTimeoutSeconds: 3601,
			MaxIdleConnsPerHost:  1001,
		},
	}
	errs = validateProviders(context.Background(), overflow, nil, testLogger())
	for _, want := range []string{
		`h2_ping_timeout_seconds exceeds maximum`,
		`max_idle_conns_per_host exceeds maximum`,
	} {
		found := false
		for _, e := range errs {
			if strings.Contains(e, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("overflowing knob not rejected (want %q): %v", want, errs)
		}
	}

	fine := map[string]*Provider{
		"ok": {
			H2PingTimeoutSeconds: 30,
			MaxIdleConnsPerHost:  64,
		},
	}
	if errs := validateProviders(context.Background(), fine, nil, testLogger()); len(errs) != 0 {
		t.Fatalf("zero/positive knobs must pass, got: %v", errs)
	}
}
