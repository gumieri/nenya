package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/routing"
)

// reasoningHeaderWaitGateway builds a gateway with the given providers and
// governance knobs and installs a catalog carrying one reasoning-capable and
// one plain model on the "gemini" provider.
func reasoningHeaderWaitGateway(t *testing.T, mutate func(*config.Config)) *NenyaGateway {
	t.Helper()
	cfg := config.Config{
		Server: config.ServerConfig{
			ListenAddr:   ":0",
			MaxBodyBytes: 10 * 1024 * 1024,
			UserAgent:    "Nenya-Test/1.0",
		},
		Governance: config.GovernanceConfig{
			RatelimitMaxRPM: config.PtrTo(1000),
			RatelimitMaxTPM: config.PtrTo(100000),
		},
		Bouncer: config.BouncerConfig{
			Enabled:        config.PtrTo(false),
			RedactionLabel: "[REDACTED]",
			FailOpen:       config.PtrTo(true),
		},
		PrefixCache:   config.PrefixCacheConfig{Enabled: false},
		Window:        config.WindowConfig{Enabled: false},
		ResponseCache: config.ResponseCacheConfig{Enabled: config.PtrTo(false)},
		Compaction:    config.CompactionConfig{Enabled: config.PtrTo(false)},
		MCPServers:    map[string]config.MCPServerConfig{},
		Agents:        map[string]config.AgentConfig{},
		Providers:     map[string]config.ProviderConfig{},
	}
	cfg.Providers["gemini"] = config.ProviderConfig{
		URL:       "https://gemini.example.invalid/v1/chat/completions",
		AuthStyle: "bearer",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	gw := New(context.Background(), cfg, &config.SecretsConfig{
		ClientToken:  "test-token",
		ProviderKeys: map[string]string{"gemini": "test-key"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	cat := discovery.NewModelCatalog()
	cat.Add(discovery.DiscoveredModel{ID: "deepseek-reasoner", Provider: "gemini", Metadata: &discovery.ModelMetadata{SupportsReasoning: true}})
	cat.Add(discovery.DiscoveredModel{ID: "text-plain", Provider: "gemini", Metadata: &discovery.ModelMetadata{}})
	gw.ModelCatalog = cat
	return gw
}

func transportOf(t *testing.T, c *http.Client) *http.Transport {
	t.Helper()
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("client transport is %T, want *http.Transport", c.Transport)
	}
	return tr
}

// setRegistryModel installs a static-registry entry for the test and
// restores whatever was there before (save/restore: a plausible key could
// later ship built-in, and an unconditional delete would silently strip the
// production entry for the rest of the package run).
func setRegistryModel(t *testing.T, name string, entry config.ModelEntry) {
	t.Helper()
	prev, existed := config.ModelRegistry[name]
	config.ModelRegistry[name] = entry
	t.Cleanup(func() {
		if existed {
			config.ModelRegistry[name] = prev
		} else {
			delete(config.ModelRegistry, name)
		}
	})
}

// TestClientForTarget_ReasoningHeaderWaitPins pins the reasoning-class
// header-wait headroom (Gateway Hardening II / opencode #67243 analog):
// reasoning-capable models legitimately sit silent for minutes before the
// first response byte, so their dispatches ride a transport whose
// ResponseHeaderTimeout carries the reasoning-class default (600s) instead of
// the fleet's 30s. Non-reasoning models keep the fleet default, an explicit
// per-provider override always wins, and disabling the knob restores the
// fleet client. The post-header stream budget is unaffected either way
// (streaming contexts are unbounded; NENYA-155 stall deadlines are
// client-side).
func TestClientForTarget_ReasoningHeaderWaitPins(t *testing.T) {
	t.Run("reasoning model gets the reasoning-class header wait", func(t *testing.T) {
		gw := reasoningHeaderWaitGateway(t, nil)
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "deepseek-reasoner"})
		if client == gw.Client {
			t.Fatal("reasoning target resolved to the fleet client, want the reasoning-class client")
		}
		if got := transportOf(t, client).ResponseHeaderTimeout; got != 600*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want 600s (reasoning-class default)", got)
		}
	})

	t.Run("catalog-decisive non-reasoning model keeps the fleet default", func(t *testing.T) {
		// gpt-4o-class IDs carry CapReasoning upstream-wide (the ID rule),
		// but explicit catalog metadata is decisive: gpt-4o-mini with
		// SupportsReasoning=false must ride the fleet client even though its
		// ID rule says reasoning. Disable the catalog branch and this pin
		// fails (the ID rule would select ReasoningClient).
		gw := reasoningHeaderWaitGateway(t, nil)
		gw.ModelCatalog.Add(discovery.DiscoveredModel{ID: "gpt-4o-mini", Provider: "gemini", Metadata: &discovery.ModelMetadata{}})
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "gpt-4o-mini"})
		if client != gw.Client {
			t.Fatal("catalog metadata (SupportsReasoning=false) did not override the ID rule")
		}
		if got := transportOf(t, client).ResponseHeaderTimeout; got != config.DefaultResponseHeaderTimeoutSeconds*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want the fleet default %ds", got, config.DefaultResponseHeaderTimeoutSeconds)
		}
	})

	t.Run("explicit per-provider override wins over the class default", func(t *testing.T) {
		gw := reasoningHeaderWaitGateway(t, func(cfg *config.Config) {
			p := cfg.Providers["gemini"]
			p.ResponseHeaderTimeoutSeconds = 45
			cfg.Providers["gemini"] = p
		})
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "deepseek-reasoner"})
		if got := transportOf(t, client).ResponseHeaderTimeout; got != 45*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want the explicit 45s override", got)
		}
	})

	t.Run("knob disabled restores the fleet client", func(t *testing.T) {
		gw := reasoningHeaderWaitGateway(t, func(cfg *config.Config) {
			cfg.Governance.ReasoningHeaderWaitSeconds = config.PtrTo(0)
		})
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "deepseek-reasoner"})
		if client != gw.Client {
			t.Fatal("reasoning_header_wait_seconds=0 must disable the headroom (fleet client)")
		}
	})

	t.Run("static registry thinking fallback", func(t *testing.T) {
		setRegistryModel(t, "registry-thinking-model", config.ModelEntry{
			Thinking: config.ModelThinkingConfig{Levels: []string{"low", "high"}},
		})

		gw := reasoningHeaderWaitGateway(t, nil)
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "registry-thinking-model"})
		if client == gw.Client {
			t.Fatal("static-registry thinking model did not resolve to the reasoning-class client")
		}
	})

	t.Run("unknown model keeps the fleet default", func(t *testing.T) {
		gw := reasoningHeaderWaitGateway(t, nil)
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "totally-unknown-model"})
		if client != gw.Client {
			t.Fatal("unknown model must keep the fleet client (no capability signal)")
		}
	})

	t.Run("explicit per-provider timeout_seconds fallback wins over the class default", func(t *testing.T) {
		gw := reasoningHeaderWaitGateway(t, func(cfg *config.Config) {
			p := cfg.Providers["gemini"]
			p.TimeoutSeconds = 120
			cfg.Providers["gemini"] = p
		})
		// timeout_seconds is an existing documented fallback for the header
		// wait (EffectiveResponseHeaderTimeout): an operator who set it gets
		// a dedicated client whose transport carries 120s.
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "deepseek-reasoner"})
		if client == gw.Client {
			t.Fatal("provider with timeout_seconds must have a dedicated client")
		}
		if got := transportOf(t, client).ResponseHeaderTimeout; got != 120*time.Second {
			t.Errorf("ResponseHeaderTimeout = %v, want the timeout_seconds fallback 120s", got)
		}
	})

	t.Run("mixed-case model spelling folds to the registry thinking signal", func(t *testing.T) {
		// The resolver case-folds non-opaque IDs (NENYA-146) BEFORE the
		// registry lookup: "Registry-Thinking-Model" must hit the registry
		// entry registered under the folded key. This pin only detects the
		// fold when the ID matches NO InferCapabilities rule (the single
		// ModelSegments segment matches no rule prefix) — with the fold
		// removed the registry lookup misses and the target falls back to
		// the fleet client.
		const key = "registry-thinking-model"
		setRegistryModel(t, key, config.ModelEntry{
			Thinking: config.ModelThinkingConfig{Levels: []string{"low", "high"}},
		})

		gw := reasoningHeaderWaitGateway(t, nil)
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "Registry-Thinking-Model"})
		if client == gw.Client {
			t.Fatal("case-folded registry thinking model resolved to the fleet client")
		}
	})

	t.Run("catalog hit with nil metadata falls through to the ID rules", func(t *testing.T) {
		// A catalog entry WITHOUT metadata must not end the cascade:
		// deepseek-v4-class IDs match InferCapabilities rules.
		gw := reasoningHeaderWaitGateway(t, nil)
		gw.ModelCatalog.Add(discovery.DiscoveredModel{ID: "deepseek-v4.1-flash", Provider: "gemini"})
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "gemini", Model: "deepseek-v4.1-flash"})
		if client == gw.Client {
			t.Fatal("ID-rule reasoning model with metadata-less catalog entry resolved to the fleet client")
		}
	})

	t.Run("ollama-format providers are outside the knob", func(t *testing.T) {
		// Ollama dispatches via OllamaClient (its own header wait from
		// timeout_seconds); the reasoning headroom does not apply there.
		gw := reasoningHeaderWaitGateway(t, func(cfg *config.Config) {
			cfg.Providers["local-ollama"] = config.ProviderConfig{
				URL:       "http://127.0.0.1:11434",
				ApiFormat: "ollama",
				AuthStyle: "none",
			}
		})
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "local-ollama", Model: "deepseek-r1"})
		if client != gw.OllamaClient {
			t.Fatalf("ollama-format target resolved to %p, want the ollama client", client)
		}
		if got := transportOf(t, client).ResponseHeaderTimeout; got != config.DefaultResponseHeaderTimeoutSeconds*time.Second {
			t.Errorf("ollama header wait = %v, want the fleet default %ds (knob exclusion)", got, config.DefaultResponseHeaderTimeoutSeconds)
		}
	})

	t.Run("zero-value gateway is nil-safe and keeps fleet behavior", func(t *testing.T) {
		// Load-bearing for struct-literal fixture gateways (files_test.go and
		// friends): nil ReasoningClient / ModelCatalog / ProviderClients /
		// Providers must not panic and must keep the old ClientFor behavior
		// (return g.Client, which is nil on a zero-value gateway). Exercise
		// the nil-catalog guard in reasoningCapable directly — ClientForTarget
		// alone short-circuits on the nil ReasoningClient before reaching it.
		var gw NenyaGateway
		if gw.reasoningCapable("deepseek-reasoner") {
			t.Fatal("zero-value gateway classified a model as reasoning-capable")
		}
		client := gw.ClientForTarget(routing.UpstreamTarget{Provider: "any", Model: "deepseek-reasoner"})
		if client != gw.Client {
			t.Fatal("zero-value gateway changed ClientFor behavior")
		}
		gw.EvictIdleConnections("any") // must not panic
	})
}

// TestClientForModel pins the (provider, model) convenience resolver used by
// dispatch sites that carry no UpstreamTarget (engine round-trips, responses
// dispatch): same selection rules as ClientForTarget.
func TestClientForModel(t *testing.T) {
	gw := reasoningHeaderWaitGateway(t, nil)
	reasoning := gw.ClientForModel("gemini", "deepseek-reasoner")
	if reasoning == gw.Client {
		t.Fatal("reasoning model resolved to the fleet client")
	}
	plain := gw.ClientForModel("gemini", "text-plain")
	if plain != gw.Client {
		t.Fatal("non-reasoning model resolved away from the fleet client")
	}
	if unknown := gw.ClientForModel("no-such-provider", "gpt-4o-mini"); unknown == nil {
		t.Fatal("ClientForModel returned nil for an unknown provider (must fall back like ClientFor)")
	}
}
