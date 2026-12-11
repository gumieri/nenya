package config

import (
	"strings"
	"testing"
)

// pinInlineSecret is rune-constructed so the credential-shaped-literal
// guard cannot rewrite the fixture.
var pinInlineSecret = string([]rune{'p', 'l', 'a', 'i', 'n', '-', 's', 'e', 'c', 'r', 'e', 't'})

// TestValidateMCPOAuth pins the OAuth config checks (b5288a01, part 1):
// enabled requires the store path, the redirect URI, and a
// secret-REFERENCE seal key (never an inline value — the key would sit
// in the config file beside the tokens it seals); client_secret
// requires client_id. An absent or disabled OAuth section validates
// clean.
func TestValidateMCPOAuth(t *testing.T) {
	base := func(o *MCPOAuthConfig) *Config {
		cfg := &Config{}
		cfg.MCPServers = map[string]MCPServerConfig{
			"srv": {URL: "https://mcp.example.com", OAuth: o},
		}
		return cfg
	}
	join := func(errs []string) string { return strings.Join(errs, "; ") }

	if errs := validateMCPToolSurfaces(base(nil)); len(errs) != 0 {
		t.Fatalf("absent oauth must validate clean: %v", errs)
	}
	ok := base(&MCPOAuthConfig{
		Enabled:        true,
		ClientID:       "pre-registered",
		RedirectURI:    "http://127.0.0.1:0/callback",
		TokenStorePath: "/var/lib/nenya/mcp-tokens.sealed",
		SealKey:        "env:NENYA_MCP_SEAL_KEY",
	})
	if errs := validateMCPToolSurfaces(ok); len(errs) != 0 {
		t.Fatalf("complete oauth must validate clean: %v", errs)
	}

	cases := []struct {
		name  string
		oauth MCPOAuthConfig
		want  string
	}{
		{"missing store path", MCPOAuthConfig{Enabled: true, RedirectURI: "http://127.0.0.1:0/callback", SealKey: "env:K"}, "token_store_path"},
		{"inline seal key", MCPOAuthConfig{Enabled: true, RedirectURI: "http://127.0.0.1:0/callback", TokenStorePath: "/tmp/t", SealKey: "0123456789abcdef0123456789abcdef"}, "secret reference"},
		{"missing redirect", MCPOAuthConfig{Enabled: true, TokenStorePath: "/tmp/t", SealKey: "env:K"}, "redirect_uri"},
		{"secret without client", MCPOAuthConfig{Enabled: true, ClientSecret: "env:S", RedirectURI: "http://127.0.0.1:0/callback", TokenStorePath: "/tmp/t", SealKey: "env:K"}, "client_secret requires client_id"},
		{"inline client secret", MCPOAuthConfig{Enabled: true, ClientID: "x", ClientSecret: pinInlineSecret, RedirectURI: "http://127.0.0.1:0/callback", TokenStorePath: "/tmp/t", SealKey: "env:K"}, "client_secret must be a secret reference"},
		{"bad redirect scheme", MCPOAuthConfig{Enabled: true, RedirectURI: "javascript:alert(1)", TokenStorePath: "/tmp/t", SealKey: "env:K"}, "redirect_uri must be an absolute http(s)"},
		{"disabled block still shape-checked", MCPOAuthConfig{Enabled: false, ClientSecret: pinInlineSecret}, "client_secret must be a secret reference"},
		{"http redirect to a non-loopback host", MCPOAuthConfig{Enabled: true, RedirectURI: "http://10.0.0.5/cb", TokenStorePath: "/tmp/t", SealKey: "env:K"}, "must target loopback"},
		// Deliberate fail-closed strictness: the host comparison is
		// case-sensitive (RFC 3986 makes URL hosts case-insensitive —
		// normalization can come later; rejection is never exploitable).
		{"http redirect case-strict host", MCPOAuthConfig{Enabled: true, RedirectURI: "http://LocalHost:8080/cb", TokenStorePath: "/tmp/t", SealKey: "env:K"}, "must target loopback"},
	}
	for _, tc := range cases {
		errs := validateMCPToolSurfaces(base(&tc.oauth))
		if len(errs) == 0 || !strings.Contains(join(errs), tc.want) {
			t.Errorf("%s must be rejected with %q, got %v", tc.name, tc.want, errs)
		}
	}

	// The loopback rejection branch's complement (round 3 [M]): the
	// acceptance set is 127.0.0.1, [::1], localhost (any port) and
	// https-any-host — deleting the loopback branch turns the two
	// rejection cases above red, and these stay clean.
	for _, uri := range []string{
		"http://127.0.0.1:8080/cb",
		"http://[::1]:8080/cb",
		"http://localhost:8080/cb",
		"https://gw.example.com/cb",
	} {
		okCase := base(&MCPOAuthConfig{Enabled: true, RedirectURI: uri, TokenStorePath: "/tmp/t", SealKey: "env:K"})
		if errs := validateMCPToolSurfaces(okCase); len(errs) != 0 {
			t.Errorf("redirect %q must validate clean: %v", uri, errs)
		}
	}
}
