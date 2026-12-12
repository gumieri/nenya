package gateway

// Pins for the part-2a OAuth wiring (7915dcf5 slice 2): an OAuth-armed
// server whose secrets do not resolve is taken OUT of service — never
// connected unauthenticated (NENYA-183's contract, the same fail-closed
// shape as the header-reference gate). The binding proof is the mutation:
// drop the arming gate in buildMCPClients and this pin goes red (the
// server would construct with no credential).

import (
	"path/filepath"
	"testing"

	"github.com/nenya/config"
)

func TestOAuthArmedServerUnresolvableSealKeyFailsClosed(t *testing.T) {
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"srv": {
			URL: "http://127.0.0.1:9/mcp",
			OAuth: &config.MCPOAuthConfig{
				Enabled:        true,
				SealKey:        "env:NENYA_TEST_MISSING_SEAL_KEY",
				TokenStorePath: filepath.Join(t.TempDir(), "tokens.enc"),
				RedirectURI:    "http://127.0.0.1:0/callback",
			},
		},
	}
	clients, unavailable := buildMCPClients(cfg, testSecrets(), testLogger())
	if _, ok := clients["srv"]; ok {
		t.Fatal("an OAuth-armed server with an unresolvable seal key must not construct a client")
	}
	reason, ok := unavailable["srv"]
	if !ok {
		t.Fatalf("the server must be marked unavailable, got %v", unavailable)
	}
	if !containsOauthReason(reason) {
		t.Fatalf("the unavailability reason must name the oauth arming failure, got %q", reason)
	}
}

func containsOauthReason(reason string) bool {
	return len(reason) >= 6 && reason[:6] == "oauth:"
}

// TestOAuthArmedServerValidSecretsConstructsSession is the control: valid
// secrets arm the session and the server constructs (unavailable stays
// empty for it).
func TestOAuthArmedServerValidSecretsConstructsSession(t *testing.T) {
	t.Setenv("NENYA_TEST_WIRING_SEAL_KEY", "12345678901234567890123456789012")
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"srv": {
			URL: "http://127.0.0.1:9/mcp",
			OAuth: &config.MCPOAuthConfig{
				Enabled:        true,
				SealKey:        "env:NENYA_TEST_WIRING_SEAL_KEY",
				TokenStorePath: filepath.Join(t.TempDir(), "tokens.enc"),
				RedirectURI:    "http://127.0.0.1:0/callback",
			},
		},
	}
	clients, unavailable := buildMCPClients(cfg, testSecrets(), testLogger())
	if _, ok := clients["srv"]; !ok {
		t.Fatalf("a validly armed server must construct a client, unavailable: %v", unavailable)
	}
	if reason, ok := unavailable["srv"]; ok {
		t.Fatalf("a validly armed server must not be unavailable, got %q", reason)
	}
}
