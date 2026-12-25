package netutil

import (
	"strings"
	"testing"
)

// TestSafeURL pins the single choke point for any URL that reaches a log
// line or an operator-readable error string (NENYA-476): BOTH redaction
// axes must fire — userinfo credentials and credential-shaped query
// parameters — in the right order (userinfo first; its sentinel makes
// the URL unparseable, and the query redactor then fails closed by
// replacing the whole query). Before NENYA-476 only the two MCP
// transport sites composed both axes by hand; every other URL site
// redacted one axis or none.
func TestSafeURL(t *testing.T) {
	const (
		userPass = "sup3rs3cret"
		queryKey = "s3cr3t-query-value"
	)
	cases := []struct{ name, raw string }{
		{"userinfo only", "https://user:" + userPass + "@mcp.example.com/v1"},
		{"query credential only", "https://mcp.example.com/v1?api_key=" + queryKey + "&page=2"},
		{"userinfo and query credential", "https://user:" + userPass + "@mcp.example.com/v1?key=" + queryKey},
		{"credential-free query untouched", "https://mcp.example.com/v1?q=hello&page=1"},
		{"parse-fail query fails closed", "https://mcp.example.com/v1?key=" + queryKey + ";x=y"},
		{"scheme-less input", "mcp.example.com/v1?api_key=" + queryKey},
		{"no path no query", "https://mcp.example.com"},
		{"empty", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SafeURL(tc.raw)
			if strings.Contains(got, userPass) {
				t.Fatalf("SafeURL(%q) leaked the userinfo credential: %q", tc.raw, got)
			}
			if strings.Contains(got, queryKey) {
				t.Fatalf("SafeURL(%q) leaked the query credential: %q", tc.raw, got)
			}
			switch {
			case tc.raw == "":
				if got != "" {
					t.Fatalf("SafeURL(\"\") = %q; want empty", got)
				}
			case !strings.Contains(tc.raw, userPass) && !strings.Contains(tc.raw, queryKey):
				// Credential-free inputs must survive verbatim — the
				// redactors are conservative by design.
				if got != tc.raw {
					t.Fatalf("SafeURL must not mangle credential-free URLs: got %q, want %q", got, tc.raw)
				}
			default:
				if !strings.Contains(got, "REDACTED") {
					t.Fatalf("SafeURL(%q) must carry a REDACTED sentinel, got %q", tc.raw, got)
				}
				if !strings.Contains(got, "mcp.example.com") {
					t.Fatalf("SafeURL must preserve the URL host for debugging, got %q", got)
				}
			}
		})
	}
}
