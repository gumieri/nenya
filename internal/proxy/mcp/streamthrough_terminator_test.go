package mcpproxy

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/internal/infra"
)

// TestStreamThroughTerminatorCarriesTopLevelErrorKind pins NENYA-406: the
// MCP stream-through in-band terminator must carry the structured
// top-level error_kind field (the error taxonomy's programmatic
// diagnostics field — the dominant in-band terminal convention in this
// repo carries it at the top level, e.g. the stall/timeout frames), not
// only nested inside the error object. The guard cases (nil tap,
// uncommitted stream, dead client) must still write nothing.
func TestStreamThroughTerminatorCarriesTopLevelErrorKind(t *testing.T) {
	rec := httptest.NewRecorder()
	ifw, _ := NewImmediateFlushWriter(rec, 0)
	tap := &liveTap{w: ifw, headersSent: true}
	writeStreamThroughTerminator(tap, infra.ErrorKindInternal, "MCP loop deadline exceeded")

	out := rec.Body.String()
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("the terminator must end with [DONE]:\n%s", out)
	}
	// Top-level error_kind: parse the data frame and check the FIELD is on
	// the payload itself, not only nested inside "error".
	var frame map[string]any
	line := strings.SplitN(strings.SplitAfter(out, "data: ")[1], "\n", 2)[0]
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("terminator frame is not valid JSON: %v\n%s", err, out)
	}
	if _, ok := frame["error_kind"]; !ok {
		t.Fatalf("the terminator payload must carry top-level error_kind:\n%s", out)
	}
	errObj, ok := frame["error"].(map[string]any)
	if !ok {
		t.Fatalf("the terminator payload must keep its error object:\n%s", out)
	}
	if errObj["message"] != "MCP loop deadline exceeded" {
		t.Fatalf("the curated message must survive:\n%s", out)
	}

	// Guards: nil tap, uncommitted stream, dead client — nothing written.
	rec2 := httptest.NewRecorder()
	ifw2, _ := NewImmediateFlushWriter(rec2, 0)
	writeStreamThroughTerminator(nil, infra.ErrorKindInternal, "x")
	writeStreamThroughTerminator(&liveTap{w: ifw2}, infra.ErrorKindInternal, "x")
	dead := &liveTap{w: ifw2, headersSent: true, err: errors.New("client gone")}
	writeStreamThroughTerminator(dead, infra.ErrorKindInternal, "x")
	if rec2.Body.String() != "" {
		t.Fatalf("the guard cases must write nothing:\n%s", rec2.Body.String())
	}
}
