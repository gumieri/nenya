package stream

import (
	"strings"
	"testing"
)

// TestInjectedErrorTerminalsCarryErrorKind pins NENYA-406: the reader's
// injected mid-stream terminals — the chat gateway_error frame AND the
// Responses-native error event — must carry the structured top-level
// error_kind the error taxonomy requires (programmatic diagnostics:
// every error response includes an error_kind), not a message-only
// payload a client cannot classify. Pre-fix the pins compile against the
// message-only signature and go RED on the missing field; the fix threads
// the kind through the injectors and the pins pass the kinds.
func TestInjectedErrorTerminalsCarryErrorKind(t *testing.T) {
	r := &SSETransformingReader{}
	r.injectErrorBuffer("upstream stream ended without [DONE]", "provider_error")
	out := string(r.buffer)
	if !strings.Contains(out, `"error_kind":"provider_error"`) {
		t.Fatalf("the injected chat terminal must carry the structured error_kind:\n%s", out)
	}
	if !strings.Contains(out, `"type":"gateway_error"`) {
		t.Fatalf("the injected chat terminal must keep the gateway_error type:\n%s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("the injected terminal must end with [DONE]:\n%s", out)
	}

	rp := &SSETransformingReader{sawResponsesFrame: true}
	rp.injectErrorBuffer("transformed output exceeded maximum size", "internal_error")
	outR := string(rp.buffer)
	if !strings.Contains(outR, "event: error") {
		t.Fatalf("the Responses-native terminal must be an error event:\n%s", outR)
	}
	if !strings.Contains(outR, `"error_kind":"internal_error"`) {
		t.Fatalf("the Responses-native terminal must carry the structured error_kind:\n%s", outR)
	}
}
