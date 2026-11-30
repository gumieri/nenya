package config

import (
	"strings"
	"testing"
)

// NENYA-365 pins: the request-frame field policy validation — closed
// mode vocabulary, allow∩deny conflict rejected, and the two fields
// every dispatch requires (model, messages) protected from denial.
func TestValidateRequestFrameConfig(t *testing.T) {
	tests := []struct {
		name    string
		frame   *RequestFrameConfig
		wantErr string
	}{
		{"nil section", nil, ""},
		{"audit default", &RequestFrameConfig{}, ""},
		{"bad mode", &RequestFrameConfig{Mode: "delete"}, `governance.request_frame.mode: invalid value "delete"`},
		{"allow∩deny", &RequestFrameConfig{Allow: []string{"x"}, Deny: []string{"x"}}, `field "x" is both allowed and denied`},
		{"deny model", &RequestFrameConfig{Deny: []string{"model"}}, `"model" cannot be denied`},
		{"deny messages", &RequestFrameConfig{Deny: []string{"messages"}}, `"messages" cannot be denied`},
		{"valid strip", &RequestFrameConfig{Mode: "strip", Allow: []string{"a"}, Deny: []string{"metadata"}}, ""},
		{"valid block", &RequestFrameConfig{Mode: "block"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Governance: GovernanceConfig{RequestFrame: tt.frame}}
			errs := validateRequestFrameConfig(cfg)
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			found := false
			for _, e := range errs {
				if strings.Contains(e, tt.wantErr) {
					found = true
				}
			}
			if !found {
				t.Fatalf("errs = %v, want one containing %q", errs, tt.wantErr)
			}
		})
	}
}
