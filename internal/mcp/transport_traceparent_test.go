package mcp

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/nenya/internal/tracing"
)

// NENYA-488 pin (d): an upstream MCP transport request carries the W3C
// traceparent when the caller's context carries a gateway span — the
// gateway roots upstream.mcp_loop spans, and the server-side leg otherwise
// starts blind. An untraced context stamps no header.

func TestTransportCarriesTraceparent(t *testing.T) {
	var gotHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader.Store(r.Header.Get("traceparent"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tr := &HTTPTransport{cfg: TransportConfig{}, httpClient: srv.Client()}

	t.Run("traced context stamps the header", func(t *testing.T) {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ctx, _ := tracing.StartTrace(context.Background(), logger, "test-span", "")
		if _, err := tr.sendHTTPPost(ctx, srv.URL, []byte(`{}`)); err != nil {
			t.Fatalf("sendHTTPPost: %v", err)
		}
		got, _ := gotHeader.Load().(string)
		if _, ok := tracing.ParseTraceparent(got); !ok {
			t.Fatalf("the request must carry a parseable traceparent, got %q", got)
		}
	})

	t.Run("untraced context stamps nothing", func(t *testing.T) {
		if _, err := tr.sendHTTPPost(context.Background(), srv.URL, []byte(`{}`)); err != nil {
			t.Fatalf("sendHTTPPost: %v", err)
		}
		if got, _ := gotHeader.Load().(string); got != "" {
			t.Fatalf("an untraced request must carry no traceparent, got %q", got)
		}
	})
}
