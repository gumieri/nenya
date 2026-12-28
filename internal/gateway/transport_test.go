package gateway

import (
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/testutil"
)

// TestProviderNetworkPolicyResolution verifies provider-over-global
// resolution of the NENYA-137 network settings.
func TestProviderNetworkPolicyResolution(t *testing.T) {
	ca := testutil.TestCABundle(t)
	network := &config.NetworkConfig{CABundle: ca, ProxyURL: "http://egress:3128"}

	t.Run("provider inherits globals", func(t *testing.T) {
		p := &config.Provider{}
		got := providerNetworkPolicy(p, network)
		if got.caBundlePath != ca || got.proxyURL != "http://egress:3128" {
			t.Fatalf("got %+v, want globals from %+v", got, network)
		}
	})
	t.Run("provider overrides win", func(t *testing.T) {
		p := &config.Provider{CABundle: ca, ProxyURL: "socks5://private:1080"}
		got := providerNetworkPolicy(p, network)
		if got.proxyURL != "socks5://private:1080" {
			t.Fatalf("provider proxy override lost: %+v", got)
		}
	})
	t.Run("empty network yields environment policy", func(t *testing.T) {
		got := providerNetworkPolicy(&config.Provider{}, nil)
		if got != (networkPolicy{}) {
			t.Fatalf("expected zero policy, got %+v", got)
		}
	})
	t.Run("ollama never inherits the global proxy", func(t *testing.T) {
		p := &config.Provider{CABundle: ca}
		got := providerEffectivePolicy("ollama", p, network)
		if got.proxyURL != "" {
			t.Fatalf("ollama must not inherit the fleet proxy, got %q", got.proxyURL)
		}
		if got.caBundlePath != ca {
			t.Errorf("ollama explicit ca_bundle override expected, got %q", got.caBundlePath)
		}
	})
}

// TestApplyNetworkPolicy verifies the transport mutations: TLS floor, CA
// pool from the bundle, and the explicit proxy function.
func TestApplyNetworkPolicy(t *testing.T) {
	ca := testutil.TestCABundle(t)
	global, err := globalNetworkPolicy(&config.NetworkConfig{CABundle: ca, ProxyURL: "http://egress:3128"})
	if err != nil {
		t.Fatalf("globalNetworkPolicy: %v", err)
	}
	tr := &http.Transport{}
	global.apply(tr)
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != netutil.MinTLSVersion {
		t.Fatalf("TLS floor not applied: %#v", tr.TLSClientConfig)
	}
	if tr.TLSClientConfig.RootCAs == nil {
		t.Fatal("CA pool not applied")
	}
	if tr.Proxy == nil {
		t.Fatal("proxy func not applied")
	}

	t.Run("invalid bundle errors at load", func(t *testing.T) {
		if _, err := globalNetworkPolicy(&config.NetworkConfig{CABundle: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
			t.Fatal("expected error for missing bundle")
		}
	})
	t.Run("invalid proxy is caught by startup validation, not load", func(t *testing.T) {
		// Proxy scheme validation lives in config.ValidateNetworkPolicy;
		// globalNetworkPolicy degrades to direct egress for direct-built
		// configs (apply ignores the invalid URL).
		global, err := globalNetworkPolicy(&config.NetworkConfig{ProxyURL: "gopher://egress"})
		if err != nil {
			t.Fatalf("unexpected load error: %v", err)
		}
		tr := &http.Transport{}
		global.apply(tr)
		if tr.Proxy != nil {
			t.Error("invalid proxy URL must not be applied")
		}
	})
}

// TestBuildProviderClientsNetworkPolicy verifies that a provider with a
// custom CA bundle gets a dedicated client even when its timeouts match the
// fleet defaults, and that its transport carries the CA pool.
func TestBuildProviderClientsNetworkPolicy(t *testing.T) {
	ca := testutil.TestCABundle(t)
	base := newUpstreamTransport(time.Second)
	providers := map[string]*config.Provider{
		"custom-ca": {Name: "custom-ca", CABundle: ca},
		"vanilla":   {Name: "vanilla"},
	}
	clients := buildProviderClients(base, providers, networkPolicy{}, nil, slog.Default())
	if _, ok := clients["custom-ca"]; !ok {
		t.Fatal("expected a dedicated client for the provider with a CA bundle")
	}
	if _, ok := clients["vanilla"]; ok {
		t.Fatal("vanilla provider must reuse the base transport (no dedicated client)")
	}
	caClient := clients["custom-ca"]
	tr, ok := caClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", caClient.Transport)
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Fatal("dedicated client transport missing the CA pool")
	}
}

// TestBuildProviderClientsInvalidPolicy verifies the skip-and-log path: a
// provider whose CA bundle cannot load loses its dedicated client (falls
// back to the base transport) instead of failing the whole build.
func TestBuildProviderClientsInvalidPolicy(t *testing.T) {
	base := newUpstreamTransport(time.Second)
	providers := map[string]*config.Provider{
		"broken":  {Name: "broken", CABundle: filepath.Join(t.TempDir(), "missing.pem")},
		"timeout": {Name: "timeout", IdleConnTimeoutSeconds: 5},
	}
	clients := buildProviderClients(base, providers, networkPolicy{}, nil, slog.Default())
	if _, ok := clients["broken"]; ok {
		t.Error("provider with invalid CA bundle must not get a dedicated client")
	}
	if _, ok := clients["timeout"]; !ok {
		t.Error("unrelated timeout-differentiated provider must keep its dedicated client")
	}
}

// TestBuildProviderClientsH2LivenessAndPoolFloor pins the explicit H2
// liveness config + idle-connection pool floor (issue 754306f6): an
// H2-only override must yield a dedicated client (the differentiation
// condition must treat the new knobs as overrides) whose transport carries
// the HTTP2Config, and the pool floor must land on the clone. RED
// behavioral: the knobs were ignored pre-fix (H2-only providers produced
// no dedicated client; the floor stayed at the base's value).
func TestBuildProviderClientsH2LivenessAndPoolFloor(t *testing.T) {
	base := newUpstreamTransport(time.Second)
	providers := map[string]*config.Provider{
		"h2-only": {Name: "h2-only", H2PingTimeoutSeconds: 30},
		"floor":   {Name: "floor", MaxIdleConnsPerHost: 64},
	}
	clients := buildProviderClients(base, providers, networkPolicy{}, nil, slog.Default())
	h2, ok := clients["h2-only"]
	if !ok {
		t.Fatal("H2-only override must yield a dedicated client")
	}
	tr, ok := h2.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", h2.Transport)
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != 30*time.Second {
		t.Fatalf("dedicated transport missing H2 liveness config: %+v", tr.HTTP2)
	}
	floor, ok := clients["floor"]
	if !ok {
		t.Fatal("pool-floor override must yield a dedicated client")
	}
	ftr, ok := floor.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", floor.Transport)
	}
	if ftr.MaxIdleConnsPerHost != 64 {
		t.Fatalf("pool floor not applied on the clone: %d, want 64", ftr.MaxIdleConnsPerHost)
	}
	if base.MaxIdleConnsPerHost != config.DefaultMaxIdleConnsPerHost {
		t.Fatalf("base transport floor drifted: %d, want %d", base.MaxIdleConnsPerHost, config.DefaultMaxIdleConnsPerHost)
	}
}

// TestBuildProviderClientsHTTPVersionPin pins the NENYA-493 protocol pin:
// an "http1" provider earns a dedicated transport with the HTTP/2 attempt
// disabled and the TLS ALPN h2 bundle removed; an "auto" provider keeps the
// fleet behavior (shares the base transport, HTTP/2 attempted); the base is
// never mutated.
func TestBuildProviderClientsHTTPVersionPin(t *testing.T) {
	base := newUpstreamTransport(time.Second)
	// Production builds the fleet base through ApplyTransportSecurity
	// (TLS floor + the HTTP/2 attempt) — the pin must hold on THAT base:
	// Clone() fires the h2 auto-configure only on a configured transport,
	// and that configure is what mutates the base's NextProtos before the
	// deep copy (review r1 repro).
	netutil.ApplyTransportSecurity(base)
	providers := map[string]*config.Provider{
		"h1-only": {Name: "h1-only", HTTPVersion: config.HTTPVersionHTTP1},
		"auto":    {Name: "auto", HTTPVersion: config.HTTPVersionAuto},
	}
	clients := buildProviderClients(base, providers, networkPolicy{}, nil, slog.Default())
	// The base fixture may or may not carry the h2 attempt itself; what the
	// pin owns is that building never mutates the base.
	baseH2Before := base.ForceAttemptHTTP2

	h1, ok := clients["h1-only"]
	if !ok {
		t.Fatal("http1 pin must yield a dedicated client")
	}
	tr, ok := h1.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", h1.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("http1 pin must disable the HTTP/2 attempt")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("http1 pin must install an empty TLSNextProto map, got %#v", tr.TLSNextProto)
	}
	// The ALPN offer must not advertise h2: base.Clone() fires the base's
	// h2 auto-configure BEFORE deep-copying TLSClientConfig, so an unfixed
	// pin inherits NextProtos ["h2","http/1.1"] — an h2-capable server then
	// negotiates h2 and the HTTP/1.1-only transport breaks on every
	// request (review r1 repro). Strip, with a FRESH slice: tls.Config.
	// Clone copies NextProtos by slice header, so an in-place filter would
	// corrupt the base's ALPN list.
	for _, proto := range tr.TLSClientConfig.NextProtos {
		if proto == "h2" {
			t.Fatalf("http1 clone must not offer h2 over ALPN, got %v", tr.TLSClientConfig.NextProtos)
		}
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion < netutil.MinTLSVersion {
		t.Fatalf("http1 clone lost the TLS floor: %+v", tr.TLSClientConfig)
	}
	if _, shared := clients["auto"]; shared {
		t.Fatal("an auto provider with fleet-default knobs must share the base transport")
	}
	if base.ForceAttemptHTTP2 != baseH2Before {
		t.Fatal("base transport HTTP/2 attempt must be untouched")
	}
	// The ALPN strip must allocate a fresh slice: an in-place filter over
	// the clone's NextProtos writes through the shared backing array and
	// corrupts the fleet base's offer (review r1 [H] hazard).
	baseHasH2 := false
	for _, proto := range base.TLSClientConfig.NextProtos {
		if proto == "h2" {
			baseHasH2 = true
		}
	}
	if baseH2Before && !baseHasH2 {
		t.Fatalf("base ALPN offer corrupted by the clone's pin: %v", base.TLSClientConfig.NextProtos)
	}
}
