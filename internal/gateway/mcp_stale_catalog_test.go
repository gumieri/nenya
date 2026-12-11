package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
)

// TestMCPStartupGoneHardDrops pins the startup-side hard drop (c255b375): a
// server whose endpoint answers 404/410 at discovery is provably gone — it
// is marked unavailable (selection fails closed with error_kind=
// mcp_unavailable, matching the runtime drop) instead of the plain
// skip-and-WARN a merely-down server gets.
func TestMCPStartupGoneHardDrops(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    srv.URL + "/sse",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	gw := &NenyaGateway{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:      infra.NewMetrics(),
		MCPClients:   map[string]*mcp.Client{"memory": client},
		MCPToolIndex: mcp.NewToolRegistry(),
	}
	gw.buildMCPToolIndex(context.Background(), gw.Logger)

	if !client.Gone() {
		t.Fatalf("a 404/410 at discovery must mark the client provably gone")
	}
	if _, unavailable := gw.MCPUnavailableReason("memory"); !unavailable {
		t.Fatalf("a provably-gone server must be marked unavailable at startup (error_kind=mcp_unavailable on selection)")
	}
	snap := gw.MCPServerStatusSnapshot()
	if entry, seen := snap["memory"]; !seen || entry.Status != MCPServerStatusFailed {
		t.Fatalf("status = %q (seen=%v), want failed", entry.Status, seen)
	}
}
