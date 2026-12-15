package proxy

import (
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/pipeline"
	mcpproxy "github.com/nenya/internal/proxy/mcp"
)

// NENYA-457 gap 6: the buffered MCP replay scanned ONE surface per frame
// (stream.ExtractExfilContent — the first non-empty key of choices[0] or a
// top-level delta) and never Gemini text. These pins drive the same frames
// as the streaming-path pins through ApplyCanaryToBufferedSSE: an echo on
// any secondary surface must trip the watcher.

func bufferedCanaryBuf(t *testing.T, frames ...string) *bufferedSSE {
	t.Helper()
	var raw []byte
	for _, f := range frames {
		raw = append(raw, []byte("data: "+f+"\n\n")...)
	}
	return &bufferedSSE{RawBytes: raw, HasContent: true}
}

func TestApplyCanaryToBufferedSSEAllChoices(t *testing.T) {
	canary := pipeline.CanarResult{Token: pipeline.GenerateCanary(""), Action: config.CanaryActionBlock}
	p := &Proxy{}
	gw := newTestGateway(nil, nil)
	buf := bufferedCanaryBuf(t, `{"choices":[{"index":0,"delta":{"content":"clean"}},{"index":1,"delta":{"content":"`+canary.Token+`"}}]}`)
	mcpproxy.ApplyCanaryToBufferedSSE(p.mcpHost(), gw, buf, "agent", canary)
	if !buf.CanaryBlocked {
		t.Fatal("expected canaryBlocked when the echo rides choices[1]")
	}
}

func TestApplyCanaryToBufferedSSEAllGeminiCandidates(t *testing.T) {
	canary := pipeline.CanarResult{Token: pipeline.GenerateCanary(""), Action: config.CanaryActionBlock}
	p := &Proxy{}
	gw := newTestGateway(nil, nil)
	buf := bufferedCanaryBuf(t, `{"candidates":[{"content":{"parts":[{"text":"clean"}]}},{"content":{"parts":[{"text":"`+canary.Token+`"}]}}]}`)
	mcpproxy.ApplyCanaryToBufferedSSE(p.mcpHost(), gw, buf, "agent", canary)
	if !buf.CanaryBlocked {
		t.Fatal("expected canaryBlocked when the echo rides candidates[1]")
	}
}

func TestApplyCanaryToBufferedSSEResponsesDoneText(t *testing.T) {
	canary := pipeline.CanarResult{Token: pipeline.GenerateCanary(""), Action: config.CanaryActionBlock}
	p := &Proxy{}
	gw := newTestGateway(nil, nil)
	buf := bufferedCanaryBuf(t, `{"type":"response.output_text.done","text":"`+canary.Token+`"}`)
	mcpproxy.ApplyCanaryToBufferedSSE(p.mcpHost(), gw, buf, "agent", canary)
	if !buf.CanaryBlocked {
		t.Fatal("expected canaryBlocked when the echo rides the done event text")
	}
}

// NENYA-457 gap 4: an unparseable data payload still reaches the client
// verbatim — the raw line must be scanned, and a block verdict truncates
// the buffer exactly like a parsed-frame trip.
func TestApplyCanaryToBufferedSSERawMalformedLine(t *testing.T) {
	canary := pipeline.CanarResult{Token: pipeline.GenerateCanary(""), Action: config.CanaryActionBlock}
	p := &Proxy{}
	gw := newTestGateway(nil, nil)
	buf := bufferedCanaryBuf(t, "not-json-at-all "+canary.Token)
	mcpproxy.ApplyCanaryToBufferedSSE(p.mcpHost(), gw, buf, "agent", canary)
	if !buf.CanaryBlocked {
		t.Fatal("expected canaryBlocked when the echo rides an unparseable data line")
	}
}
