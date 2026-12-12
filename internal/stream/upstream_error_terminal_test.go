package stream

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

// TestUpstreamErrorTerminalForwardedStructured pins NENYA-407: a chat
// passthrough stream that ends on an upstream error frame (no
// finish_reason, no [DONE]) must forward the upstream's own error
// content AND the gateway's structured retryable classification — a
// terminal frame with top-level error_kind=provider_error (the
// taxonomy's retryable provider-fault kind; the breaker already charges
// this outcome via the error observer) followed by the chat [DONE]
// sentinel — instead of leaving the client with the raw upstream frame
// and a bare EOF.
func TestUpstreamErrorTerminalForwardedStructured(t *testing.T) {
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"upstream overloaded\",\"code\":\"overloaded\"}}\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatalf("copy: %v", err)
	}
	out := output.String()
	if !strings.Contains(out, "upstream overloaded") {
		t.Fatalf("the upstream error content must be forwarded:\n%s", out)
	}
	// The gateway terminal is a DISTINCT frame: it carries the structured
	// retryable kind (the relayed upstream frame has no error_kind), the
	// upstream's message under the gateway_error type, and the stream ends
	// with the chat [DONE] sentinel.
	if !strings.Contains(out, `"error_kind":"provider_error"`) {
		t.Fatalf("the gateway terminal frame with the structured retryable kind is missing:\n%s", out)
	}
	if !strings.Contains(out, `"error":{"message":"upstream overloaded","type":"gateway_error"}`) {
		t.Fatalf("the gateway terminal must carry the upstream message under the gateway_error type:\n%s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("a chat passthrough client must get the [DONE] sentinel:\n%s", out)
	}
}

// TestSuppressedCutErrorTerminalStaysContinuationCompatible pins the
// continuation carve-out of NENYA-407 (review round 1, M3): a reader armed
// for stream continuation (SetSuppressCutError) must NOT synthesize the
// structured terminal — the raw upstream error frame is forwarded and the
// stream stays cut-classified (SawContent, no finish, no [DONE], not
// injected), so tryContinueStream can re-dispatch and writeStreamCutSSE
// stays the single gave-up terminal. Synthesizing here would deliver
// gateway_error + [DONE] and then append a fresh continuation stream after
// the sentinel.
func TestSuppressedCutErrorTerminalStaysContinuationCompatible(t *testing.T) {
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n" +
		"data: {\"error\":{\"message\":\"upstream overloaded\"}}\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	reader.SetSuppressCutError(true)
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatalf("copy: %v", err)
	}
	out := output.String()
	if !strings.Contains(out, "upstream overloaded") {
		t.Fatalf("the raw upstream error frame must still be forwarded:\n%s", out)
	}
	if strings.Contains(out, `"error_kind"`) {
		t.Fatalf("a continuation-armed reader must not synthesize the structured terminal:\n%s", out)
	}
	if strings.Contains(out, "data: [DONE]") {
		t.Fatalf("a continuation-armed reader must not emit the [DONE] sentinel:\n%s", out)
	}
	if reader.InjectedError() {
		t.Fatal("injectedError must stay false so isStreamCut classifies the stream for continuation")
	}
	if !reader.SawContent() || reader.SawDone() || reader.SawFinishReason() {
		t.Fatalf("the cut classification must survive: content=%v done=%v finish=%v",
			reader.SawContent(), reader.SawDone(), reader.SawFinishReason())
	}
}

// TestResetCountersClearsUpstreamErrorCapture pins the pooled-reader reset
// contract (review round 1, L1): the NENYA-407 capture and the Responses
// surface flags are per-stream classification state — a pooled reader must
// not inherit the prior stream's capture or surface.
func TestResetCountersClearsUpstreamErrorCapture(t *testing.T) {
	r := &SSETransformingReader{
		upstreamErrorMessage: "stale",
		sawResponsesFrame:    true,
		sawResponsesTerminal: true,
		sawRawResponsesDelta: true,
	}
	r.ResetCounters()
	if r.upstreamErrorMessage != "" {
		t.Errorf("upstreamErrorMessage must reset, got %q", r.upstreamErrorMessage)
	}
	if r.sawResponsesFrame || r.sawResponsesTerminal || r.sawRawResponsesDelta {
		t.Errorf("Responses surface flags must reset: frame=%v terminal=%v delta=%v",
			r.sawResponsesFrame, r.sawResponsesTerminal, r.sawRawResponsesDelta)
	}
}

// TestUpstreamErrorCapturePrefersTopLevelMessage pins the capture fallback
// (review round 1, C2): an error frame with a message-less error object but
// a top-level message must capture the top-level text — the synthesized
// terminal then carries the upstream's detail instead of the generic text.
func TestUpstreamErrorCapturePrefersTopLevelMessage(t *testing.T) {
	input := "data: {\"error\":{\"code\":\"overloaded\"},\"message\":\"top-level detail\"}\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatalf("copy: %v", err)
	}
	out := output.String()
	// The raw frame carries no message inside its error object, so this
	// needle can only come from the synthesized terminal.
	if !strings.Contains(out, `"message":"top-level detail","type":"gateway_error"`) {
		t.Fatalf("the synthesized terminal must carry the top-level message:\n%s", out)
	}
}

// TestUpstreamErrorTerminalRecoveringStreamUntouched pins the classifier
// contract on the other side of NENYA-407: an error frame followed by
// content/finish is a RECOVERING stream (sawErrorTerminal resets) — its
// terminal is the upstream's own completion, and no gateway error frame
// may be appended.
func TestUpstreamErrorTerminalRecoveringStreamUntouched(t *testing.T) {
	input := "data: {\"error\":{\"message\":\"blip\"}}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if n := strings.Count(output.String(), `"error_kind":"provider_error"`); n != 0 {
		t.Fatalf("a recovering stream must not gain a gateway error frame (%d found):\n%s", n, output.String())
	}
}
