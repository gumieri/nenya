package stream

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/nenya/config"
)

// NENYA-457 gap 4: a data: payload that fails JSON parsing is forwarded
// to the client verbatim WITHOUT passing any filter (applyStreamFilters
// returns early on a nil parse and the line falls through to
// passthrough). These pins drive the canary tripwire over the RAW bytes
// of unparseable data payloads so a malformed envelope cannot smuggle an
// echo past the gate. (The URL policy and secret filter need rewriteable
// text surfaces and stay parsed-frame-only — a documented limitation.)

func TestCanaryRawMalformedDataLineScanned(t *testing.T) {
	wire := "data: not-json-at-all " + oversizedCanary + "\n\n"
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", nil, nil))
	out, err := io.ReadAll(r)
	if !errors.Is(err, ErrCanaryDetected) {
		t.Fatalf("a token smuggled in an unparseable data line must block the stream, got %v (out: %.200s)", err, string(out))
	}
	if strings.Contains(string(out), oversizedCanary) {
		t.Fatalf("the token leaked:\n%s", string(out))
	}
}

// The vocabulary leg rides the same raw scan: an acknowledgment cue in an
// unparseable payload counts exactly as it would on a parsed frame.
func TestCanaryRawMalformedDataLineAcknowledgment(t *testing.T) {
	wire := "data: [broken frame Canary marker reference]\n\n"
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(NewCanaryWatcher(oversizedCanary, config.CanaryActionLog, "stream", nil, nil))
	if _, err := io.ReadAll(r); err != nil && err != io.EOF {
		t.Fatalf("log mode must not fail the stream: %v", err)
	}
	if !r.canaryWatcher.ackSeen {
		t.Fatal("the acknowledgment cue in an unparseable data line must be counted")
	}
}
