package config

import (
	"strings"
	"testing"
)

// TestValidateHTTPVersionClosedSet pins the http_version transport protocol
// vocabulary (NENYA-493, RED-first): the field is a closed set — the empty
// default plus "auto" and "http1". A typo like "h2c" or a case slip like
// "HTTP1" must refuse the load with a message naming the field and the
// allowed values; a silent no-op would leave an operator convinced their
// provider is pinned to HTTP/1.1 when HTTP/2 is still attempted.
func TestValidateHTTPVersionClosedSet(t *testing.T) {
	for _, bad := range []string{"h2c", "HTTP1", " http1", "http2"} {
		cfg := &Config{Providers: map[string]ProviderConfig{
			"p": {URL: "https://example.test/v4", AuthStyle: "bearer", HTTPVersion: bad},
		}}
		errs := validateKeyLimits(cfg, nil)
		joined := strings.Join(errs, "; ")
		if !strings.Contains(joined, "http_version") {
			t.Errorf("http_version %q must be rejected with a message naming the field, got: %v", bad, errs)
		}
		if !strings.Contains(joined, `"auto"`) || !strings.Contains(joined, `"http1"`) {
			t.Errorf("http_version %q rejection must list the allowed values, got: %v", bad, errs)
		}
	}
	for _, good := range []string{"", "auto", "http1"} {
		cfg := &Config{Providers: map[string]ProviderConfig{
			"p": {URL: "https://example.test/v4", AuthStyle: "bearer", HTTPVersion: good},
		}}
		if errs := validateKeyLimits(cfg, nil); len(errs) != 0 {
			t.Errorf("http_version %q must pass, got: %v", good, errs)
		}
	}
}

// TestResolveProvidersCarriesHTTPVersion pins the resolved-Provider copy:
// the transport builder reads Provider.HTTPVersion, so a dropped merge line
// would silently un-pin every provider (the knob would validate and then
// never reach the transport).
func TestResolveProvidersCarriesHTTPVersion(t *testing.T) {
	cfg := &Config{Providers: map[string]ProviderConfig{
		"p": {URL: "https://example.test/v4", AuthStyle: "bearer", HTTPVersion: "http1"},
	}}
	providers := ResolveProviders(cfg, &SecretsConfig{})
	if got := providers["p"].HTTPVersion; got != "http1" {
		t.Fatalf("resolved Provider.HTTPVersion = %q, want http1", got)
	}
}
