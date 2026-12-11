package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPricingOverride_IsZero(t *testing.T) {
	tests := []struct {
		name string
		p    PricingOverride
		zero bool
	}{
		{
			name: "both zero",
			p:    PricingOverride{},
			zero: true,
		},
		{
			name: "input cost set",
			p:    PricingOverride{InputCostPer1M: 1.0},
			zero: false,
		},
		{
			name: "output cost set",
			p:    PricingOverride{OutputCostPer1M: 1.0},
			zero: false,
		},
		{
			name: "both set",
			p:    PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 0.5},
			zero: false,
		},
		{
			name: "peak-only is not zero",
			p:    PricingOverride{PeakInputCostPer1M: 0.3, PeakOutputCostPer1M: 1.2},
			zero: false,
		},
		{
			name: "cached-only is not zero",
			p:    PricingOverride{CachedInputCostPer1M: 0.1},
			zero: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.p.IsZero() != tt.zero {
				t.Errorf("IsZero() = %v, want %v", tt.p.IsZero(), tt.zero)
			}
		})
	}
}

func TestPricingOverride_Validate(t *testing.T) {
	tests := []struct {
		name    string
		p       PricingOverride
		wantErr bool
	}{
		{
			name:    "valid zero",
			p:       PricingOverride{},
			wantErr: false,
		},
		{
			name:    "valid positive",
			p:       PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 0.5},
			wantErr: false,
		},
		{
			name:    "negative input",
			p:       PricingOverride{InputCostPer1M: -1.0},
			wantErr: true,
		},
		{
			name:    "negative output",
			p:       PricingOverride{OutputCostPer1M: -1.0},
			wantErr: true,
		},
		{
			name:    "negative peak input",
			p:       PricingOverride{PeakInputCostPer1M: -0.1},
			wantErr: true,
		},
		{
			name:    "negative peak output",
			p:       PricingOverride{PeakOutputCostPer1M: -0.1},
			wantErr: true,
		},
		{
			name:    "negative cached input",
			p:       PricingOverride{CachedInputCostPer1M: -0.1},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestPricingOverride_HasPeak(t *testing.T) {
	tests := []struct {
		name string
		p    PricingOverride
		want bool
	}{
		{"flat", PricingOverride{InputCostPer1M: 1}, false},
		{"peak input", PricingOverride{PeakInputCostPer1M: 1}, true},
		{"peak output", PricingOverride{PeakOutputCostPer1M: 1}, true},
		{"cached only", PricingOverride{CachedInputCostPer1M: 1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.HasPeak(); got != tt.want {
				t.Errorf("HasPeak() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModelEntry_Validate(t *testing.T) {
	tests := []struct {
		name    string
		e       ModelEntry
		wantErr bool
	}{
		{
			name:    "valid minimal",
			e:       ModelEntry{Provider: "openai"},
			wantErr: false,
		},
		{
			name:    "valid with limits",
			e:       ModelEntry{Provider: "openai", MaxContext: 128000, MaxOutput: 4096},
			wantErr: false,
		},
		{
			name:    "valid with pricing",
			e:       ModelEntry{Provider: "openai", Pricing: PricingOverride{InputCostPer1M: 1.0}},
			wantErr: false,
		},
		{
			name:    "empty provider",
			e:       ModelEntry{},
			wantErr: true,
		},
		{
			name:    "negative max context",
			e:       ModelEntry{Provider: "openai", MaxContext: -1},
			wantErr: true,
		},
		{
			name:    "negative max output",
			e:       ModelEntry{Provider: "openai", MaxOutput: -1},
			wantErr: true,
		},
		{
			name:    "invalid pricing",
			e:       ModelEntry{Provider: "openai", Pricing: PricingOverride{InputCostPer1M: -1.0}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.e.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestModelThinkingConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		c       ModelThinkingConfig
		wantErr bool
	}{
		{
			name:    "valid zero",
			c:       ModelThinkingConfig{},
			wantErr: false,
		},
		{
			name:    "valid min only",
			c:       ModelThinkingConfig{Min: 1024},
			wantErr: false,
		},
		{
			name:    "valid max only",
			c:       ModelThinkingConfig{Max: 2048},
			wantErr: false,
		},
		{
			name:    "valid min less than max",
			c:       ModelThinkingConfig{Min: 1024, Max: 2048},
			wantErr: false,
		},
		{
			name:    "valid min equals max",
			c:       ModelThinkingConfig{Min: 1024, Max: 1024},
			wantErr: false,
		},
		{
			name:    "valid with zero allowed",
			c:       ModelThinkingConfig{Min: 1024, Max: 2048, ZeroAllowed: true},
			wantErr: false,
		},
		{
			name:    "valid with levels",
			c:       ModelThinkingConfig{Min: 1024, Max: 2048, Levels: []string{"low", "high"}},
			wantErr: false,
		},
		{
			name:    "valid dynamic allowed",
			c:       ModelThinkingConfig{Min: 1024, Max: 2048, DynamicAllowed: true},
			wantErr: false,
		},
		{
			name:    "invalid negative min",
			c:       ModelThinkingConfig{Min: -1},
			wantErr: true,
		},
		{
			name:    "invalid negative max",
			c:       ModelThinkingConfig{Max: -1},
			wantErr: true,
		},
		{
			name:    "invalid negative both",
			c:       ModelThinkingConfig{Min: -1, Max: -1},
			wantErr: true,
		},
		{
			name:    "invalid min greater than max",
			c:       ModelThinkingConfig{Min: 2048, Max: 1024},
			wantErr: true,
		},
		{
			name:    "invalid min greater than max with zero",
			c:       ModelThinkingConfig{Min: 2048, Max: 1024, ZeroAllowed: true},
			wantErr: true,
		},
		{
			name:    "invalid min greater than max with levels",
			c:       ModelThinkingConfig{Min: 2048, Max: 1024, Levels: []string{"low"}},
			wantErr: true,
		},
		{
			name:    "valid adaptive with max budget",
			c:       ModelThinkingConfig{Min: 1024, Max: 2048, Adaptive: true},
			wantErr: false,
		},
		{
			name:    "invalid adaptive without max budget",
			c:       ModelThinkingConfig{Min: 1024, Max: 0, Adaptive: true},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.c.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestAgentModel_CompileRegex_Valid(t *testing.T) {
	tests := []struct {
		name    string
		m       AgentModel
		wantErr bool
	}{
		{
			name: "no regex",
			m: AgentModel{
				Provider: "openai",
				Model:    "gpt-4",
			},
			wantErr: false,
		},
		{
			name: "valid provider regex",
			m: AgentModel{
				ProviderRgx: "openai|anthropic",
			},
			wantErr: false,
		},
		{
			name: "valid model regex",
			m: AgentModel{
				ModelRgx: "gpt-\\d+|claude-\\d+",
			},
			wantErr: false,
		},
		{
			name: "invalid provider regex",
			m: AgentModel{
				ProviderRgx: "[invalid",
			},
			wantErr: true,
		},
		{
			name: "invalid model regex",
			m: AgentModel{
				ModelRgx: "(",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.m.CompileRegex()
			if (err != nil) != tt.wantErr {
				t.Errorf("CompileRegex() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestAgentModel_CompileRegex_CompilesFields(t *testing.T) {
	m := AgentModel{
		ProviderRgx: "openai|anthropic",
		ModelRgx:    "gpt-\\d+|claude-\\d+",
	}

	err := m.CompileRegex()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if m.providerRE == nil {
		t.Error("expected providerRE to be compiled")
	}
	if m.modelRE == nil {
		t.Error("expected modelRE to be compiled")
	}
}

func TestAgentModel_MatchesCatalog(t *testing.T) {
	tests := []struct {
		name         string
		m            AgentModel
		provider     string
		model        string
		wantMatch    bool
		setupCompile bool
	}{
		{
			name: "exact match both",
			m: AgentModel{
				Provider: "openai",
				Model:    "gpt-4",
			},
			provider:  "openai",
			model:     "gpt-4",
			wantMatch: true,
		},
		{
			name: "exact provider, different model",
			m: AgentModel{
				Provider: "openai",
				Model:    "gpt-4",
			},
			provider:  "openai",
			model:     "gpt-3.5",
			wantMatch: false,
		},
		{
			name: "provider regex match",
			m: AgentModel{
				ProviderRgx: "openai|anthropic",
			},
			provider:     "openai",
			model:        "gpt-4",
			wantMatch:    true,
			setupCompile: true,
		},
		{
			name: "model regex match",
			m: AgentModel{
				ModelRgx: "gpt-\\d+",
			},
			provider:     "openai",
			model:        "gpt-4",
			wantMatch:    true,
			setupCompile: true,
		},
		{
			name: "both regex match",
			m: AgentModel{
				ProviderRgx: "openai|anthropic",
				ModelRgx:    "gpt-\\d+|claude-\\d+",
			},
			provider:     "anthropic",
			model:        "claude-3",
			wantMatch:    true,
			setupCompile: true,
		},
		{
			name: "provider regex no match",
			m: AgentModel{
				ProviderRgx: "openai",
			},
			provider:     "anthropic",
			model:        "claude-3",
			wantMatch:    false,
			setupCompile: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setupCompile {
				if err := tt.m.CompileRegex(); err != nil {
					t.Fatalf("failed to compile regex: %v", err)
				}
			}
			if got := tt.m.MatchesCatalog(tt.provider, tt.model); got != tt.wantMatch {
				t.Errorf("MatchesCatalog() = %v, want %v", got, tt.wantMatch)
			}
		})
	}
}

func TestAgentModel_IsDynamic(t *testing.T) {
	tests := []struct {
		name         string
		m            AgentModel
		wantDynamic  bool
		setupCompile bool
	}{
		{
			name:        "static",
			m:           AgentModel{Provider: "openai", Model: "gpt-4"},
			wantDynamic: false,
		},
		{
			name: "provider regex only",
			m: AgentModel{
				ProviderRgx: "openai|anthropic",
			},
			wantDynamic:  true,
			setupCompile: true,
		},
		{
			name: "model regex only",
			m: AgentModel{
				ModelRgx: "gpt-\\d+",
			},
			wantDynamic:  true,
			setupCompile: true,
		},
		{
			name: "both regex",
			m: AgentModel{
				ProviderRgx: "openai",
				ModelRgx:    "gpt-\\d+",
			},
			wantDynamic:  true,
			setupCompile: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setupCompile {
				if err := tt.m.CompileRegex(); err != nil {
					t.Fatalf("failed to compile regex: %v", err)
				}
			}
			if got := tt.m.IsDynamic(); got != tt.wantDynamic {
				t.Errorf("IsDynamic() = %v, want %v", got, tt.wantDynamic)
			}
		})
	}
}

func TestProviderEntry_ToProviderConfig(t *testing.T) {
	e := ProviderEntry{
		URL:       "https://api.openai.com/v1/chat/completions",
		AuthStyle: "bearer",
		ApiFormat: "openai",
		FormatURLs: map[string]string{
			"anthropic": "https://api.openai.com/v1/anthropic/messages",
		},
		Models: []ModelRef{
			{ID: "gpt-4", MaxContext: 128000, MaxOutput: 4096},
		},
	}

	cfg := e.ToProviderConfig()
	if cfg.URL != e.URL {
		t.Errorf("URL = %v, want %v", cfg.URL, e.URL)
	}
	if cfg.AuthStyle != e.AuthStyle {
		t.Errorf("AuthStyle = %v, want %v", cfg.AuthStyle, e.AuthStyle)
	}
	if cfg.ApiFormat != e.ApiFormat {
		t.Errorf("ApiFormat = %v, want %v", cfg.ApiFormat, e.ApiFormat)
	}
	if cfg.FormatURLs["anthropic"] != e.FormatURLs["anthropic"] {
		t.Errorf("FormatURLs mismatch")
	}
}

func TestAgentConfig_UnmarshalJSON_StringShorthand(t *testing.T) {
	data := `{
		"models": [
			"gpt-4o",
			"claude-sonnet-4-5"
		]
	}`

	var cfg AgentConfig
	err := cfg.UnmarshalJSON([]byte(data))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(cfg.Models))
	}

	if cfg.Models[0].Model != "gpt-4o" {
		t.Errorf("expected 'gpt-4o', got %s", cfg.Models[0].Model)
	}
	if cfg.Models[1].Model != "claude-sonnet-4-5" {
		t.Errorf("expected 'claude-sonnet-4-5', got %s", cfg.Models[1].Model)
	}
}

func TestAgentConfig_UnmarshalJSON_ObjectForm(t *testing.T) {
	data := `{
		"models": [
			{
				"provider": "openai",
				"model": "gpt-4",
				"max_context": 128000,
				"max_output": 4096
			}
		]
	}`

	var cfg AgentConfig
	err := cfg.UnmarshalJSON([]byte(data))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(cfg.Models))
	}

	m := cfg.Models[0]
	if m.Provider != "openai" {
		t.Errorf("expected 'openai', got %s", m.Provider)
	}
	if m.Model != "gpt-4" {
		t.Errorf("expected 'gpt-4', got %s", m.Model)
	}
	if m.MaxContext != 128000 {
		t.Errorf("expected 128000, got %d", m.MaxContext)
	}
}

func TestAgentConfig_UnmarshalJSON_UnknownModel(t *testing.T) {
	data := `{
		"models": ["unknown-model"]
	}`

	var cfg AgentConfig
	err := cfg.UnmarshalJSON([]byte(data))
	if err == nil {
		t.Error("expected error for unknown model")
	}
}

func TestAgentConfig_UnmarshalJSON_MixedForms(t *testing.T) {
	data := `{
		"models": [
			"gpt-4o",
			{
				"provider": "anthropic",
				"model": "claude-3-opus",
				"max_context": 200000
			}
		]
	}`

	var cfg AgentConfig
	err := cfg.UnmarshalJSON([]byte(data))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(cfg.Models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(cfg.Models))
	}

	if cfg.Models[0].Model != "gpt-4o" {
		t.Errorf("expected 'gpt-4o', got %s", cfg.Models[0].Model)
	}

	if cfg.Models[1].Provider != "anthropic" {
		t.Errorf("expected 'anthropic', got %s", cfg.Models[1].Provider)
	}
}

func TestProvider_AllowsModel(t *testing.T) {
	tests := []struct {
		name      string
		provider  *Provider
		modelID   string
		wantAllow bool
	}{
		{
			name: "empty allowed list allows all",
			provider: &Provider{
				AllowedModels: []string{},
			},
			modelID:   "any-model",
			wantAllow: true,
		},
		{
			name: "nil allowed list allows all",
			provider: &Provider{
				AllowedModels: nil,
			},
			modelID:   "any-model",
			wantAllow: true,
		},
		{
			name: "exact match",
			provider: &Provider{
				AllowedModels: []string{"gpt-4", "claude-3-opus"},
			},
			modelID:   "gpt-4",
			wantAllow: true,
		},
		{
			name: "exact match second item",
			provider: &Provider{
				AllowedModels: []string{"gpt-4", "claude-3-opus"},
			},
			modelID:   "claude-3-opus",
			wantAllow: true,
		},
		{
			name: "exact match not in list",
			provider: &Provider{
				AllowedModels: []string{"gpt-4", "claude-3-opus"},
			},
			modelID:   "gpt-3.5",
			wantAllow: false,
		},
		{
			name: "regex pattern match",
			provider: &Provider{
				AllowedModels: []string{"gpt-\\d+", "claude-.*"},
			},
			modelID:   "gpt-4",
			wantAllow: true,
		},
		{
			name: "regex pattern not match",
			provider: &Provider{
				AllowedModels: []string{"gpt-\\d+"},
			},
			modelID:   "claude-3-opus",
			wantAllow: false,
		},
		{
			name: "multiple regex patterns",
			provider: &Provider{
				AllowedModels: []string{"gpt-\\d+", "claude-.*-opus", "gemini-.*"},
			},
			modelID:   "claude-3-opus",
			wantAllow: true,
		},
		{
			name: "regex partial match",
			provider: &Provider{
				AllowedModels: []string{"gpt-\\d+"},
			},
			modelID:   "gpt-4-turbo",
			wantAllow: true,
		},
		{
			name: "regex with anchors",
			provider: &Provider{
				AllowedModels: []string{"^gpt-\\d+$"},
			},
			modelID:   "gpt-4-turbo",
			wantAllow: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			re, err := CompileAllowedModels(tt.provider.AllowedModels)
			if err != nil {
				t.Fatalf("CompileAllowedModels() error = %v", err)
			}
			tt.provider.allowedRE = re
			if got := tt.provider.AllowsModel(tt.modelID); got != tt.wantAllow {
				t.Errorf("Provider.AllowsModel() = %v, want %v", got, tt.wantAllow)
			}
		})
	}
}

func TestModelThinkingConfig_HasThinking(t *testing.T) {
	tests := []struct {
		name string
		cfg  ModelThinkingConfig
		want bool
	}{
		{"zero value", ModelThinkingConfig{}, false},
		{"min only", ModelThinkingConfig{Min: 1024}, true},
		{"max only", ModelThinkingConfig{Max: 128000}, true},
		{"levels only", ModelThinkingConfig{Levels: []string{"low", "high"}}, true},
		{"min and max", ModelThinkingConfig{Min: 1024, Max: 128000}, true},
		{"zero allowed only", ModelThinkingConfig{ZeroAllowed: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.HasThinking(); got != tt.want {
				t.Errorf("ModelThinkingConfig.HasThinking() = %v, want %v (cfg: %+v)", got, tt.want, tt.cfg)
			}
		})
	}
}

func TestProviderEntry_ToProviderConfig_RateLimitDefaults(t *testing.T) {
	e := ProviderEntry{
		URL:             "https://example.com",
		AuthStyle:       "bearer",
		RatelimitMaxRPM: PtrTo(0),
		RatelimitMaxTPM: PtrTo(5000),
	}
	cfg := e.ToProviderConfig()
	if cfg.RatelimitMaxRPM == nil || *cfg.RatelimitMaxRPM != 0 {
		t.Errorf("RatelimitMaxRPM = %v, want 0", cfg.RatelimitMaxRPM)
	}
	if cfg.RatelimitMaxTPM == nil || *cfg.RatelimitMaxTPM != 5000 {
		t.Errorf("RatelimitMaxTPM = %v, want 5000", cfg.RatelimitMaxTPM)
	}

	nilEntry := ProviderEntry{URL: "https://example.com"}
	nilCfg := nilEntry.ToProviderConfig()
	if nilCfg.RatelimitMaxRPM != nil || nilCfg.RatelimitMaxTPM != nil {
		t.Error("expected nil rate-limit pointers for entry without defaults")
	}
}

func TestPricingOverride_JSONRoundTrip(t *testing.T) {
	in := PricingOverride{
		InputCostPer1M:       0.15,
		OutputCostPer1M:      0.60,
		PeakInputCostPer1M:   0.30,
		PeakOutputCostPer1M:  1.20,
		CachedInputCostPer1M: 0.05,
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"peak_input_cost_per_1m", "peak_output_cost_per_1m", "cached_input_cost_per_1m"} {
		if !strings.Contains(string(b), key) {
			t.Errorf("JSON missing %q: %s", key, b)
		}
	}
	var out PricingOverride
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Errorf("round trip = %+v, want %+v", out, in)
	}

	// Zero-valued optional fields must be omitted.
	b0, _ := json.Marshal(PricingOverride{InputCostPer1M: 1})
	for _, key := range []string{"peak_input_cost_per_1m", "peak_output_cost_per_1m", "cached_input_cost_per_1m"} {
		if strings.Contains(string(b0), key) {
			t.Errorf("zero optional field %q should be omitted: %s", key, b0)
		}
	}
	if !strings.Contains(string(b0), "input_cost_per_1m") {
		t.Errorf("baseline fields must always be emitted: %s", b0)
	}
}

func TestPricingOverride_HasStandardRate(t *testing.T) {
	tests := []struct {
		name string
		p    PricingOverride
		want bool
	}{
		{"flat input", PricingOverride{InputCostPer1M: 1}, true},
		{"flat output", PricingOverride{OutputCostPer1M: 1}, true},
		{"peak only", PricingOverride{PeakInputCostPer1M: 1}, false},
		{"cached only", PricingOverride{CachedInputCostPer1M: 1}, false},
		{"empty", PricingOverride{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.HasStandardRate(); got != tt.want {
				t.Errorf("HasStandardRate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPricingOverride_IsZero1hOnly(t *testing.T) {
	// A 1h-only override must survive the IsZero gate (47a3eff0): before
	// the extension it silently vanished through pricingEntryFromOverride.
	p := PricingOverride{CacheWrite1hCostPer1M: 6.0}
	if p.IsZero() {
		t.Fatal("a 1h-only override must not be zero")
	}
	if !(PricingOverride{}.IsZero()) {
		t.Fatal("the empty override must stay zero")
	}
}
