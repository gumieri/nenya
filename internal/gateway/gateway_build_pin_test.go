package gateway

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/security"
)

// TestNewGatewayBuildWiring pins the observable wiring of the
// buildGateway stage (NENYA-368) through the public New entry point, so
// the options-struct refactor of buildGateway's 20-parameter signature
// is guarded by behavior equivalence rather than by hope. The test is
// green before and after the refactor by construction: it pins what the
// constructor must produce, not how it is spelled. Zero providers are
// configured so model discovery is trivial (no network); New starts the
// quota poller (startQuota=true), so Close must run in cleanup.
func TestNewGatewayBuildWiring(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	bouncerEnabled := true
	rpm := 7
	cacheEnabled := true
	cfg := config.Config{
		Bouncer: config.BouncerConfig{
			Enabled:        &bouncerEnabled,
			RedactPatterns: []string{`sk-[A-Za-z0-9]{8}`},
		},
		Governance: config.GovernanceConfig{
			RatelimitMaxRPM:          &rpm,
			BlockedExecutionPatterns: []string{`rm -rf /`},
		},
		ResponseCache: config.ResponseCacheConfig{
			Enabled: &cacheEnabled,
		},
	}

	gw := New(ctx, cfg, nil, logger)
	t.Cleanup(gw.Close)

	if gw == nil {
		t.Fatal("New returned nil")
	}
	if gw.Logger != logger {
		t.Error("logger not plumbed to the gateway")
	}
	if len(gw.Config.Governance.BlockedExecutionPatterns) != 1 ||
		gw.Config.Governance.BlockedExecutionPatterns[0] != `rm -rf /` {
		t.Errorf("config not carried: blocked patterns = %v", gw.Config.Governance.BlockedExecutionPatterns)
	}
	if len(gw.SecretPatterns) != 1 {
		t.Errorf("secret patterns: got %d compiled, want 1", len(gw.SecretPatterns))
	}
	if len(gw.BlockedPatterns) != 1 {
		t.Errorf("blocked patterns: got %d compiled, want 1", len(gw.BlockedPatterns))
	}

	// Subsystem construction: every field buildGateway must populate.
	nonNil := map[string]any{
		"RateLimiter":        gw.RateLimiter,
		"ConcurrencyLimiter": gw.ConcurrencyLimiter,
		"KeyUsage":           gw.KeyUsage,
		"Stats":              gw.Stats,
		"AgentState":         gw.AgentState,
		"SessionRouter":      gw.SessionRouter,
		"AccountManager":     gw.AccountManager,
		"ThoughtSigCache":    gw.ThoughtSigCache,
		"WindowSummaries":    gw.WindowSummaries,
		"WindowHeads":        gw.WindowHeads,
		"TfidfSelections":    gw.TfidfSelections,
		"ResponseCache":      gw.ResponseCache,
		"MCPClients":         gw.MCPClients,
		"MCPToolIndex":       gw.MCPToolIndex,
		"ToolSelectionMemo":  gw.ToolSelectionMemo,
		"LatencyTracker":     gw.LatencyTracker,
		"CacheState":         gw.CacheState,
		"CostTracker":        gw.CostTracker,
		"Calibration":        gw.Calibration,
		"BillingTracker":     gw.BillingTracker,
		"QuotaFetcher":       gw.QuotaFetcher,
	}
	for name, v := range nonNil {
		if v == nil || reflect.ValueOf(v).IsNil() {
			t.Errorf("%s not constructed", name)
		}
	}

	// No secrets: secure-memory surfaces must stay empty (initSecureMem
	// nil-safety), never partially initialized.
	if gw.SecureMem != nil {
		t.Error("SecureMem constructed without secrets")
	}
	if gw.ClientTokenRef != (security.SecureToken{}) {
		t.Error("ClientTokenRef set without secrets")
	}
	if len(gw.ProviderKeyTokens) != 0 {
		t.Errorf("ProviderKeyTokens populated without secrets: %d entries", len(gw.ProviderKeyTokens))
	}
}
