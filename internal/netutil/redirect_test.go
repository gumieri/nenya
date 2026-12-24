package netutil

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Table-driven pins for the origin policy extracted in NENYA-475: the
// MCP transports and the OAuth surface both enforce these semantics, so
// each branch carries a direct test (review round 1, finding 2).
func TestSameOriginSecure(t *testing.T) {
	mustURL := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parsing %q: %v", raw, err)
		}
		return u
	}
	cases := []struct {
		name    string
		base    string
		target  string
		wantErr string // empty = allowed
	}{
		{"same host and scheme", "https://mcp.example.com/sse", "https://mcp.example.com/token", ""},
		{"host case-insensitive", "https://MCP.example.com", "https://mcp.example.com/x", ""},
		{"http base to https target allowed (upgrade)", "http://mcp.example.com", "https://mcp.example.com/x", ""},
		{"https base to http target refused (downgrade)", "https://mcp.example.com", "http://mcp.example.com/x", "plaintext http refused"},
		{"cross host refused", "https://mcp.example.com", "https://evil.example.net/x", "different origin (evil.example.net) refused"},
		{"different port refused", "https://mcp.example.com", "https://mcp.example.com:8443/x", "different origin (mcp.example.com:8443) refused"},
		{"default port asymmetry refused (fail closed)", "https://mcp.example.com", "https://mcp.example.com:443/x", "different origin (mcp.example.com:443) refused"},
		{"empty target host refused", "https://mcp.example.com", "not-a-url", "unparseable origin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := SameOriginSecure(mustURL(tc.base), mustURL(tc.target))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("SameOriginSecure(%q, %q) = %v; want allowed", tc.base, tc.target, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("SameOriginSecure(%q, %q) = nil; want %q", tc.base, tc.target, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("SameOriginSecure(%q, %q) = %q; want it to contain %q", tc.base, tc.target, err, tc.wantErr)
			}
			// The error text must stay prefix-free: callers wrap with their
			// own context (a double "origin policy: origin policy:" prefix
			// was a review round 1 finding on the OAuth surface).
			if strings.HasPrefix(err.Error(), "origin policy:") {
				t.Fatalf("SameOriginSecure error must not self-prefix, got %q", err)
			}
		})
	}
}

func TestSameOriginSecureNilInputs(t *testing.T) {
	if err := SameOriginSecure(nil, &url.URL{Host: "x"}); err == nil {
		t.Fatal("nil base must be refused")
	}
	if err := SameOriginSecure(&url.URL{Scheme: "https", Host: "x"}, nil); err == nil {
		t.Fatal("nil target must be refused")
	}
	if err := SameOriginSecure(&url.URL{Scheme: "https"}, &url.URL{Scheme: "https", Host: "x"}); err == nil {
		t.Fatal("empty base host must be refused")
	}
}

func TestOriginRedirectPolicy(t *testing.T) {
	t.Run("unparseable base refuses everything", func(t *testing.T) {
		policy := OriginRedirectPolicy("://not-a-url")
		req, _ := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
		err := policy(req, nil)
		if err == nil {
			t.Fatal("an unparseable origin must refuse every redirect")
		}
	})
	t.Run("same-host redirect allowed", func(t *testing.T) {
		policy := OriginRedirectPolicy("https://mcp.example.com/sse")
		req, _ := http.NewRequest(http.MethodGet, "https://mcp.example.com/token", nil)
		if err := policy(req, nil); err != nil {
			t.Fatalf("same-host redirect must be allowed: %v", err)
		}
	})
	t.Run("hop cap", func(t *testing.T) {
		policy := OriginRedirectPolicy("https://mcp.example.com/sse")
		req, _ := http.NewRequest(http.MethodGet, "https://mcp.example.com/token", nil)
		via := make([]*http.Request, DefaultMaxRedirects)
		err := policy(req, via)
		if err == nil || !strings.Contains(err.Error(), "stopped after") {
			t.Fatalf("cap must refuse with the stopped-after message, got %v", err)
		}
	})
}

// The two exported helpers must stay composable: the policy's refusals
// are SameOriginSecure's verdicts (minus the redirect-cap branch).
func TestOriginRedirectPolicyUsesSameOriginSecure(t *testing.T) {
	policy := OriginRedirectPolicy("https://mcp.example.com")
	req, _ := http.NewRequest(http.MethodGet, "https://other.example.net/x", nil)
	err := policy(req, nil)
	if err == nil {
		t.Fatal("cross-origin redirect must be refused")
	}
	var expected *url.Error
	if errors.As(err, &expected) {
		t.Fatal("the policy error must not be a url.Error (that wrapping belongs to net/http)")
	}
}
