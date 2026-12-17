package config

import (
	"strings"
	"testing"
)

// TestValidatePeakRoutingClosedSet pins the peak_routing policy vocabulary
// (RED-first): the field is a closed set — the empty default plus
// "deprioritize" and "off". A typo like "disable" or a case slip like "OFF"
// must refuse the load with a message naming the field and the allowed
// values; a silent no-op would leave an operator convinced their provider
// is peak-avoided when routing is in fact time-invariant.
func TestValidatePeakRoutingClosedSet(t *testing.T) {
	valid := []PeakWindow{{Start: "06:00", End: "10:00", WeekdaysOnly: true}}
	for _, bad := range []string{"disable", "OFF", " off", "skip"} {
		cfg := &Config{Providers: map[string]ProviderConfig{
			"p": {URL: "https://example.test/v4", AuthStyle: "bearer", PeakRouting: bad, PeakWindows: valid},
		}}
		errs := validateKeyLimits(cfg, nil)
		joined := strings.Join(errs, "; ")
		if !strings.Contains(joined, "peak_routing") {
			t.Errorf("peak_routing %q must be rejected with a message naming the field, got: %v", bad, errs)
		}
		if !strings.Contains(joined, "deprioritize") || !strings.Contains(joined, `"off"`) {
			t.Errorf("peak_routing %q rejection must list the allowed values, got: %v", bad, errs)
		}
	}
	for _, good := range []string{"", "deprioritize", "off"} {
		cfg := &Config{Providers: map[string]ProviderConfig{
			"p": {URL: "https://example.test/v4", AuthStyle: "bearer", PeakRouting: good, PeakWindows: valid},
		}}
		if errs := validateKeyLimits(cfg, nil); len(errs) != 0 {
			t.Errorf("peak_routing %q must pass, got: %v", good, errs)
		}
	}
}

// TestValidatePeakRoutingRequiresWindows pins the pairing rule (RED-first):
// a peak_routing policy without effective peak_windows can never trigger —
// that is a misconfiguration, not a default, so the load is refused. The
// built-in zai-coding-plan window satisfies the requirement through
// inheritance (applyBuiltInProviders is what Load runs before validation,
// and the SIGHUP reload path validates through the same entry point).
func TestValidatePeakRoutingRequiresWindows(t *testing.T) {
	cfg := &Config{Providers: map[string]ProviderConfig{
		"plain": {URL: "https://example.test/v4", AuthStyle: "bearer", PeakRouting: "off"},
	}}
	errs := validateKeyLimits(cfg, nil)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, "; "), "peak_routing") {
		t.Fatalf("peak_routing without effective windows must be rejected, got: %v", errs)
	}

	inherited := &Config{Providers: map[string]ProviderConfig{
		"zai-coding-plan": {PeakRouting: "deprioritize"},
	}}
	applyBuiltInProviders(inherited)
	if len(inherited.Providers["zai-coding-plan"].PeakWindows) == 0 {
		t.Fatal("zai-coding-plan must inherit a built-in peak window (the registry pins it)")
	}
	if errs := validateKeyLimits(inherited, nil); len(errs) != 0 {
		t.Fatalf("peak_routing on zai-coding-plan must pass via the inherited window, got: %v", errs)
	}
}
