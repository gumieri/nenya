package config

import (
	"testing"
)

// TestResolveProvidersCarriesPeakRouting pins the resolved-provider mapping
// (RED-first): the peak_routing policy must survive ResolveProviders so the
// proxy target builder and the pre-dispatch guards can consult it. An unset
// policy resolves empty — the zero value is meaningful (time-invariant
// routing), not a missing field.
func TestResolveProvidersCarriesPeakRouting(t *testing.T) {
	cfg := &Config{Providers: map[string]ProviderConfig{
		"zcp": {URL: "https://example.test/v4", AuthStyle: "bearer", PeakRouting: "off"},
		"oth": {URL: "https://example.test/other", AuthStyle: "bearer"},
	}}
	if err := ApplyDefaults(cfg); err != nil {
		t.Fatalf("ApplyDefaults: %v", err)
	}
	secrets := &SecretsConfig{ProviderKeys: map[string]string{
		"zcp": "test-provider-key-1",
		"oth": "test-provider-key-2",
	}}
	providers := ResolveProviders(cfg, secrets)
	if got := providers["zcp"].PeakRouting; got != "off" {
		t.Fatalf("resolved zcp PeakRouting = %q, want %q", got, "off")
	}
	if got := providers["oth"].PeakRouting; got != "" {
		t.Fatalf("unset peak_routing must resolve empty, got %q", got)
	}
}
