package config

import "testing"

// TestValidateMCPDigestConfig pins the load-time validation of the
// tool-integrity config (NENYA-487): a digest must be 64-char lowercase
// hex under a non-empty tool name, and digest_action is a closed set —
// an operator typo must fail the load, not silently fall back to "drop"
// when "drop_all" was meant.
func TestValidateMCPDigestConfig(t *testing.T) {
	valid := "a71b50e0f6d94d0e42c02c9e8a02593ea71b50e0f6d94d0e42c02c9e8a02593e"
	base := func() *Config {
		return &Config{
			MCPServers: map[string]MCPServerConfig{
				"docs": {
					URL:          "https://mcp.example.com/mcp",
					ToolDigests:  map[string]string{"read": valid},
					DigestAction: "drop",
				},
			},
		}
	}
	hasServerErr := func(errs []string) bool {
		for _, e := range errs {
			if len(e) >= len("mcp_servers.docs") && e[:len("mcp_servers.docs")] == "mcp_servers.docs" {
				return true
			}
		}
		return false
	}

	if errs := validateMCPToolSurfaces(base()); len(errs) != 0 {
		t.Fatalf("a valid digest config must validate clean, got %v", errs)
	}

	cases := []struct {
		name   string
		mutate func(*MCPServerConfig)
	}{
		{"short digest", func(s *MCPServerConfig) { s.ToolDigests["read"] = "abc123" }},
		{"uppercase digest", func(s *MCPServerConfig) {
			s.ToolDigests["read"] = "A71B50E0F6D94D0E42C02C9E8A02593EA71B50E0F6D94D0E42C02C9E8A02593E"
		}},
		{"non-hex digest", func(s *MCPServerConfig) {
			s.ToolDigests["read"] = "zz1b50e0f6d94d0e42c02c9e8a02593e1a71b50e0f6d94d0e42c02c9e8a02593e"
		}},
		{"empty tool name", func(s *MCPServerConfig) {
			delete(s.ToolDigests, "read")
			s.ToolDigests[""] = valid
		}},
		{"unknown action", func(s *MCPServerConfig) { s.DigestAction = "warn" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			server := cfg.MCPServers["docs"]
			tc.mutate(&server)
			cfg.MCPServers["docs"] = server
			if !hasServerErr(validateMCPToolSurfaces(cfg)) {
				t.Fatalf("the invalid %s must be rejected", tc.name)
			}
		})
	}

	// An empty action (the default spelling) and no digests at all stay
	// valid — the mechanism is opt-in.
	cfg := base()
	server := cfg.MCPServers["docs"]
	server.DigestAction = ""
	server.ToolDigests = nil
	cfg.MCPServers["docs"] = server
	if errs := validateMCPToolSurfaces(cfg); len(errs) != 0 {
		t.Fatalf("the empty-action/no-digests default must validate clean, got %v", errs)
	}
}
