package routing

import (
	"strings"
	"testing"
)

// TestUpstreamTargetLogValueRedactsURL pins the structured-log surface of
// UpstreamTarget (NENYA-476): LogValue is invoked by slog for EVERY log
// call that carries a target, so its url attribute must pass through the
// netutil redaction choke point — userinfo credentials and
// credential-shaped query parameters must never reach a log line. Before
// NENYA-476 this attribute logged t.URL raw.
func TestUpstreamTargetLogValueRedactsURL(t *testing.T) {
	tgt := UpstreamTarget{
		Provider: "example",
		Model:    "model-a",
		Format:   "openai",
		URL:      "https://user:sup3rs3cret@mcp.example.com/v1?api_key=s3cr3t-query-value",
	}
	attrs := tgt.LogValue().Group()
	var urlAttr string
	for _, a := range attrs {
		if a.Key == "url" {
			urlAttr = a.Value.String()
		}
	}
	if urlAttr == "" {
		t.Fatal("url attribute missing from UpstreamTarget.LogValue")
	}
	if strings.Contains(urlAttr, "sup3rs3cret") || strings.Contains(urlAttr, "s3cr3t-query-value") {
		t.Fatalf("LogValue leaked credentials into the log surface: %q", urlAttr)
	}
	if !strings.Contains(urlAttr, "REDACTED") {
		t.Fatalf("LogValue url must be redacted, got %q", urlAttr)
	}
	if !strings.Contains(urlAttr, "mcp.example.com") {
		t.Fatalf("LogValue must preserve the host for debugging, got %q", urlAttr)
	}
}
