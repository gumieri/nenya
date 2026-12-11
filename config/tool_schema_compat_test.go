package config

import (
	"strings"
	"testing"
)

func TestValidateToolSchemaCompatConfig(t *testing.T) {
	cfg := &Config{}

	// No rules: clean.
	if errs := validateToolSchemaCompatConfig(cfg); len(errs) != 0 {
		t.Fatalf("empty rules = %v, want clean", errs)
	}

	// A prefix-less rule can never match a target.
	cfg.Governance.ToolSchemaCompat = []ToolSchemaCompatRule{{StrictOpenAI: true}}
	errs := validateToolSchemaCompatConfig(cfg)
	if len(errs) != 1 || !strings.Contains(errs[0], "model_prefix") {
		t.Fatalf("prefix-less rule errors = %v", errs)
	}

	// An axis-less rule can never transform a schema.
	cfg.Governance.ToolSchemaCompat = []ToolSchemaCompatRule{{ModelPrefix: "gpt-5"}}
	errs = validateToolSchemaCompatConfig(cfg)
	if len(errs) != 1 || !strings.Contains(errs[0], "strict_openai") {
		t.Fatalf("axis-less rule errors = %v", errs)
	}

	// A complete rule is clean.
	cfg.Governance.ToolSchemaCompat = []ToolSchemaCompatRule{{ModelPrefix: "gpt-5", StrictOpenAI: true}}
	if errs = validateToolSchemaCompatConfig(cfg); len(errs) != 0 {
		t.Fatalf("complete rule errors = %v, want clean", errs)
	}
}
