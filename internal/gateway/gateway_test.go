package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/local"
	"github.com/nenya/internal/security"
	"github.com/nenya/internal/util"
)

func testConfig() config.Config {
	return config.Config{
		Governance: config.GovernanceConfig{
			RatelimitMaxRPM: config.PtrTo(60),
			RatelimitMaxTPM: config.PtrTo(100000),
		},
		Bouncer: config.BouncerConfig{
			Enabled:        config.PtrTo(true),
			RedactPatterns: []string{`(?i)AKIA[0-9A-Z]{16}`, `sk-[a-zA-Z0-9]{48}`},
		},
	}
}

func testSecrets() *config.SecretsConfig {
	return &config.SecretsConfig{
		ClientToken:  "test",
		ProviderKeys: map[string]string{},
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&discardWriter{}, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

type discardWriter struct{}

func (d *discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestNew_BuiltInProvidersMerged(t *testing.T) {
	cfg := testConfig()
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	if len(gw.Providers) == 0 {
		t.Fatal("expected built-in providers to be merged")
	}
	if _, ok := gw.Providers["zai"]; !ok {
		t.Error("expected zai provider to be present")
	}
}

func TestNew_SecretPatternsCompiled(t *testing.T) {
	cfg := testConfig()
	cfg.Bouncer.Enabled = config.PtrTo(true)
	cfg.Bouncer.RedactPatterns = []string{`(?i)AKIA[0-9A-Z]{16}`, `sk-[a-zA-Z0-9]+`}
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	if len(gw.SecretPatterns) != 2 {
		t.Fatalf("expected 2 secret patterns, got %d", len(gw.SecretPatterns))
	}
	if !gw.SecretPatterns[0].MatchString("AKIAIOSFODNN7EXAMPLE") {
		t.Error("expected pattern to match AWS key")
	}
}

func TestNew_BlockedPatternsCompiled(t *testing.T) {
	cfg := testConfig()
	cfg.Governance.BlockedExecutionPatterns = []string{`(?i)\brm\s+-rf\b`, `(?i)\bshutdown\b`}
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	if len(gw.BlockedPatterns) != 2 {
		t.Fatalf("expected 2 blocked patterns, got %d", len(gw.BlockedPatterns))
	}
	if !gw.BlockedPatterns[0].MatchString("rm -rf /") {
		t.Error("expected pattern to match rm -rf")
	}
}

func TestNew_AgentStateInitialized(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	if gw.AgentState == nil {
		t.Fatal("expected AgentState to be initialized")
	}
}

func TestNew_ThoughtSigCacheInitialized(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	if gw.ThoughtSigCache == nil {
		t.Fatal("expected ThoughtSigCache to be initialized")
	}
}

func TestNew_RateLimiterInitialized(t *testing.T) {
	cfg := testConfig()
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(42)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(99999)
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	if gw.RateLimiter == nil {
		t.Fatal("expected RateLimiter to be initialized")
	}
}

func TestNew_StatsInitialized(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	if gw.Stats == nil {
		t.Fatal("expected Stats to be non-nil")
	}
}

func TestCountTokens_HelloWorld(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	tokens := gw.CountTokens("hello world")
	if tokens != 2 {
		t.Errorf("expected 2 tokens for 'hello world', got %d", tokens)
	}
}

func TestCountTokens_Contraction(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	tokens := gw.CountTokens("it's a test")
	if tokens != 4 {
		t.Errorf("expected 4 tokens for \"it's a test\", got %d", tokens)
	}
}

func TestCountTokens_EmptyString(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	tokens := gw.CountTokens("")
	if tokens != 0 {
		t.Errorf("expected 0 tokens for empty string, got %d", tokens)
	}
}

func TestCountTokens_Unicode(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	tokens := gw.CountTokens("こんにちは世界")
	if tokens != 4 {
		t.Errorf("expected 4 tokens for \"こんにちは世界\", got %d", tokens)
	}
}

func TestCountRequestTokens_NormalMessages(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	payload := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"content": "hello"},
			map[string]interface{}{"content": "world"},
		},
	}

	tokens := gw.CountRequestTokens(payload)
	// Two content tokens plus the per-message framing overhead (NENYA-157).
	if want := 2 + 2*perMessageOverheadTokens; tokens != want {
		t.Errorf("expected %d tokens (2 content + 2 messages of framing), got %d", want, tokens)
	}
}

func TestCountRequestTokens_EmptyPayload(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	tokens := gw.CountRequestTokens(map[string]interface{}{})
	if tokens != 0 {
		t.Errorf("expected 0 tokens for empty payload, got %d", tokens)
	}
}

func TestCountRequestTokens_MissingMessages(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	payload := map[string]interface{}{
		"model": "gpt-4",
	}

	tokens := gw.CountRequestTokens(payload)
	if tokens != 0 {
		t.Errorf("expected 0 tokens with missing messages field, got %d", tokens)
	}
}

func TestCountRequestTokens_ArrayContent(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	payload := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "hello"},
					map[string]interface{}{"type": "text", "text": " world"},
				},
			},
		},
	}

	tokens := gw.CountRequestTokens(payload)
	if want := 2 + perMessageOverheadTokens; tokens != want {
		t.Errorf("expected %d tokens (2 content + one message of framing), got %d", want, tokens)
	}
}

func TestCountRequestTokens_NonMapMessagesSkipped(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	payload := map[string]interface{}{
		"messages": []interface{}{
			"not a map",
			42,
			map[string]interface{}{"content": "hello"},
		},
	}

	tokens := gw.CountRequestTokens(payload)
	if want := 1 + perMessageOverheadTokens; tokens != want {
		t.Errorf("expected %d tokens (1 content + framing for the one readable message), got %d", want, tokens)
	}
}

func TestExtractContentText_StringContent(t *testing.T) {
	msg := map[string]interface{}{"content": "hello world"}
	text := ExtractContentText(msg)
	if text != "hello world" {
		t.Errorf("expected 'hello world', got %q", text)
	}
}

func TestExtractContentText_ArrayContent(t *testing.T) {
	msg := map[string]interface{}{
		"content": []interface{}{
			map[string]interface{}{"type": "text", "text": "hello"},
			map[string]interface{}{"type": "text", "text": " world"},
			map[string]interface{}{"type": "image", "url": "http://example.com/img.png"},
		},
	}
	text := ExtractContentText(msg)
	if text != "hello world" {
		t.Errorf("expected 'hello world', got %q", text)
	}
}

func TestExtractContentText_NilContent(t *testing.T) {
	msg := map[string]interface{}{"content": nil}
	text := ExtractContentText(msg)
	if text != "" {
		t.Errorf("expected empty string for nil content, got %q", text)
	}
}

func TestExtractContentText_MissingContent(t *testing.T) {
	msg := map[string]interface{}{"role": "user"}
	text := ExtractContentText(msg)
	if text != "" {
		t.Errorf("expected empty string for missing content, got %q", text)
	}
}

func TestExtractContentText_NonStringNonArrayContent(t *testing.T) {
	msg := map[string]interface{}{"content": 42}
	text := ExtractContentText(msg)
	if text != "" {
		t.Errorf("expected empty string for non-string non-array content, got %q", text)
	}
}

func TestReload_StatePreserved(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	stats := gw.Stats
	metrics := gw.Metrics
	sigCache := gw.ThoughtSigCache

	newCfg := testConfig()
	newCfg.Governance.RatelimitMaxRPM = config.PtrTo(99)
	newSecrets := testSecrets()
	newSecrets.ClientToken = "new-token"

	newGW := gw.Reload(context.Background(), newCfg, newSecrets)

	if newGW.Stats != stats {
		t.Fatal("expected Stats to be the same pointer")
	}
	if newGW.Metrics != metrics {
		t.Fatal("expected Metrics to be the same pointer")
	}
	if newGW.ThoughtSigCache != sigCache {
		t.Fatal("expected ThoughtSigCache to be the same pointer")
	}
}

func TestReload_ConfigUpdated(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	newCfg := testConfig()
	newCfg.Governance.RatelimitMaxRPM = config.PtrTo(42)
	newGW := gw.Reload(context.Background(), newCfg, testSecrets())

	if newGW.Config.Governance.RatelimitMaxRPM == nil || *newGW.Config.Governance.RatelimitMaxRPM != 42 {
		t.Fatalf("expected new RatelimitMaxRPM=42, got %v", newGW.Config.Governance.RatelimitMaxRPM)
	}
}

func TestReload_ProvidersRebuilt(t *testing.T) {
	cfg := testConfig()
	secrets := testSecrets()
	secrets.ProviderKeys["gemini"] = "old-key"
	gw := New(context.Background(), cfg, secrets, testLogger())

	newSecrets := testSecrets()
	newSecrets.ProviderKeys["gemini"] = "new-key"
	newGW := gw.Reload(context.Background(), cfg, newSecrets)

	if newGW == gw {
		t.Fatal("expected new gateway pointer")
	}
	if newGW.Secrets != newSecrets {
		t.Fatal("expected new secrets reference")
	}
}

func TestClose_ClearsSecureMem(t *testing.T) {
	cfg := testConfig()
	secrets := testSecrets()
	secrets.ClientToken = "test-client-token"
	secrets.ProviderKeys["test-provider"] = "test-provider-key"
	gw := New(context.Background(), cfg, secrets, testLogger())

	if gw.SecureMem == nil {
		t.Skip("secure memory not available, skipping")
	}

	if gw.ProviderKeyTokens == nil {
		t.Fatal("expected ProviderKeyTokens to be initialized")
	}
	if gw.ClientTokenRef == (security.SecureToken{}) {
		t.Fatal("expected ClientTokenRef to be initialized")
	}

	gw.Close()

	if gw.ProviderKeyTokens != nil {
		t.Error("expected ProviderKeyTokens to be cleared after Close")
	}
	if gw.ClientTokenRef != (security.SecureToken{}) {
		t.Error("expected ClientTokenRef to be cleared after Close")
	}
}

func TestMetrics_SecureMemFailures(t *testing.T) {
	cfg := testConfig()
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	if gw.Metrics == nil {
		t.Fatal("expected Metrics to be initialized")
	}
	gw.Metrics.RecordSecureMemInitFailure()
	gw.Metrics.RecordSecureMemSealFailure()
}

func TestProviderCanServe_WithAPIKey(t *testing.T) {
	provider := &config.Provider{APIKey: "test-key"}
	if !util.ProviderCanServe(provider) {
		t.Error("expected provider with API key to be servable")
	}
}

func TestProviderCanServe_WithAuthStyleNone(t *testing.T) {
	provider := &config.Provider{AuthStyle: "none"}
	if !util.ProviderCanServe(provider) {
		t.Error("expected provider with auth_style='none' to be servable")
	}
}

func TestProviderCanServe_WithoutAPIKeyOrNone(t *testing.T) {
	provider := &config.Provider{AuthStyle: "bearer"}
	if util.ProviderCanServe(provider) {
		t.Error("expected provider without API key and auth_style != 'none' to not be servable")
	}
}

func TestProviderCanServe_NilProvider(t *testing.T) {
	if util.ProviderCanServe(nil) {
		t.Error("expected nil provider to not be servable")
	}
}

func TestGetProvidersMap(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	providers := gw.GetProvidersMap()
	if providers == nil {
		t.Fatal("expected non-nil providers map")
	}
	if len(providers) == 0 {
		t.Error("expected providers map to be populated")
	}
}

func TestGetProviderAPIKey_FromSecureMem(t *testing.T) {
	cfg := testConfig()
	secrets := testSecrets()
	secrets.ProviderKeys["test-provider"] = "secure-key"
	gw := New(context.Background(), cfg, secrets, testLogger())

	if gw.SecureMem == nil {
		t.Skip("secure memory not available, skipping")
	}

	key, ok := gw.GetProviderAPIKey("test-provider")
	if !ok {
		t.Error("expected to find provider key")
	}
	if string(key) != "secure-key" {
		t.Errorf("expected 'secure-key', got %q", string(key))
	}
}

func TestGetProviderAPIKey_FromConfigFallback(t *testing.T) {
	cfg := testConfig()
	secrets := &config.SecretsConfig{
		ClientToken:  "test",
		ProviderKeys: map[string]string{"test-provider": "config-key"},
	}
	gw := New(context.Background(), cfg, secrets, testLogger())

	key, ok := gw.GetProviderAPIKey("test-provider")
	if !ok {
		t.Error("expected to find provider key from config")
	}
	if string(key) != "config-key" {
		t.Errorf("expected 'config-key', got %q", string(key))
	}
}

func TestGetProviderAPIKey_NotFound(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	_, ok := gw.GetProviderAPIKey("nonexistent-provider")
	if ok {
		t.Error("expected not to find nonexistent provider key")
	}
}

func TestProviderHasAPIKey_FromSecureMem(t *testing.T) {
	cfg := testConfig()
	secrets := testSecrets()
	secrets.ProviderKeys["test-provider"] = "secure-key"
	gw := New(context.Background(), cfg, secrets, testLogger())

	if gw.SecureMem == nil {
		t.Skip("secure memory not available, skipping")
	}

	if !gw.ProviderHasAPIKey("test-provider") {
		t.Error("expected provider to have API key in secure mem")
	}
}
func TestProviderHasAPIKey_FromConfig(t *testing.T) {
	cfg := testConfig()
	secrets := &config.SecretsConfig{
		ClientToken:  "test",
		ProviderKeys: map[string]string{"test-provider": "config-key"},
	}
	gw := New(context.Background(), cfg, secrets, testLogger())

	if !gw.ProviderHasAPIKey("test-provider") {
		t.Error("expected provider to have API key from config")
	}
}
func TestProviderHasAPIKey_AuthStyleNone(t *testing.T) {
	cfg := testConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider": {AuthStyle: "none"},
	}
	secrets := &config.SecretsConfig{ClientToken: "test"}
	gw := New(context.Background(), cfg, secrets, testLogger())

	if !gw.ProviderHasAPIKey("test-provider") {
		t.Error("expected provider with auth_style='none' to have API key")
	}
}
func TestProviderHasAPIKey_NotFound(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	if gw.ProviderHasAPIKey("nonexistent-provider") {
		t.Error("expected nonexistent provider to not have API key")
	}
}

func TestExtractInputJSONFromPart_ValidJSON(t *testing.T) {
	part := map[string]interface{}{
		"input_json": map[string]interface{}{
			"key1": "value1",
			"key2": 42,
		},
	}
	result := extractInputJSONFromPart(part)
	if result == "" {
		t.Error("expected non-empty result for valid input_json")
	}
}

func TestExtractInputJSONFromPart_NilInput(t *testing.T) {
	part := map[string]interface{}{
		"input_json": nil,
	}
	result := extractInputJSONFromPart(part)
	if result != "" {
		t.Errorf("expected empty string for nil input_json, got %q", result)
	}
}

func TestExtractInputJSONFromPart_MarshalFailure(t *testing.T) {
	part := map[string]interface{}{
		"input_json": make(chan int),
	}
	result := extractInputJSONFromPart(part)
	if result != "" {
		t.Errorf("expected empty string on marshal failure, got %q", result)
	}
}

func TestExtractInputJSONFromPart_MissingField(t *testing.T) {
	part := map[string]interface{}{
		"type": "other",
	}
	result := extractInputJSONFromPart(part)
	if result != "" {
		t.Errorf("expected empty string for missing input_json, got %q", result)
	}
}

func TestBuildMCPClients_EmptyConfig(t *testing.T) {
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{}
	clients, _ := buildMCPClients(cfg, testSecrets(), testLogger())

	if clients == nil {
		t.Fatal("expected non-nil clients map")
	}
	if len(clients) != 0 {
		t.Errorf("expected 0 clients, got %d", len(clients))
	}
}

func TestBuildMCPClients_SkipsEmptyURL(t *testing.T) {
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"empty-url": {URL: ""},
		"valid-url": {URL: "http://localhost:3000/sse"},
	}
	clients, _ := buildMCPClients(cfg, testSecrets(), testLogger())

	if len(clients) != 1 {
		t.Errorf("expected 1 client (empty URL skipped), got %d", len(clients))
	}
	if _, ok := clients["valid-url"]; !ok {
		t.Error("expected valid-url client to be present")
	}
	if _, ok := clients["empty-url"]; ok {
		t.Error("expected empty-url client to be skipped")
	}
}

func TestBuildMCPClients_MultipleServers(t *testing.T) {
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"server-a": {URL: "http://localhost:3000/sse"},
		"server-b": {URL: "http://localhost:3001/sse", Timeout: 30, KeepAliveInterval: 60},
	}
	clients, _ := buildMCPClients(cfg, testSecrets(), testLogger())

	if len(clients) != 2 {
		t.Errorf("expected 2 clients, got %d", len(clients))
	}
}

func TestNewResponseCache_Disabled(t *testing.T) {
	cfg := testConfig()
	cfg.ResponseCache.Enabled = config.PtrTo(false)
	cache := newResponseCache(cfg, testLogger(), &infra.Metrics{}, &http.Client{Timeout: 10 * time.Second})

	if cache != nil {
		t.Error("expected nil cache when disabled")
	}
}

func TestNewResponseCache_Enabled(t *testing.T) {
	cfg := testConfig()
	cfg.ResponseCache = config.ResponseCacheConfig{
		Enabled:           config.PtrTo(true),
		MaxEntries:        100,
		MaxEntryBytes:     1024,
		TTLSeconds:        300,
		EvictEverySeconds: 60,
	}
	cache := newResponseCache(cfg, testLogger(), &infra.Metrics{}, &http.Client{Timeout: 10 * time.Second})

	if cache == nil {
		t.Fatal("expected non-nil cache when enabled")
	}
}

func TestCreateEntropyFilter_Disabled(t *testing.T) {
	cfg := testConfig()
	cfg.Bouncer.EntropyEnabled = false
	filter := createEntropyFilter(cfg, testLogger())

	if filter != nil {
		t.Error("expected nil filter when disabled")
	}
}

func TestCreateEntropyFilter_Enabled(t *testing.T) {
	cfg := testConfig()
	cfg.Bouncer.EntropyEnabled = true
	cfg.Bouncer.EntropyThreshold = 3.5
	cfg.Bouncer.EntropyMinToken = 10
	filter := createEntropyFilter(cfg, testLogger())

	if filter == nil {
		t.Fatal("expected non-nil filter when enabled")
	}
}

func TestInitSecureMem_NoSecrets(t *testing.T) {
	sm, ref := initSecureMem(nil, testLogger(), config.PtrTo(false), nil)

	if sm != nil {
		t.Error("expected nil secure mem without secrets")
	}
	if ref != (security.SecureToken{}) {
		t.Error("expected empty token ref without secrets")
	}
}

func TestInitSecureMem_EmptyClientToken(t *testing.T) {
	secrets := testSecrets()
	secrets.ClientToken = ""
	sm, ref := initSecureMem(secrets, testLogger(), config.PtrTo(false), nil)

	if sm != nil {
		t.Error("expected nil secure mem with empty client token")
	}
	if ref != (security.SecureToken{}) {
		t.Error("expected empty token ref with empty client token")
	}
}

func TestInitSecureMem_NotRequiredFallsBack(t *testing.T) {
	secrets := testSecrets()
	secrets.ClientToken = "test-token"

	var metrics *infra.Metrics
	sm, ref := initSecureMem(secrets, testLogger(), config.PtrTo(false), metrics)

	if ref == (security.SecureToken{}) && sm == nil {
		t.Log("secure mem unavailable (expected on some platforms)")
	}
}

func TestInitProviderKeyTokens_NoSecureMem(t *testing.T) {
	tokens := initProviderKeyTokens(nil, nil, testLogger(), nil)

	if tokens != nil {
		t.Error("expected nil tokens without secure mem")
	}
}

func TestInitProviderKeyTokens_NoProviderKeys(t *testing.T) {
	// Create a fresh secure mem for this test
	sm, err := security.NewSecureMem(security.TokenSizeHint(1, 0))
	if err != nil {
		t.Fatalf("failed to create secure mem: %v", err)
	}
	defer sm.Destroy()

	tokens := initProviderKeyTokens(sm, &config.SecretsConfig{}, testLogger(), nil)

	if tokens != nil {
		t.Error("expected nil tokens map when no provider keys")
	}
}

func TestInitProviderKeyTokens_SkipsEmptyKeys(t *testing.T) {
	// Create a fresh secure mem for this test
	sm, err := security.NewSecureMem(security.TokenSizeHint(0, 3)) // 3 provider keys max
	if err != nil {
		t.Fatalf("failed to create secure mem: %v", err)
	}
	defer sm.Destroy()

	secretCfg := &config.SecretsConfig{
		ProviderKeys: map[string]string{
			"valid-provider":   "valid-key",
			"empty-provider":   "",
			"another-provider": "another-key",
		},
	}

	tokens := initProviderKeyTokens(sm, secretCfg, testLogger(), nil)

	if len(tokens) != 2 {
		t.Errorf("expected 2 tokens (empty key skipped), got %d", len(tokens))
	}
	if _, ok := tokens["empty-provider"]; ok {
		t.Error("expected empty-provider to be skipped")
	}
}

func TestSealSecureMem_Nil(t *testing.T) {
	sealSecureMem(nil, testLogger(), nil)
}

func TestSealSecureMem_Valid(t *testing.T) {
	cfg := testConfig()
	secrets := testSecrets()
	gw := New(context.Background(), cfg, secrets, testLogger())

	if gw.SecureMem == nil {
		t.Skip("secure memory not available, skipping")
	}

	sealSecureMem(gw.SecureMem, testLogger(), nil)
}

// TestNew_ZaiCodingPlanRateLimitsDisabled verifies the built-in tri-state
// defaults: zai-coding-plan ships with RPM/TPM disabled (the Coding Plan
// enforces per-model concurrency, not request/token rates), so requests to
// it are never rejected locally even though the governance global (60 RPM)
// would long have tripped.
func TestNew_ZaiCodingPlanRateLimitsDisabled(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	for i := 0; i < 200; i++ {
		if allowed, rej := gw.RateLimiter.CheckDetailed("zai-coding-plan", "https://api.z.ai/api/coding/paas/v4/chat/completions", 0); !allowed {
			t.Fatalf("request %d rejected: %+v (global must not leak into zai-coding-plan)", i, rej)
		}
	}
}

// TestNew_ProviderRateLimitInheritsGlobal verifies providers without a
// built-in default still inherit the governance limits.
func TestNew_ProviderRateLimitInheritsGlobal(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	url := "https://api.deepseek.com/chat/completions"
	for i := 0; i < 60; i++ {
		if allowed, rej := gw.RateLimiter.CheckDetailed("deepseek", url, 0); !allowed {
			t.Fatalf("request %d rejected early: %+v", i, rej)
		}
	}
	if allowed, rej := gw.RateLimiter.CheckDetailed("deepseek", url, 0); allowed {
		t.Fatal("expected global RPM (60) to reject request 61 for deepseek")
	} else if rej.Dimension != infra.RateLimitDimensionRPM {
		t.Fatalf("expected rpm rejection, got %+v", rej)
	}
}

// TestNew_ProviderRateLimitUserOverride verifies an explicit user limit
// wins over both the built-in default and the governance global.
func TestNew_ProviderRateLimitUserOverride(t *testing.T) {
	cfg := testConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"zai-coding-plan": {RatelimitMaxRPM: config.PtrTo(2)},
	}
	gw := New(context.Background(), cfg, testSecrets(), testLogger())

	url := "https://api.z.ai/api/coding/paas/v4/chat/completions"
	for i := 0; i < 2; i++ {
		if !gw.RateLimiter.Check("zai-coding-plan", url, 0) {
			t.Fatalf("request %d should pass with rpm=2", i+1)
		}
	}
	if allowed, rej := gw.RateLimiter.CheckDetailed("zai-coding-plan", url, 0); allowed {
		t.Fatal("third request should be rejected with rpm=2 override")
	} else if rej.Dimension != infra.RateLimitDimensionRPM || rej.Limit != 2 {
		t.Fatalf("expected rpm limit 2, got %+v", rej)
	}
}

// TestShutdown_UnloadsEngineModelsAndStopsFetcher verifies the graceful
// shutdown sequence: pinned local-engine models are unloaded, the quota
// fetcher (started on a service-lifetime context) stops via Close, and
// Shutdown returns within its budget.
func TestShutdown_UnloadsEngineModelsAndStopsFetcher(t *testing.T) {
	var mu sync.Mutex
	var unloadKeepAlives []int
	engineServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			KeepAlive int `json:"keep_alive"`
		}
		if body, err := io.ReadAll(r.Body); err == nil {
			_ = json.Unmarshal(body, &req)
		}
		mu.Lock()
		unloadKeepAlives = append(unloadKeepAlives, req.KeepAlive)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"done": true, "response": ""}`))
	}))
	defer engineServer.Close()

	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	engine := local.NewEngineManager(&config.LocalEngineConfig{
		BaseURL:        engineServer.URL,
		TimeoutSeconds: 5,
		MaxSessions:    3,
		StartupModels:  []string{"test-model"},
	}, nil, testLogger())
	if err := engine.Startup(context.Background()); err != nil {
		t.Fatalf("engine startup: %v", err)
	}
	gw.LocalEngineManager = engine

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := gw.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if engine.IsLoaded("test-model") {
		t.Error("startup model should be unloaded after Shutdown")
	}
	mu.Lock()
	defer mu.Unlock()
	// First call is the Startup load (keep_alive=-1, pinned), second is
	// the Shutdown unload (keep_alive=0, evicted from Ollama).
	if len(unloadKeepAlives) != 2 || unloadKeepAlives[0] != -1 || unloadKeepAlives[1] != 0 {
		t.Fatalf("expected [load=-1, unload=0] generate calls, got %v", unloadKeepAlives)
	}

	// Close (inside Shutdown) already stopped the fetcher; a second Stop
	// must be a no-op, not a double-close panic.
	gw.QuotaFetcher.Stop()
}

// TestBuildMCPClientsRequiresDeclaredHeaders pins the NENYA-183 credential
// rule: a server missing a declared required header is not connected and is
// recorded as unavailable (with the reason), so requests that select it can
// fail closed.
func TestBuildMCPClientsRequiresDeclaredHeaders(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{
		MCPServers: map[string]config.MCPServerConfig{
			"ok": {
				URL:             "https://mcp.example.com/sse",
				Headers:         map[string]string{"Authorization": "Bearer token"},
				RequiredHeaders: []string{"Authorization"},
			},
			"missing": {
				URL:             "https://mcp.example.com/sse",
				RequiredHeaders: []string{"Authorization"},
			},
			"empty-value": {
				URL:             "https://mcp.example.com/sse",
				Headers:         map[string]string{"Authorization": "  "},
				RequiredHeaders: []string{"Authorization"},
			},
		},
	}

	clients, unavailable := buildMCPClients(cfg, testSecrets(), logger)
	if _, ok := clients["ok"]; !ok {
		t.Error("server with its required header must be connected")
	}
	if _, ok := clients["missing"]; ok {
		t.Error("server missing a required header must not be connected")
	}
	if reason := unavailable["missing"]; reason == "" || !strings.Contains(reason, "Authorization") {
		t.Errorf("unavailable reason = %q, want it to name the header", reason)
	}
	if _, ok := clients["empty-value"]; ok {
		t.Error("a whitespace-only required header value must count as missing")
	}
	if reason := unavailable["empty-value"]; !strings.Contains(reason, "Authorization") {
		t.Errorf("blank-value reason = %q, want it to name the header", reason)
	}
	if _, ok := unavailable["ok"]; ok {
		t.Error("a healthy server must not be recorded as unavailable")
	}
}

// TestMCPUnavailableMarkSemantics pins the NENYA-183 mark lifecycle: a
// build-time refusal is permanent until reload, a runtime credential rejection
// is transient (so a restored credential is re-probed), and a successful call
// clears either.
func TestMCPUnavailableMarkSemantics(t *testing.T) {
	original := mcpCredentialRejectionCooldown
	t.Cleanup(func() { mcpCredentialRejectionCooldown = original })

	gw := &NenyaGateway{}

	// Nothing recorded: available, and Clear is a no-op.
	if _, ok := gw.MCPUnavailableReason("memory"); ok {
		t.Fatal("a fresh gateway must report every server available")
	}
	gw.ClearMCPUnavailable("memory")

	// Permanent mark survives the cooldown.
	gw.MarkMCPUnavailable("memory", "missing required header Authorization")
	mcpCredentialRejectionCooldown = 0
	if reason, ok := gw.MCPUnavailableReason("memory"); !ok || !strings.Contains(reason, "Authorization") {
		t.Fatalf("permanent mark = %q (ok=%v), want it to survive the cooldown", reason, ok)
	}

	// Transient mark expires, which is what lets the credential be re-probed.
	gw.ClearMCPUnavailable("memory")
	gw.MarkMCPCredentialRejected("memory", "credential rejected")
	mcpCredentialRejectionCooldown = time.Hour
	if _, ok := gw.MCPUnavailableReason("memory"); !ok {
		t.Fatal("a fresh transient mark must keep the server out of service")
	}
	mcpCredentialRejectionCooldown = 0
	if reason, ok := gw.MCPUnavailableReason("memory"); ok {
		t.Fatalf("an expired transient mark must report the server available, got %q", reason)
	}
	// The expired entry is pruned, not merely hidden.
	if snap := gw.MCPUnavailableSnapshot(); len(snap) != 0 {
		t.Fatalf("snapshot after expiry = %v, want empty", snap)
	}

	// A runtime rejection must not downgrade a permanent misconfiguration
	// into a self-healing mark.
	gw.MarkMCPUnavailable("memory", "missing required header Authorization")
	gw.MarkMCPCredentialRejected("memory", "credential rejected")
	mcpCredentialRejectionCooldown = 0
	if reason, ok := gw.MCPUnavailableReason("memory"); !ok || !strings.Contains(reason, "Authorization") {
		t.Fatalf("transient mark downgraded a permanent one: %q (ok=%v)", reason, ok)
	}

	// A success clears a permanent mark too (immediate recovery).
	gw.MarkMCPUnavailable("memory", "missing required header Authorization")
	gw.ClearMCPUnavailable("memory")
	if _, ok := gw.MCPUnavailableReason("memory"); ok {
		t.Fatal("ClearMCPUnavailable must re-enable the server")
	}
}

// ---- exchanged-credential runtime pins (issue d2e00e40, slice 2) ----

func exchangeTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestExchangedKeyServesExchangedToken (P2): the injected credential for an
// exchanged key is the short-lived token returned by the token endpoint —
// never the subject credential, and the exchange authenticates with the
// subject, not the table key.
func TestExchangedKeyServesExchangedToken(t *testing.T) {
	var mu sync.Mutex
	var gotSubject string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		gotSubject = r.PostFormValue("subject_token")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"exchanged-token-A","token_type":"access_token","expires_in":300}`))
	}))
	defer srv.Close()
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	if err := reg.register("sts", &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("subject-cred")}); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	tok, ok := reg.lookup("sts")
	if !ok || string(tok) != "exchanged-token-A" {
		t.Fatalf("registry must serve the exchanged token, got ok=%v tok=%q", ok, tok)
	}
	// The key provider must serve the EXCHANGED token even when the static
	// table still holds the subject credential.
	providers := map[string]*config.Provider{"sts": {AuthStyle: "bearer"}}
	kp := buildKeyProvider(nil, nil, providers, reg)
	k, ok := kp("sts")
	if !ok || string(k) != "exchanged-token-A" {
		t.Fatalf("key provider must serve the exchanged token, not the subject, got ok=%v k=%q", ok, k)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotSubject != "subject-cred" {
		t.Fatalf("exchange must authenticate with the subject credential, got subject_token=%q", gotSubject)
	}
}

// TestExchangedKeyNoRegistryServesTable (P2 control): without a registry the
// key provider keeps the legacy behavior — table credential or fail-closed.
// The registry only ever SHADOWS an existing key; it never invents one.
func TestExchangedKeyNoRegistryServesTable(t *testing.T) {
	providers := map[string]*config.Provider{"sts": {AuthStyle: "bearer", APIKey: "subject-cred"}}
	kp := buildKeyProvider(nil, nil, providers, nil)
	k, ok := kp("sts")
	if !ok || string(k) != "subject-cred" {
		t.Fatalf("legacy table behavior must be preserved without a registry, got ok=%v k=%q", ok, k)
	}
	kp2 := buildKeyProvider(nil, nil, map[string]*config.Provider{"sts": {AuthStyle: "bearer"}}, nil)
	if k, ok := kp2("sts"); ok {
		t.Fatalf("no key anywhere must stay fail-closed, got %q", k)
	}
}

// TestExchangedRegisterFailClosed: a failing or malformed token endpoint
// must make register return an error and leave the key ABSENT (lookup
// false) — dispatch then refuses instead of falling back (GHSA-vjv9).
func TestExchangedRegisterFailClosed(t *testing.T) {
	cases := []struct {
		name string
		body string
		code int
	}{
		{"http-400", `{"error":"invalid_request"}`, http.StatusBadRequest},
		{"malformed-json", `{"access_token":`, http.StatusOK},
		{"missing-expires-in", `{"access_token":"x","token_type":"access_token"}`, http.StatusOK},
		{"zero-expires-in", `{"access_token":"x","expires_in":0}`, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
			if err := reg.register("sts", &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("subject-cred")}); err == nil {
				t.Fatalf("register must fail closed on a %s token endpoint", tc.name)
			}
			if tok, ok := reg.lookup("sts"); ok {
				t.Fatalf("a failed exchange must leave the key absent, got %q", tok)
			}
		})
	}
}

// TestExchangedKeyPreRotationRefresh (P3): the refresh timer re-exchanges
// with the subject credential before expiry and the registry serves the NEW
// token afterward.
func TestExchangedKeyPreRotationRefresh(t *testing.T) {
	var mu sync.Mutex
	served := 0
	refreshed := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		n := served
		mu.Unlock()
		if n == 2 {
			close(refreshed)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"exchanged-token-A","token_type":"access_token","expires_in":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"exchanged-token-B","token_type":"access_token","expires_in":2}`))
	}))
	defer srv.Close()
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	// expires_in 2s, pre-rotation 1s → the refresh exchange fires after ~1s.
	if err := reg.register("sts", &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL, PreRotationSeconds: 1}, subjectStatic: []byte("subject-cred")}); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	if tok, ok := reg.lookup("sts"); !ok || string(tok) != "exchanged-token-A" {
		t.Fatalf("registry must serve the initial token, got ok=%v tok=%q", ok, tok)
	}
	select {
	case <-refreshed:
	case <-time.After(10 * time.Second):
		t.Fatalf("pre-rotation refresh never fired")
	}
	// The handler closes `refreshed` when the refresh REQUEST arrives; the
	// registry's token swap lands after the response is processed — poll
	// briefly for the swap instead of racing it.
	deadline := time.Now().Add(10 * time.Second)
	var tok []byte
	var ok bool
	for {
		tok, ok = reg.lookup("sts")
		if ok && string(tok) == "exchanged-token-B" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("registry never served the refreshed token (ok=%v tok=%q)", ok, tok)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestBuildExchangeRegistryTableSubject pins the table-subject path
// end-to-end: the subject credential stays in SecureMem (provider_keys
// entry), the registry is built from the secrets document, and the served
// token is the exchanged one — the subject reaches only the token endpoint.
func TestBuildExchangeRegistryTableSubject(t *testing.T) {
	var mu sync.Mutex
	var gotSubject string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		gotSubject = r.PostFormValue("subject_token")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"exchanged-token-A","token_type":"access_token","expires_in":300}`))
	}))
	defer srv.Close()
	logger := exchangeTestLogger()
	sm, _ := initSecureMem(&config.SecretsConfig{ClientToken: "client-token-0123456789"}, logger, nil, nil)
	if sm == nil {
		t.Fatalf("secure memory unavailable; the table-subject pin needs it")
	}
	defer sm.Destroy()
	secrets := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
		ProviderKeyExchange: map[string]config.ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: srv.URL},
		},
	}
	providerKeyTokens := initProviderKeyTokens(sm, secrets, logger, nil)
	reg := buildExchangeRegistry(context.Background(), srv.Client(), secrets, sm, providerKeyTokens, logger, nil)
	if reg == nil {
		t.Fatalf("registry must build for an exchanged-key config")
	}
	defer reg.stopAll()
	// Seeding is asynchronous (review round 1, M2/M4) — poll for the
	// initial exchange to land.
	var tok []byte
	var ok bool
	deadline := time.Now().Add(10 * time.Second)
	for {
		tok, ok = reg.lookup("sts")
		if ok && string(tok) == "exchanged-token-A" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("registry never served the exchanged token, got ok=%v tok=%q", ok, tok)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotSubject != "subject-cred" {
		t.Fatalf("exchange must authenticate with the SecureMem subject credential, got subject_token=%q", gotSubject)
	}
}

// ---- slice 3 pins (reload reconcile + configured-key refusal) ----

// exchangeReloadGateway builds a minimal gateway via newGateway (the
// reload_quota_test pattern) so Reload can be exercised in-process. The
// exchange client override lets the fresh registry trust httptest
// certificates (the fleet transport cannot).
func exchangeReloadGateway(t *testing.T, ctx context.Context, cfg *config.Config, secrets *config.SecretsConfig, exchangeClient *http.Client) *NenyaGateway {
	t.Helper()
	gw := newGateway(ctx, *cfg, secrets, exchangeTestLogger(), false, nil, exchangeClient)
	t.Cleanup(gw.Close)
	return gw
}

// ---- slice 4 pins (STS error classification + refresh policy) ----

// TestExchangeErrorClassification pins the RFC 6749 §5.2 / RFC 8693 §3.3
// table: request-scoped codes (client/subject/request faults — retrying
// cannot recover) vs retryable (server faults, unknown codes, errorless
// bodies).
func TestExchangeErrorClassification(t *testing.T) {
	requestScoped := []string{"invalid_request", "invalid_target", "invalid_client",
		"unauthorized_client", "access_denied", "invalid_subject_token",
		"invalid_actor_token", "invalid_resource"}
	for _, code := range requestScoped {
		body := []byte(`{"error":"` + code + `"}`)
		xerr := classifyExchangeError(400, body)
		if xerr.Kind != exchangeErrRequestScoped {
			t.Errorf("OAuth code %q must classify request_scoped, got %q", code, xerr.Kind)
		}
	}
	retryable := []struct{ code, body string }{
		{"server_error", `{"error":"server_error"}`},
		{"temporarily_unavailable", `{"error":"temporarily_unavailable"}`},
		{"some_future_code", `{"error":"some_future_code"}`},
		{"", `{"no_error_field":true}`},
	}
	for _, tc := range retryable {
		xerr := classifyExchangeError(503, []byte(tc.body))
		if xerr.Kind != exchangeErrRetryable {
			t.Errorf("body %s must classify retryable, got %q", tc.body, xerr.Kind)
		}
	}
}

// TestRefreshRequestScopedDropsEntry: a request-scoped refresh failure
// (the STS refused this client — invalid_client) drops the entry so
// dispatch refuses (configured-but-absent), and NO retry request is sent.
func TestRefreshRequestScopedDropsEntry(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"first-token","token_type":"access_token","expires_in":2}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srv.Close()
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true
	reg.mu.Unlock()
	if err := reg.register("sts", &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL, PreRotationSeconds: 1}, subjectStatic: []byte("subject-cred")}); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, ok := reg.lookup("sts"); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a request-scoped refresh failure must drop the entry (dispatch refuses)")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond) // no-retry window
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Fatalf("a request-scoped failure must not retry, got %d hits", hits)
	}
}

// TestRefreshRetryableKeepsTokenAndRetries (control, GREEN-by-design —
// pins the retained behavior against the slice-4 policy change): a
// retryable refresh failure (5xx / temporarily_unavailable) keeps the last
// good token served and retries.
func TestRefreshRetryableKeepsTokenAndRetries(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"first-token","token_type":"access_token","expires_in":2}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
	}))
	defer srv.Close()
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true
	reg.mu.Unlock()
	if err := reg.register("sts", &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL, PreRotationSeconds: 1}, subjectStatic: []byte("subject-cred")}); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	if tok, ok := reg.lookup("sts"); !ok || string(tok) != "first-token" {
		t.Fatalf("registry must keep serving the last good token, got ok=%v %q", ok, tok)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		h := hits
		mu.Unlock()
		if h >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh never fired (hits=%d)", h)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The last good token stays served and the entry survives. The 30s
	// backoff makes a FIRED retry unobservable in a bounded window, so the
	// armed retry timer is the observable contract here.
	if tok, ok := reg.lookup("sts"); !ok || string(tok) != "first-token" {
		t.Fatalf("registry must keep serving the last good token, got ok=%v %q", ok, tok)
	}
	reg.mu.Lock()
	timerArmed := reg.entries["sts"] != nil && reg.entries["sts"].timer != nil
	reg.mu.Unlock()
	if !timerArmed {
		t.Fatalf("a retryable failure must arm a retry timer")
	}
}

// TestRefreshDetachedEntryNoInterference: a refresh holding a DETACHED
// entry (the registry moved on — reconcile replaced it mid-flight) must
// neither delete nor re-arm against the live entry: the request-scoped
// drop path must not remove the NEW entry, and no timer may survive on
// the detached credential.
func TestRefreshDetachedEntryNoInterference(t *testing.T) {
	var muA, muB sync.Mutex
	hitsA, hitsB := 0, 0
	srvA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		muA.Lock()
		hitsA++
		n := hitsA
		muA.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"a-first","token_type":"access_token","expires_in":2}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srvA.Close()
	srvB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		muB.Lock()
		hitsB++
		muB.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"b-token","token_type":"access_token","expires_in":3600}`))
	}))
	defer srvB.Close()
	reg := newExchangeRegistry(context.Background(), srvA.Client(), exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true
	reg.mu.Unlock()
	ecOld := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srvA.URL, PreRotationSeconds: 1}, subjectStatic: []byte("subject-cred")}
	if err := reg.register("sts", ecOld); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	// Simulate reconcile having replaced the entry while a refresh of the
	// OLD credential is about to run: reconcile stops the old timer when
	// it tears the entry down — do the same here.
	reg.mu.Lock()
	if ecOld.timer != nil {
		ecOld.timer.Stop()
	}
	reg.mu.Unlock()
	ecNew := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srvB.URL}, subjectStatic: []byte("subject-cred")}
	if err := reg.register("sts", ecNew); err != nil {
		t.Fatalf("replacement exchange: %v", err)
	}
	reg.mu.Lock()
	stillNew := reg.entries["sts"] == ecNew
	reg.mu.Unlock()
	if !stillNew {
		t.Fatalf("setup: the replacement entry must be live")
	}
	// Run the OLD credential's refresh (the detached path).
	reg.refresh("sts", ecOld)
	// The NEW entry must survive the old credential's request-scoped drop.
	if tok, ok := reg.lookup("sts"); !ok || string(tok) != "b-token" {
		t.Fatalf("the detached refresh must not remove the live entry, got ok=%v %q", ok, tok)
	}
	reg.mu.Lock()
	liveArmed := reg.entries["sts"] != nil && reg.entries["sts"].timer != nil
	reg.mu.Unlock()
	if !liveArmed {
		t.Fatalf("the live entry must keep its refresh timer armed")
	}
	time.Sleep(150 * time.Millisecond)
	muA.Lock()
	a := hitsA
	muA.Unlock()
	muB.Lock()
	b := hitsB
	muB.Unlock()
	if a != 1 {
		t.Fatalf("the detached credential must not touch its endpoint after detach (owned-at-start), got %d hits", a)
	}
	if b != 1 {
		t.Fatalf("the live entry's endpoint must be untouched by the detached refresh, got %d hits", b)
	}
}

// ---- round-2 slice 8 pins ----

// TestWaitForSeedsBoundedAndTerminal (review round 2, MAJOR-1 companion):
// pendingSeeds counts configured-but-unseeded keys; waitForSeeds returns
// as soon as the outstanding seeds settle — landed OR failed terminally —
// and is bounded by its timeout (a permanently failing seed must not burn
// the full cap).
func TestWaitForSeedsBoundedAndTerminal(t *testing.T) {
	reg := newExchangeRegistry(context.Background(), nil, exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["a"] = true
	reg.configuredKeys["b"] = true
	reg.mu.Unlock()
	if got := reg.pendingSeeds(); got != 2 {
		t.Fatalf("two configured-unseeded keys must be pending, got %d", got)
	}
	// a settles terminally (source refused — never seeds), b lands after a
	// short delay.
	reg.mu.Lock()
	reg.seedSettled["a"] = true
	reg.mu.Unlock()
	go func() {
		time.Sleep(60 * time.Millisecond)
		reg.mu.Lock()
		reg.entries["b"] = &exchangedCredential{}
		reg.mu.Unlock()
	}()
	start := time.Now()
	reg.waitForSeeds(3 * time.Second)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("waitForSeeds must return when outstanding seeds settle, took %v", elapsed)
	}
	if got := reg.pendingSeeds(); got != 0 {
		t.Fatalf("all seeds settled, pending = %d", got)
	}
}

// TestReloadRebuildsProdExchangeClient (review round 2, MINOR-1 / m4): a
// gateway built WITHOUT a test override rebuilds its exchange client on
// every reload (network-policy changes reach new STS calls); the test
// override is carried so httptest seeds keep working.
func TestReloadRebuildsProdExchangeClient(t *testing.T) {
	ctx := context.Background()
	secrets := &config.SecretsConfig{ClientToken: "client-token-0123456789"}
	cfg := testConfig()
	gw1 := exchangeReloadGateway(t, ctx, &cfg, secrets, nil)
	cfg2 := testConfig()
	gw2 := gw1.Reload(ctx, cfg2, secrets)
	t.Cleanup(gw2.Close)
	if gw1.exchangeClient == nil || gw2.exchangeClient == nil {
		t.Fatalf("both gateways must own an exchange client")
	}
	if gw1.exchangeClient == gw2.exchangeClient {
		t.Fatalf("prod reloads must REBUILD the exchange client (m4: network-policy changes must reach new STS calls)")
	}
	if gw1.exchangeClientOverride != nil || gw2.exchangeClientOverride != nil {
		t.Fatalf("prod gateways must not carry a test override")
	}
}

// TestExchangedTokenForRefusesConfiguredButAbsent (review round 2, MINOR-2 —
// restored coverage): the fail-closed seam — a key the document declares
// exchanged but whose seed is absent (in flight, dropped, refused)
// REFUSES: the static-table subject is never a fallback. The three call
// sites (buildKeyProvider, GetProviderAPIKey, GetProviderAPIKeyForModel)
// share this one guarded path. Disclosed: the behavior is already correct
// (verified by the round-2 reviewer); this restores the regression guard
// deleted with the slice-3 pins, so there is no RED — the deletion was
// the regression.
func TestExchangedTokenForRefusesConfiguredButAbsent(t *testing.T) {
	reg := newExchangeRegistry(context.Background(), nil, exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true // configured per the fresh document...
	reg.mu.Unlock()                  // ...but no entry: seed absent
	tok, found, configured := reg.exchangeTokenFor("sts")
	if !configured {
		t.Fatalf("the key is configured; the tri-state must say so")
	}
	if found {
		t.Fatalf("a configured-but-absent key must not serve a token, got %q", tok)
	}
	if _, found2, configured2 := reg.exchangeTokenFor("plain"); configured2 || found2 {
		t.Fatalf("an unconfigured key must not claim exchange state, got configured=%v found=%v", configured2, found2)
	}
	// End-to-end through the key-provider seam: the subject sitting in the
	// static table must NOT leak when the exchange key is configured but
	// its seed is absent.
	providers := map[string]*config.Provider{"sts": {AuthStyle: "bearer", APIKey: "subject-cred"}}
	kp := buildKeyProvider(nil, nil, providers, reg)
	if k, ok := kp("sts"); ok {
		t.Fatalf("the key provider must refuse a configured-but-absent exchange key, served %q", k)
	}
}

// TestRefreshSubjectSnapshotRaceStress (review round 2, MINOR-3): refresh
// must take the subject under the registry lock so stopAll's wipe can
// never race the subject bytes into the exchange form. Run under -race;
// the pre-fix window (subjectCredential read unguarded vs wipe under mu)
// is disclosed in the slice-8 record with whatever this observed.
func TestRefreshSubjectSnapshotRaceStress(t *testing.T) {
	for i := 0; i < 30; i++ {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"t","token_type":"access_token","expires_in":3600}`))
		}))
		reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
		reg.mu.Lock()
		reg.configuredKeys["sts"] = true
		reg.mu.Unlock()
		ec := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("subject-cred")}
		if err := reg.register("sts", ec); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		reg.mu.Lock()
		ec.expiresAt = time.Now().Add(time.Millisecond)
		reg.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			reg.refresh("sts", ec)
		}()
		time.Sleep(200 * time.Microsecond)
		reg.stopAll()
		srv.Close()
		<-done
	}
}

// ---- slice 5 pins (structural review remediation: per-gateway registries) ----

// TestReloadCloseOrderKeepsNewRefresh (B1, reviewer-suggested): closing the
// OLD gateway after a reload must NOT kill the NEW gateway's refresh
// lifecycle — the old gateway owns only its own registry.
func TestReloadCloseOrderKeepsNewRefresh(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{"access_token":"rot-A","token_type":"access_token","expires_in":2}`))
			return
		}
		if n == 2 {
			_, _ = w.Write([]byte(`{"access_token":"rot-B","token_type":"access_token","expires_in":2}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"rot-C","token_type":"access_token","expires_in":2}`))
	}))
	defer srv.Close()
	secrets := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
		ProviderKeyExchange: map[string]config.ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: srv.URL, PreRotationSeconds: 1},
		},
	}
	cfg := testConfig()
	gw1 := exchangeReloadGateway(t, ctx, &cfg, secrets, srv.Client())
	cfg2 := testConfig()
	gw2 := gw1.Reload(ctx, cfg2, secrets)
	t.Cleanup(gw2.Close)
	// Close the OLD gateway explicitly BEFORE asserting the new lifecycle.
	gw1.Close()
	// The new gateway's seed + pre-rotation refresh (~1s) must still fire.
	deadline := time.Now().Add(10 * time.Second)
	for {
		tok, ok := gw2.GetProviderAPIKey("sts")
		if ok && string(tok) == "rot-C" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("closing the old gateway killed the new gateway's refresh (ok=%v tok=%q)", ok, tok)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestReloadBuildsFreshRegistryForNewDoc (B1/M1/M2 structural): every
// reload builds a FRESH registry for the new gateway; the old gateway keeps
// serving its OWN view (old token, old configured set) until it is closed.
func TestReloadBuildsFreshRegistryForNewDoc(t *testing.T) {
	ctx := context.Background()
	srvA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"endpoint-A-token","token_type":"access_token","expires_in":3600}`))
	}))
	defer srvA.Close()
	srvB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"endpoint-B-token","token_type":"access_token","expires_in":3600}`))
	}))
	defer srvB.Close()
	secrets1 := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
		ProviderKeyExchange: map[string]config.ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: srvA.URL},
		},
	}
	secrets2 := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
		ProviderKeyExchange: map[string]config.ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: srvB.URL},
		},
	}
	cfg := testConfig()
	gw1 := exchangeReloadGateway(t, ctx, &cfg, secrets1, srvA.Client())
	// Seeding is asynchronous — wait for gw1's initial exchange to land.
	deadline0 := time.Now().Add(10 * time.Second)
	for {
		got, ok := gw1.GetProviderAPIKey("sts")
		if ok && string(got) == "endpoint-A-token" {
			break
		}
		if time.Now().After(deadline0) {
			t.Fatalf("initial gateway never served the exchanged token (ok=%v)", ok)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, ok := gw1.GetProviderAPIKey("sts"); !ok || string(got) != "endpoint-A-token" {
		t.Fatalf("initial gateway must serve the exchanged token, got ok=%v %q", ok, got)
	}
	cfg2 := testConfig()
	gw2 := gw1.Reload(ctx, cfg2, secrets2)
	t.Cleanup(gw2.Close)
	if gw2.exchangeReg == gw1.exchangeReg {
		t.Fatalf("a reload must build a FRESH registry (shared instances are the B1/M1/M2 bug class)")
	}
	// The new gateway serves the NEW doc's token (poll — seeded on its own
	// registry).
	deadline := time.Now().Add(10 * time.Second)
	for {
		tok, ok := gw2.GetProviderAPIKey("sts")
		if ok && string(tok) == "endpoint-B-token" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the new gateway never served the new doc's token (ok=%v tok=%q)", ok, tok)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The OLD gateway keeps serving its OWN view until closed.
	if got, ok := gw1.GetProviderAPIKey("sts"); !ok || string(got) != "endpoint-A-token" {
		t.Fatalf("the old gateway must keep serving its own registry view during the drain window, got ok=%v %q", ok, got)
	}
}

// TestReloadRemovedKeyRevertsOnNewGateway: after a reload that drops the
// exchange entry, the NEW gateway reverts the key to its plain
// provider_keys credential, while the OLD gateway keeps serving its own
// exchanged view during the drain window — never the subject (M1).
func TestReloadRemovedKeyRevertsOnNewGateway(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"endpoint-A-token","token_type":"access_token","expires_in":3600}`))
	}))
	defer srv.Close()
	secrets1 := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
		ProviderKeyExchange: map[string]config.ProviderKeyExchangeConfig{
			"sts": {TokenEndpoint: srv.URL},
		},
	}
	secrets2 := &config.SecretsConfig{
		ClientToken:  "client-token-0123456789",
		ProviderKeys: map[string]string{"sts": "subject-cred"},
	}
	cfg := testConfig()
	gw1 := exchangeReloadGateway(t, ctx, &cfg, secrets1, srv.Client())
	// Seeding is asynchronous — wait for gw1's initial exchange to land.
	deadlineSeed := time.Now().Add(10 * time.Second)
	for {
		got, ok := gw1.GetProviderAPIKey("sts")
		if ok && string(got) == "endpoint-A-token" {
			break
		}
		if time.Now().After(deadlineSeed) {
			t.Fatalf("initial gateway never served the exchanged token (ok=%v)", ok)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, ok := gw1.GetProviderAPIKey("sts"); !ok || string(got) != "endpoint-A-token" {
		t.Fatalf("initial gateway must serve the exchanged token, got ok=%v %q", ok, got)
	}
	cfg2 := testConfig()
	gw2 := gw1.Reload(ctx, cfg2, secrets2)
	t.Cleanup(gw2.Close)
	got, ok := gw2.GetProviderAPIKey("sts")
	if !ok || string(got) != "subject-cred" {
		t.Fatalf("the new gateway must revert a removed exchange key to its plain provider_keys credential, got ok=%v %q", ok, got)
	}
	if tok, ok := gw2.exchangeReg.lookup("sts"); ok {
		t.Fatalf("the new registry must not hold a removed key, got %q", tok)
	}
	// OLD gateway drain window: still its OWN exchanged view — never the
	// subject (the M1 breach).
	got1, ok1 := gw1.GetProviderAPIKey("sts")
	if !ok1 || string(got1) != "endpoint-A-token" {
		t.Fatalf("the old gateway must keep serving its own exchanged view during the drain window, got ok=%v %q", ok1, got1)
	}
}

// ---- slice 7b pins (review round 1: m5 metrics surface) ----

// recordingExchangeMetrics is a fake exchangeMetrics recording the
// operation/outcome calls in order.
type recordingExchangeMetrics struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingExchangeMetrics) RecordExchange(operation, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, operation+"/"+outcome)
}

// TestExchangeRegistryRecordsMetrics: the registry reports its exchange
// transitions through the injected metrics surface with the closed outcome
// vocabulary — initial success, mid-life refresh success, retryable
// failure, request-scoped drop.
func TestExchangeRegistryRecordsMetrics(t *testing.T) {
	var mu sync.Mutex
	mode := 1 // 1 = success, 2 = retryable (server_error), 3 = request-scoped (invalid_client)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case 1:
			_, _ = w.Write([]byte(`{"access_token":"t","token_type":"access_token","expires_in":3600}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"server_error"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}
	}))
	defer srv.Close()
	rec := &recordingExchangeMetrics{}
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	reg.metrics = rec
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true
	reg.mu.Unlock()
	ec := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("subject-cred")}
	if err := reg.register("sts", ec); err != nil {
		t.Fatalf("seed exchange: %v", err)
	}
	mu.Lock()
	mode = 1
	mu.Unlock()
	reg.mu.Lock()
	ec.expiresAt = time.Now().Add(time.Second)
	reg.mu.Unlock()
	reg.refresh("sts", ec) // refresh/success (re-exchange + re-arm)
	mu.Lock()
	mode = 2
	mu.Unlock()
	reg.mu.Lock()
	ec.expiresAt = time.Now().Add(time.Second)
	reg.mu.Unlock()
	reg.refresh("sts", ec) // refresh/retryable_failure (token kept, retry armed)
	mu.Lock()
	mode = 3
	mu.Unlock()
	reg.refresh("sts", ec) // refresh/request_scoped_drop (entry dropped)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := []string{"initial_exchange/success", "refresh/success", "refresh/retryable_failure", "refresh/request_scoped_drop"}
	if len(rec.calls) != len(want) {
		t.Fatalf("expected %v, got %v", want, rec.calls)
	}
	for i, w := range want {
		if rec.calls[i] != w {
			t.Fatalf("call %d = %q, want %q (all: %v)", i, rec.calls[i], w, rec.calls)
		}
	}
}

// TestExchangeHostileExpiresInDoesNotHammer (m1): a hostile expires_in
// (~9.2e18) must not overflow time.Duration into a negative expiry — that
// drove armRefresh's 1s floor and a 1 Hz re-exchange loop for process
// life. The lifetime is clamped, the token is served, and the endpoint is
// hit exactly once.
func TestExchangeHostileExpiresInDoesNotHammer(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"clamped-token","token_type":"access_token","expires_in":9223372036854775807}`))
		_ = n
	}))
	defer srv.Close()
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	defer reg.stopAll()
	reg.mu.Lock()
	reg.configuredKeys["sts"] = true
	reg.mu.Unlock()
	ec := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL, PreRotationSeconds: 1}, subjectStatic: []byte("subject-cred")}
	if err := reg.register("sts", ec); err != nil {
		t.Fatalf("initial exchange with a hostile expires_in must succeed: %v", err)
	}
	time.Sleep(1200 * time.Millisecond)
	mu.Lock()
	h := hits
	mu.Unlock()
	if h != 1 {
		t.Fatalf("a clamped lifetime must not fire refreshes, got %d endpoint hits", h)
	}
	reg.mu.Lock()
	until := time.Until(ec.expiresAt)
	reg.mu.Unlock()
	if until <= 24*time.Hour {
		t.Fatalf("the clamped expiry must stay far in the future, got %v", until)
	}
}

// TestRefreshDelayCapsPreRotation (m3): the pre-rotation window is capped
// at half the observed lifetime — a token whose lifetime is shorter than
// the configured window cannot drive a 1 Hz re-exchange loop.
func TestRefreshDelayCapsPreRotation(t *testing.T) {
	cases := []struct {
		name     string
		lifetime time.Duration
		pre      time.Duration
		want     time.Duration
	}{
		{"lifetime equal to the window is capped at half", 3600 * time.Second, 3600 * time.Second, 1800 * time.Second},
		{"tiny lifetime caps the window", 2 * time.Second, 3600 * time.Second, time.Second},
		{"normal window untouched", 3600 * time.Second, 60 * time.Second, 3540 * time.Second},
		{"lifetime below the window refreshes at half-life", time.Second, 60 * time.Second, 500 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := refreshDelay(tc.lifetime, tc.pre); got != tc.want {
				t.Fatalf("refreshDelay(%v, %v) = %v, want %v", tc.lifetime, tc.pre, got, tc.want)
			}
		})
	}
}

// TestStopAllAndDropWipeCredentialBuffers (m2): destroying an entry — via
// stopAll or the request-scoped dropEntry — must wipe the short-lived
// token AND the explicit subject bytes, consistent with the wipe-on-swap
// discipline (live short-lived credentials must not survive teardown in
// heap memory).
func TestStopAllAndDropWipeCredentialBuffers(t *testing.T) {
	allZero := func(b []byte) bool {
		for _, v := range b {
			if v != 0 {
				return false
			}
		}
		return true
	}
	newSeededEntry := func() (*exchangeRegistry, *exchangedCredential) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"wiped-token","token_type":"access_token","expires_in":3600}`))
		}))
		reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
		reg.mu.Lock()
		reg.configuredKeys["sts"] = true
		reg.mu.Unlock()
		ec := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("subject-cred")}
		if err := reg.register("sts", ec); err != nil {
			t.Fatalf("seed exchange: %v", err)
		}
		return reg, ec
	}
	reg1, ec1 := newSeededEntry()
	reg1.stopAll()
	if !allZero(ec1.current) || !allZero(ec1.subjectStatic) {
		t.Fatalf("stopAll must wipe the token and subject buffers (current zero=%v, subject zero=%v)", allZero(ec1.current), allZero(ec1.subjectStatic))
	}
	reg2, ec2 := newSeededEntry()
	reg2.dropEntry("sts", ec2)
	if !allZero(ec2.current) || !allZero(ec2.subjectStatic) {
		t.Fatalf("dropEntry must wipe the token and subject buffers (current zero=%v, subject zero=%v)", allZero(ec2.current), allZero(ec2.subjectStatic))
	}
}

// TestExchangeSendsConfiguredSubjectTokenType (n3): the exchange form
// carries the CONFIGURED subject_token_type (enabling JWT-subject STS
// exchanges); unset keeps the RFC-8693 access_token default.
func TestExchangeSendsConfiguredSubjectTokenType(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		sent = append(sent, r.Form.Get("subject_token_type"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"access_token","expires_in":3600}`))
	}))
	defer srv.Close()
	// Configured: the JWT-subject URN must ride the form.
	reg := newExchangeRegistry(context.Background(), srv.Client(), exchangeTestLogger())
	defer reg.stopAll()
	ec := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL, SubjectTokenType: "urn:ietf:params:oauth:token-type:jwt"}, subjectStatic: []byte("s")}
	if err := reg.register("sts", ec); err != nil {
		t.Fatalf("configured-subject_token_type exchange: %v", err)
	}
	// Default: unset keeps the access_token URN.
	ec2 := &exchangedCredential{cfg: config.ProviderKeyExchangeConfig{TokenEndpoint: srv.URL}, subjectStatic: []byte("s")}
	if err := reg.register("sts2", ec2); err != nil {
		t.Fatalf("default exchange: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("expected two exchanges, got %d", len(sent))
	}
	if sent[0] != "urn:ietf:params:oauth:token-type:jwt" {
		t.Fatalf("the configured subject_token_type must ride the form, got %q", sent[0])
	}
	if sent[1] != "urn:ietf:params:oauth:token-type:access_token" {
		t.Fatalf("an unset subject_token_type must default to the access_token URN, got %q", sent[1])
	}
}
