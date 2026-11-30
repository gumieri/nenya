package config

import (
	"strings"
	"testing"
)

// NENYA-372 pins: {secret:<path>} references embedded in mcp_servers
// header values. Resolution happens at transport construction against the
// already-resolved secrets document; the grammar is validated at load.

func TestContainsSecretRef(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"plain value", "Bearer sk-live-123", false},
		{"empty value", "", false},
		{"brace but not a ref", `{"json":1}`, false},
		{"bare prefix no close", "{secret:provider_keys.x", true},
		{"well-formed", "Bearer {secret:provider_keys.zai-coding-plan}", true},
		{"two refs", "{secret:provider_keys.a}-{secret:provider_keys.b}", true},
		{"empty path still reference-shaped", "Bearer {secret:}", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ContainsSecretRef(tc.value); got != tc.want {
				t.Fatalf("ContainsSecretRef(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestValidateHeaderSecretRefsGrammar(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"plain value", "Bearer sk-live", false},
		{"JSON-ish literal with braces", `{"a":1}`, false},
		{"well-formed ref", "Bearer {secret:provider_keys.x}", false},
		{"two well-formed refs", "{secret:provider_keys.a}/{secret:provider_keys.b}", false},
		{"empty path", "Bearer {secret:}", true},
		{"whitespace path", "Bearer {secret:   }", true},
		{"unclosed", "Bearer {secret:provider_keys.x", true},
		{"stray close is inert literal", "Bearer }secret:", false},
		{"nested open", "Bearer {secret:{secret:a}}", true},
		{"ref then inert literal brace", "{secret:a}{x", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHeaderSecretRefs("Authorization", tc.value)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateHeaderSecretRefs(%q) = nil, want error", tc.value)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateHeaderSecretRefs(%q) = %v, want nil", tc.value, err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "Authorization") {
				t.Fatalf("error %v does not name the header", err)
			}
		})
	}
}

func TestResolveHeaderSecretRefs(t *testing.T) {
	secrets := &SecretsConfig{
		ClientToken:  "ct-1",
		ProviderKeys: map[string]string{"zai-coding-plan": "sk-plan", "team": "core"},
		ApiKeys: map[string]ApiKey{
			"ci": {Token: "ak-ci"},
		},
	}
	cases := []struct {
		name    string
		value   string
		want    string
		wantErr string // "" = no error; substring = expected in error
	}{
		{"no refs passthrough", "Bearer sk-live", "Bearer sk-live", ""},
		{"single ref", "Bearer {secret:provider_keys.zai-coding-plan}", "Bearer sk-plan", ""},
		{"two refs composed", "team-{secret:provider_keys.team}-{secret:provider_keys.zai-coding-plan}", "team-core-sk-plan", ""},
		{"client_token path", "{secret:client_token}", "ct-1", ""},
		{"api key token path", "{secret:api_keys.ci.token}", "ak-ci", ""},
		{"unknown provider key", "{secret:provider_keys.absent}", "", "not found"},
		{"unknown section", "{secret:tokens.x}", "", "unsupported secret path"},
		{"api key without token leaf", "{secret:api_keys.ci}", "", "unsupported secret path"},
		{"api key wrong leaf", "{secret:api_keys.ci.name}", "", "unsupported secret path"},
		{"empty resolution", "{secret:provider_keys.void}", "", "empty"},
	}
	secrets.ProviderKeys["void"] = "   "
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveHeaderSecretRefs("Authorization", tc.value, secrets)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ResolveHeaderSecretRefs(%q) = %q, nil error, want error containing %q", tc.value, got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v does not contain %q", err, tc.wantErr)
				}
				// The error must name the header, or the broken header is
				// unidentifiable in logs and /statsz (round-1 review M-1).
				if !strings.Contains(err.Error(), "Authorization") {
					t.Fatalf("error %v does not name the header", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveHeaderSecretRefs(%q) errored: %v", tc.value, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveHeaderSecretRefs(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

func TestResolveHeaderSecretRefsNilSecrets(t *testing.T) {
	// A reference with no secrets document is unresolvable: fail closed.
	if _, err := ResolveHeaderSecretRefs("Authorization", "Bearer {secret:provider_keys.x}", nil); err == nil {
		t.Fatal("nil secrets must fail closed")
	}
	// A literal value needs no document.
	got, err := ResolveHeaderSecretRefs("Authorization", "Bearer literal", nil)
	if err != nil || got != "Bearer literal" {
		t.Fatalf("literal passthrough with nil secrets = %q, %v", got, err)
	}
}

// TestResolveHeaderSecretRefsTrimsValue pins the trim rule: a plaintext
// secrets entry with stray whitespace is normalized like the env:/file:
// pipeline, so the wire header never carries leading/trailing spaces.
func TestResolveHeaderSecretRefsTrimsValue(t *testing.T) {
	secrets := &SecretsConfig{ProviderKeys: map[string]string{"sloppy": "  sk-plan  "}}
	got, err := ResolveHeaderSecretRefs("Authorization", "Bearer {secret:provider_keys.sloppy}", secrets)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != "Bearer sk-plan" {
		t.Fatalf("resolved header = %q, want trimmed credential", got)
	}
}

// TestResolveHeaderSecretRefsFailsClosedOnBareMarker pins the defense-in-depth
// rule: a bare "{secret:}" marker that somehow skipped load validation still
// fails resolution (never rides the wire verbatim).
func TestResolveHeaderSecretRefsFailsClosedOnBareMarker(t *testing.T) {
	secrets := &SecretsConfig{ProviderKeys: map[string]string{"x": "v"}}
	if _, err := ResolveHeaderSecretRefs("Authorization", "Bearer {secret:}", secrets); err == nil {
		t.Fatal("bare {secret:} marker must fail resolution")
	}
}

func TestValidateMCPServerConfigsRejectsMalformedSecretRef(t *testing.T) {
	cfg := &Config{
		MCPServers: map[string]MCPServerConfig{
			"zread": {
				URL:     "https://zread.example/sse",
				Headers: map[string]string{"Authorization": "Bearer {secret:provider_keys.x"},
			},
		},
	}
	errs := validateMCPServerConfigs(cfg, testLogger())
	found := false
	for _, e := range errs {
		if strings.Contains(e, "Authorization") && strings.Contains(e, "secret reference") {
			found = true
		}
	}
	if !found {
		t.Fatalf("malformed {secret: ref not reported at load: %v", errs)
	}
}

func TestValidateMCPServerConfigsAcceptsWellFormedSecretRef(t *testing.T) {
	cfg := &Config{
		MCPServers: map[string]MCPServerConfig{
			"zread": {
				URL:     "https://zread.example/sse",
				Headers: map[string]string{"Authorization": "Bearer {secret:provider_keys.zai-coding-plan}"},
			},
		},
	}
	if errs := validateMCPServerConfigs(cfg, testLogger()); len(errs) != 0 {
		t.Fatalf("well-formed {secret: ref must pass validation, got %v", errs)
	}
}
