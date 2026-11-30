package netutil

import (
	"strings"
	"testing"
)

// TestRedactURLUserinfo pins the URL credential redaction, including the
// defensive forms whose userinfo does not parse as userinfo.
func TestRedactURLUserinfo(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"no userinfo", "http://proxy.invalid:3128", "http://proxy.invalid:3128"},
		{"userinfo", "http://user:secret@proxy.invalid:3128", "http://[REDACTED]@proxy.invalid:3128"},
		{"user only", "socks5://user@proxy.invalid:1080", "socks5://[REDACTED]@proxy.invalid:1080"},
		{"opaque credential", "proxy:MARKER@host", "[REDACTED]@host"},
		{"unparseable with userinfo", "http://user:secret@ho st:11434", "http://[REDACTED]@ho st:11434"},
		{"path with at", "http://proxy.invalid/some@path", "http://proxy.invalid/some@path"},
		{"query with at", "http://proxy.invalid/?a=b@c", "http://proxy.invalid/?a=b@c"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactURLUserinfo(tc.raw)
			if got != tc.want {
				t.Fatalf("RedactURLUserinfo(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.Contains(got, "secret") || strings.Contains(got, "MARKER") {
				t.Errorf("redaction left credential material in %q", got)
			}
		})
	}
}

// TestRedactURLQueryCredentials pins the query-string credential redaction
// (NENYA-369): Z.AI's legacy MCP SSE fallback carries the API key as
// ?Authorization=<key>, and the userinfo redactor leaves query strings
// alone by design. Credential-shaped keys are redacted; everything else
// passes through unmangled.
func TestRedactURLQueryCredentials(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		leak string // substring that must NOT appear; "" skips the check
	}{
		{"empty", "", "", ""},
		{"no query", "https://api.z.ai/api/mcp/zread/mcp", "https://api.z.ai/api/mcp/zread/mcp", ""},
		{"authorization", "https://api.z.ai/api/mcp/zread/sse?Authorization=sekret", "https://api.z.ai/api/mcp/zread/sse?Authorization=%5BREDACTED%5D", "sekret"},
		{"authorization lowercase key", "https://api.z.ai/sse?authorization=sekret", "https://api.z.ai/sse?authorization=%5BREDACTED%5D", "sekret"},
		{"mixed keys", "https://api.z.ai/sse?repo=nenya&apikey=sekret&page=2", "https://api.z.ai/sse?apikey=%5BREDACTED%5D&page=2&repo=nenya", "sekret"},
		{"bare token key", "https://api.z.ai/sse?token=sekret", "https://api.z.ai/sse?token=%5BREDACTED%5D", "sekret"},
		{"innocent keys untouched", "https://api.z.ai/sse?q=zread&owner=zai", "https://api.z.ai/sse?q=zread&owner=zai", ""},
		// The userinfo credential deliberately remains here: the exact
		// output below pins that only the query value is rewritten.
		{"userinfo left to the userinfo redactor", "https://user:sekret@api.z.ai/sse?token=x", "https://user:sekret@api.z.ai/sse?token=%5BREDACTED%5D", ""},
		// Fail-closed irregularities (NENYA-369 review): ParseQuery drops
		// these pairs, so key-by-key matching could miss a credential —
		// the whole query is replaced instead.
		{"semicolon separator", "https://api.z.ai/api/mcp/zread/sse?Authorization=sekret;next=1", "https://api.z.ai/api/mcp/zread/sse?[REDACTED]", "sekret"},
		{"invalid percent escape", "https://api.z.ai/sse?Authorization=abc%zz", "https://api.z.ai/sse?[REDACTED]", "sekret"},
		{"whitespace-padded key", "https://api.z.ai/sse?%20Authorization=sekret", "https://api.z.ai/sse?+Authorization=%5BREDACTED%5D", "sekret"},
		// Unparseable URL (the userinfo sentinel makes url.Parse fail — the
		// describe composition order hits exactly this): fail closed on the
		// whole query instead of returning it unredacted.
		{"unparseable url fails closed", "https://[REDACTED]@api.z.ai/sse?Authorization=sekret", "https://[REDACTED]@api.z.ai/sse?[REDACTED]", "sekret"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactURLQueryCredentials(tc.raw)
			if got != tc.want {
				t.Fatalf("RedactURLQueryCredentials(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if tc.leak != "" && strings.Contains(got, tc.leak) {
				t.Errorf("redaction left credential material in %q", got)
			}
		})
	}
}
