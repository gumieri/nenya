package config

import (
	"strings"
	"testing"
)

// NENYA-357 pins: the pseudonymization config surface. Enabling requires
// operator-declared terms and a stable salt (the salt scopes the pseudonym
// space; a rotated salt re-keys every pseudonym and — measured in the C010
// spike — busts the upstream prompt cache completely), and every declared
// kind must be one the pseudonym renderer knows.
func TestValidatePseudonymConfig(t *testing.T) {
	on := true
	off := false
	base := func() *PseudonymConfig {
		return &PseudonymConfig{
			Enabled: &on,
			Terms:   []PseudonymTermConfig{{Value: "Acme Corp", Kind: "company"}},
			Salt:    "stable-salt-0123456789abcdef",
		}
	}
	tests := []struct {
		name    string
		cfg     func() *PseudonymConfig
		wantErr string
	}{
		{"nil section is valid", func() *PseudonymConfig { return nil }, ""},
		{"disabled with nothing else is valid", func() *PseudonymConfig {
			return &PseudonymConfig{Enabled: &off}
		}, ""},
		{"valid enabled section", base, ""},
		{"enabled without terms rejected", func() *PseudonymConfig {
			c := base()
			c.Terms = nil
			return c
		}, "governance.pseudonym.terms: must declare at least one term when enabled"},
		{"enabled with blank term rejected", func() *PseudonymConfig {
			c := base()
			c.Terms[0].Value = "   "
			return c
		}, "governance.pseudonym.terms[0].value: must not be blank"},
		{"enabled with unknown kind rejected", func() *PseudonymConfig {
			c := base()
			c.Terms[0].Kind = "spaceship"
			return c
		}, `governance.pseudonym.terms[0].kind: "spaceship" is not a declared kind`},
		{"enabled without salt rejected", func() *PseudonymConfig {
			c := base()
			c.Salt = ""
			return c
		}, "governance.pseudonym.salt: must be set when enabled"},
		{"enabled with short salt rejected", func() *PseudonymConfig {
			c := base()
			c.Salt = "short"
			return c
		}, "governance.pseudonym.salt: must be at least"},
		{"enabled with blank salt rejected", func() *PseudonymConfig {
			c := base()
			c.Salt = "   "
			return c
		}, "governance.pseudonym.salt: must be set when enabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Governance: GovernanceConfig{Pseudonym: tt.cfg()}}
			errs := validatePseudonymConfig(cfg)
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0], tt.wantErr) {
				t.Fatalf("errs = %v, want one containing %q", errs, tt.wantErr)
			}
		})
	}
}

// The default is OFF with no state: pseudonymization must never touch a
// payload the operator did not opt in.
func TestEffectivePseudonymDefaults(t *testing.T) {
	var g GovernanceConfig
	if g.EffectivePseudonymEnabled() {
		t.Fatal("default must be OFF")
	}
}

// NENYA-360 pins: the C050 Go identifier-stem cloak config surface. The
// cloak requires the pseudonym section's salt, waives the declared-terms
// requirement for code-only operators, and bounds its budget.
func TestValidatePseudonymCodeConfig(t *testing.T) {
	on := true
	base := func() *PseudonymConfig {
		return &PseudonymConfig{
			Enabled: &on,
			Terms:   []PseudonymTermConfig{{Value: "Acme Corp", Kind: "company"}},
			Salt:    "stable-salt-0123456789abcdef",
			Code:    &PseudonymCodeConfig{Enabled: &on},
		}
	}
	tests := []struct {
		name    string
		cfg     func() *PseudonymConfig
		wantErr string
	}{
		{"code off with terms only is valid", func() *PseudonymConfig {
			c := base()
			c.Code = nil
			return c
		}, ""},
		{"code enabled with terms is valid", base, ""},
		{"code enabled code-only (terms waived) is valid", func() *PseudonymConfig {
			c := base()
			c.Terms = nil
			return c
		}, ""},
		{"code enabled without section enabled rejected", func() *PseudonymConfig {
			c := base()
			off := false
			c.Enabled = &off
			return c
		}, "governance.pseudonym.code.enabled: requires governance.pseudonym.enabled"},
		{"code enabled without salt rejected", func() *PseudonymConfig {
			c := base()
			c.Salt = ""
			return c
		}, "governance.pseudonym.salt: must be set when enabled"},
		{"negative max_stems rejected", func() *PseudonymConfig {
			c := base()
			c.Code.MaxStems = -1
			return c
		}, "governance.pseudonym.code.max_stems: must be between 0 and"},
		{"oversized max_stems rejected", func() *PseudonymConfig {
			c := base()
			c.Code.MaxStems = 1 << 20
			return c
		}, "governance.pseudonym.code.max_stems: must be between 0 and"},
		{"blank stop_list entry rejected", func() *PseudonymConfig {
			c := base()
			c.Code.StopList = []string{"gateway", "  "}
			return c
		}, "governance.pseudonym.code.stop_list[1]: must not be blank"},
		// C060 (NENYA-361): the language vocabulary is closed and
		// duplicate-free; the default (absent) is go-only.
		{"valid language set accepted", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{"go", "python", "javascript", "java"}
			return c
		}, ""},
		{"unknown language rejected", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{"go", "rust"}
			return c
		}, "governance.pseudonym.code.languages[1]: unknown language \"rust\""},
		{"duplicate language rejected", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{"python", "python"}
			return c
		}, "governance.pseudonym.code.languages[1]: duplicate language \"python\""},
		{"blank language entry rejected", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{"go", "  "}
			return c
		}, "governance.pseudonym.code.languages[1]: must not be blank"},
		{"whitespace-padded language ids normalize", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{" python "}
			return c
		}, ""},
		{"language ids are case-normalized", func() *PseudonymConfig {
			c := base()
			c.Code.Languages = []string{"Python", "JavaScript"}
			return c
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Governance: GovernanceConfig{Pseudonym: tt.cfg()}}
			errs := validatePseudonymConfig(cfg)
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0], tt.wantErr) {
				t.Fatalf("errs = %v, want one containing %q", errs, tt.wantErr)
			}
		})
	}
}

// The code-cloak default is OFF, nil-safe.
func TestEffectiveCodeDefaults(t *testing.T) {
	var g GovernanceConfig
	if g.EffectiveCodeEnabled() {
		t.Fatal("default must be OFF")
	}
	var p *PseudonymConfig
	if p.EffectiveCodeEnabled() {
		t.Fatal("nil section must be OFF")
	}
}
