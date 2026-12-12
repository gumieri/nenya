package mcp

// Pin for the part-2a Initialize gate (7915dcf5 slice 2): an armed client
// authorizes BEFORE the transport connects — a flow that cannot complete
// fails Initialize and the MCP endpoint sees ZERO requests (never an
// unauthenticated dispatch, NENYA-183). The binding proof is the mutation:
// drop the Initialize gate and this pin goes red (the transport would hit
// the endpoint without a credential).

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/internal/mcp/oauth"
)

func TestClientInitializeAuthorizesBeforeConnecting(t *testing.T) {
	var mcpHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpHits.Add(1)
		http.Error(w, "the transport must not reach the endpoint before authorization", http.StatusInternalServerError)
	}))
	defer up.Close()

	// The authorization server is unreachable (nothing listens on :1): the
	// flow fails fast and fail-closed, before any transport dispatch.
	t.Setenv("NENYA_TEST_CLIENT_SEAL_KEY", "12345678901234567890123456789012")
	key, err := oauth.ResolveSealKey(context.Background(), "env:NENYA_TEST_CLIENT_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := oauth.OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	session, err := oauth.NewSession(oauth.SessionConfig{
		ServerURL:   "http://127.0.0.1:1/mcp",
		RedirectURI: "http://127.0.0.1:0/callback",
		Store:       store,
		HTTPClient:  &http.Client{Timeout: 5 * time.Second},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("session: %v", err)
	}

	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    up.URL + "/mcp",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		OAuth:  session,
	})
	err = client.Initialize(context.Background())
	if err == nil {
		t.Fatal("an unauthorizable session must fail Initialize")
	}
	if !strings.Contains(err.Error(), "oauth") {
		t.Fatalf("the failure must be classified as the authorization step, got %v", err)
	}
	if hits := mcpHits.Load(); hits != 0 {
		t.Fatalf("the transport must see zero requests before authorization, got %d", hits)
	}
}
