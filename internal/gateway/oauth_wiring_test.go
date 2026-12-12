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
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/mcp/oauth"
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

// TestGrantWindowFloor pins the re-claim floor (review round 4,
// finding 2): a window with less than reclaimMinWindow remaining cannot
// honestly serve a fresh URL — discovery + bind + DCR + a browser visit
// would not fit — and must refuse; a full window and a deadline-less
// context must allow it.
func TestGrantWindowFloor(t *testing.T) {
	ample, acancel := context.WithTimeout(context.Background(), oauth.AuthorizeWaitTimeout)
	defer acancel()
	if !grantWindowOK(ample) {
		t.Fatal("a full window must allow a re-claim")
	}
	tight, tcancel := context.WithTimeout(context.Background(), reclaimMinWindow-time.Second)
	defer tcancel()
	if grantWindowOK(tight) {
		t.Fatal("a window below the floor must refuse the re-claim")
	}
	if !grantWindowOK(context.Background()) {
		t.Fatal("a deadline-less context must allow the re-claim")
	}
}

// TestGrantAttemptWindow pins the attempt-window derivation (review
// round 4, finding 2): a fresh overall window yields a full
// wait-timeout attempt; a short remainder caps the attempt at that
// remainder; a remainder below the floor is refused outright.
func TestGrantAttemptWindow(t *testing.T) {
	fresh, fclose := context.WithTimeout(context.Background(), 2*oauth.AuthorizeWaitTimeout)
	actx, acancel, ok := nextGrantAttempt(fresh)
	if !ok {
		t.Fatal("a fresh overall window must allow an attempt")
	}
	if dl, _ := actx.Deadline(); time.Until(dl) > oauth.AuthorizeWaitTimeout+50*time.Millisecond {
		t.Fatalf("the attempt must not exceed the operator window")
	}
	acancel()
	fclose()

	short, sclose := context.WithTimeout(context.Background(), 90*time.Second)
	actx2, acancel2, ok2 := nextGrantAttempt(short)
	if !ok2 {
		t.Fatal("a 90s remainder is above the floor — attempt allowed")
	}
	if dl2, _ := actx2.Deadline(); time.Until(dl2) > 90*time.Second+50*time.Millisecond {
		t.Fatalf("the attempt must be capped by the overall remainder")
	}
	acancel2()
	sclose()

	spent, pclose := context.WithTimeout(context.Background(), reclaimMinWindow-time.Second)
	if _, _, ok3 := nextGrantAttempt(spent); ok3 {
		t.Fatal("a remainder below the floor must refuse the attempt")
	}
	pclose()
}
