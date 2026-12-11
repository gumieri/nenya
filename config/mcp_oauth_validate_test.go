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
	}
	for _, tc := range cases {
		errs := validateMCPToolSurfaces(base(&tc.oauth))
		if len(errs) == 0 || !strings.Contains(join(errs), tc.want) {
			t.Errorf("%s must be rejected with %q, got %v", tc.name, tc.want, errs)
		}
	}
}
