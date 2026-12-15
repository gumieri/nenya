package stream

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/nenya/config"
)

// NENYA-457 gap 3: the filterable-text visitor covered the delta fields of
// choices[0] and the parts of candidates[0] only. A model-text surface
// arriving on a second choice, a second Gemini candidate, an Anthropic
// content_block_start prefix, or a Responses output_text.done event
// streamed every text-path guard — including the canary tripwire — blind.
// These pins cover the watcher on each secondary surface; the visitor is
// shared, so the exfil guard, StreamFilter, and entropy filter inherit the
// coverage. Trip detection is asserted in block mode; the acknowledgment
// leg rides the same visitor.

const surfacesCanary = "NENYA-REQ-0123456789abcdef0123456789abcdef"

func mustBlockOnSurfaces(t *testing.T, wire string) {
	t.Helper()
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(NewCanaryWatcher(surfacesCanary, config.CanaryActionBlock, "stream", nil, nil))
	out, err := io.ReadAll(r)
	if !errors.Is(err, ErrCanaryDetected) {
		t.Fatalf("an echo on a secondary surface must block the stream with ErrCanaryDetected, got %v (out: %.200s)", err, string(out))
	}
	if strings.Contains(string(out), surfacesCanary) {
		t.Fatalf("the canary token itself leaked:\n%s", string(out))
	}
}

// The echo rides choices[1].delta — a surface n>1 responses and some
// aggregators actually deliver.
func TestCanaryScansSecondChoiceDelta(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"content":"clean"}},{"index":1,"delta":{"content":"echo ` + surfacesCanary + `"}}]}` + "\n\n"
	mustBlockOnSurfaces(t, wire)
}

// The echo rides a second Gemini candidate.
func TestCanaryScansSecondGeminiCandidate(t *testing.T) {
	wire := `data: {"candidates":[{"content":{"parts":[{"text":"clean"}]}},{"content":{"parts":[{"text":"echo ` + surfacesCanary + `"}]}}]}` + "\n\n"
	mustBlockOnSurfaces(t, wire)
}

// The echo rides the initial text prefix of an Anthropic
// content_block_start event (no delta object exists on that shape).
func TestCanaryScansAnthropicBlockStartText(t *testing.T) {
	wire := `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"echo ` + surfacesCanary + `"}}` + "\n\n"
	mustBlockOnSurfaces(t, wire)
}

// The echo rides the complete text of a finished Responses segment — the
// surface a client renders even when the delta frames were thin.
func TestCanaryScansResponsesDoneText(t *testing.T) {
	wire := `data: {"type":"response.output_text.done","text":"echo ` + surfacesCanary + `"}` + "\n\n"
	mustBlockOnSurfaces(t, wire)
}
