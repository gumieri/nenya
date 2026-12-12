package gateway

// Pins for the part-2a OAuth wiring (7915dcf5 slice 2, updated review
// round 1): an OAuth-armed server whose secrets do not resolve is taken
// OUT of service — never connected unauthenticated (NENYA-183's contract,
// the same fail-closed shape as the header-reference gate) — and the
// /statsz unavailable reason is sanitized (finding 10: the detail chain
// carries secret-file paths and env names; it stays in the gateway log).
// The binding proof is the mutation: drop the arming gate in
// buildMCPClients and this pin goes red (the server would construct with
// no credential).

import (
	"path/filepath"
	"strings"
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
	// Finding 10: the reason is the sanitized constant — no error chain,
	// no secret-file paths, no env names on the unauthenticated surface.
	if reason != mcpOAuthArmingFailure {
		t.Fatalf("the unavailable reason must be the sanitized constant, got %q", reason)
	}
}

// TestBuildMCPOAuthSessionArmingRefusals pins every arming refusal
// (round 2 hardening): a client_secret without its client_id, a missing
// token_store_path, and a missing redirect_uri each fail the arming —
// the caller marks the server unavailable, never a half-credentialled
// client.
func TestBuildMCPOAuthSessionArmingRefusals(t *testing.T) {
	t.Setenv("NENYA_TEST_GW_ARM_KEY", strings.Repeat("k", 32))
	base := config.MCPOAuthConfig{
		Enabled:        true,
		SealKey:        "env:NENYA_TEST_GW_ARM_KEY",
		TokenStorePath: filepath.Join(t.TempDir(), "tokens.enc"),
		RedirectURI:    "http://127.0.0.1:0/callback",
	}
	cases := []struct {
		name   string
		mutate func(*config.MCPOAuthConfig)
		want   string
	}{
		{"client_secret-without-client_id", func(o *config.MCPOAuthConfig) { o.ClientSecret = "env:NENYA_TEST_MISSING_SECRET" }, "client_secret requires a pre-registered client_id"},
		{"missing-token_store_path", func(o *config.MCPOAuthConfig) { o.TokenStorePath = "" }, "token_store_path is required"},
		{"missing-redirect_uri", func(o *config.MCPOAuthConfig) { o.RedirectURI = "" }, "redirect_uri is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := base
			tc.mutate(&o)
			if _, err := buildMCPOAuthSession(testConfig(), o, "http://127.0.0.1:9/mcp", testLogger()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("arming must refuse with %q, got %v", tc.want, err)
			}
		})
	}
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
