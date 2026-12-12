package stream

// Pins NENYA-434's ErrTooLong kind choice: an upstream SSE line beyond the
// scanner's maximum buffer (SSEScannerMaxBuf) is an UPSTREAM pathology —
// the provider emitted a pathological frame — so the injected terminal
// must blame provider_error, not internal_error (which operators read as
// a gateway bug and page the wrong on-call). The gateway-side sibling
// guard ("transformed output exceeded maximum size", reader.go) keeps
// internal_error deliberately: that limit is the gateway's own
// transformer bound, so the blame differs even though the mechanism
// (scanner/size cut → injected gateway_error) is shared.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestErrTooLongTerminalBlamesProviderError(t *testing.T) {
	oversized := strings.Repeat("x", SSEScannerMaxBuf+16)
	input := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" + oversized + "\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	out, _ := io.ReadAll(reader) // the injected terminal precedes the read error; the frame is the observable
	s := string(out)
	if !strings.Contains(s, `"error_kind":"provider_error"`) {
		t.Fatalf("the ErrTooLong terminal must blame provider_error:\n%.600s", s)
	}
	if strings.Contains(s, `"error_kind":"internal_error"`) {
		t.Fatalf("the ErrTooLong terminal must not blame the gateway (internal_error):\n%.600s", s)
	}
	if !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("the injected terminal must end with [DONE]:\n%.600s", fmt.Sprintf("%.600s", s))
	}
}
