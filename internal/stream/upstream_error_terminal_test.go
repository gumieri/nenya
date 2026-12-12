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
