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

// NENYA-457 review: bare-JSON lines (no data: framing) never passed the
// data:-framed filter pipeline — the raw scan covers them too. A block
// verdict drops the line and terminates the stream.
func TestCanaryBlocksBareJSONLine(t *testing.T) {
	wire := `{"choices":[{"delta":{"content":"leak ` + oversizedCanary + `"}}]}` + "\n\n"
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", nil, nil))
	out, err := io.ReadAll(r)
	if !errors.Is(err, ErrCanaryDetected) {
		t.Fatalf("a bare-JSON echo must block the stream with ErrCanaryDetected, got %v (out: %.200s)", err, string(out))
	}
	if strings.Contains(string(out), oversizedCanary) {
		t.Fatalf("the bare-JSON echo leaked:\n%s", string(out))
	}
}

// The same bare-JSON line under a log-mode watcher streams through
// unchanged (fail-open) while the watcher still trips.
func TestCanaryBareJSONLineLogModePasses(t *testing.T) {
	wire := `{"choices":[{"delta":{"content":"leak ` + oversizedCanary + `"}}]}` + "\n\n"
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(NewCanaryWatcher(oversizedCanary, config.CanaryActionLog, "stream", nil, nil))
	out, err := io.ReadAll(r)
	if err != nil && err != io.EOF {
		t.Fatalf("log mode must complete the stream: %v", err)
	}
	if !strings.Contains(string(out), oversizedCanary) {
		t.Fatal("log mode must pass the bare-JSON line through unchanged")
	}
	if !r.CanaryTripped() {
		t.Fatal("the watcher must still trip in log mode")
	}
}
