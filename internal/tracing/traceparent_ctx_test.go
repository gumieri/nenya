package tracing

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

// NENYA-488 pin (d): the trace-context accessor the MCP transport uses —
// a traced context renders its W3C traceparent; an untraced or disabled
// one renders "" (no header stamped).

func TestTraceparentFromContext(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx, span := StartTrace(context.Background(), logger, "test-span", "")
	tp := TraceparentFromContext(ctx)
	parsed, ok := ParseTraceparent(tp)
	if !ok {
		t.Fatalf("a traced context must render a parseable traceparent, got %q", tp)
	}
	if parsed.TraceID != span.sc.TraceID {
		t.Fatalf("trace id = %v, want the span's %v", parsed.TraceID, span.sc.TraceID)
	}

	if got := TraceparentFromContext(context.Background()); got != "" {
		t.Fatalf("an untraced context must render no traceparent, got %q", got)
	}
	if got := TraceparentFromContext(Disable(context.Background())); got != "" {
		t.Fatalf("a disabled context must render no traceparent, got %q", got)
	}
}
