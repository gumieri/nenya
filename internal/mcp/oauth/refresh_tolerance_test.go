package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// NENYA-485 pins: refresh tolerance — RFC 6749 §5.2 spellings normalized
// through one classifier (legacy code fields included), invalid_scope
// classified fence-worthy (fenced-with-reauth), and the fence path's token
// persistence surfaced instead of dropped best-effort.

// TestTokenErrorOfLegacyCodeSpelling pins the classifier: some providers
// return the OAuth error code in a legacy "code" field instead of the
// RFC 6749 §5.2 "error" field — both spellings must classify.
func TestTokenErrorOfLegacyCodeSpelling(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		wantOK  bool
		wantCod string
	}{
		{"rfc spelling", `{"error":"invalid_grant","error_description":"revoked"}`, true, "invalid_grant"},
		{"legacy code field", `{"code":"invalid_grant"}`, true, "invalid_grant"},
		{"legacy code with description", `{"code":"invalid_scope","error_description":"scope exceeds grant"}`, true, "invalid_scope"},
		{"rfc invalid_scope", `{"error":"invalid_scope"}`, true, "invalid_scope"},
		{"both fields: error wins", `{"error":"invalid_grant","code":"legacy_x"}`, true, "invalid_grant"},
		{"numeric hybrid must not poison", `{"error":"invalid_grant","code":400}`, true, "invalid_grant"},
		{"neither field", `{"message":"nope"}`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, ok := tokenErrorOf([]byte(tc.body))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (body: %s)", ok, tc.wantOK, tc.body)
			}
			if code != tc.wantCod {
				t.Fatalf("code = %q, want %q", code, tc.wantCod)
			}
		})
	}
}

// TestFenceWorthyRefreshRejection pins the fence classification
// (NENYA-485): invalid_grant definitively kills the grant (RFC 6749 §5.2
// — revoked/expired/rotated), and invalid_scope is fenced-with-reauth (the
// grant's scope can no longer be satisfied — re-authorization is the only
// path). Everything else stays transient-classified.
func TestFenceWorthyRefreshRejection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		code string
		want bool
	}{
		{"invalid_grant", true},
		{"invalid_scope", true},
		{"invalid_client", false},
		{"unauthorized_client", false},
		{"invalid_request", false},
		{"slow_down", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsFenceWorthyRefreshRejection(tc.code); got != tc.want {
			t.Errorf("IsFenceWorthyRefreshRejection(%q) = %v, want %v", tc.code, got, tc.want)
		}
	}
}

// TestFenceStaleGrantSurfacesPersistFailure pins the fence-path persistence
// surface (NENYA-485): a persist failure on the fence path is counted and
// surfaced — a shutdown racing the rotation could leave a half-rotated
// stored grant — instead of being dropped best-effort. A working store
// keeps the counter at zero.
func TestFenceStaleGrantSurfacesPersistFailure(t *testing.T) {
	newFenceSession := func(t *testing.T, breakSave bool) *Session {
		t.Helper()
		t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
		key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
		if err != nil {
			t.Fatalf("seal key: %v", err)
		}
		storePath := filepath.Join(t.TempDir(), "tokens.enc")
		if breakSave {
			// A store path whose directory does not exist: Save fails at
			// CreateTemp while Load's failure counts as "unchanged".
			storePath = filepath.Join(t.TempDir(), "missing-dir", "tokens.enc")
		}
		store, err := OpenSealedTokenStore(storePath, key)
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		sess, err := NewSession(SessionConfig{
			ServerURL:      "https://mcp.example.com/mcp",
			RedirectURI:    "http://127.0.0.1:0/callback",
			Store:          store,
			HTTPClient:     &http.Client{Timeout: 10 * time.Second},
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			OnAuthorizeURL: func(string) {},
		})
		if err != nil {
			t.Fatalf("session: %v", err)
		}
		// Seed the live grant so the fence has something to clear.
		sess.mu.Lock()
		sess.tokens = &StoredTokens{RefreshToken: "posted-refresh", AccessToken: "at"}
		sess.mu.Unlock()
		return sess
	}

	t.Run("broken store: the persist failure is counted", func(t *testing.T) {
		sess := newFenceSession(t, true)
		cause := fmt.Errorf("invalid_grant: token expired")
		ferr := sess.fenceStaleGrant("posted-refresh", cause)
		if ferr == nil {
			t.Fatal("the fence must latch and return an error")
		}
		if !errors.Is(ferr, ErrGrantFenced) {
			t.Fatalf("fence error = %v, want ErrGrantFenced wrap", ferr)
		}
		if n := sess.FencePersistFailures(); n != 1 {
			t.Fatalf("fence persist failures = %d, want 1 (the drop must be surfaced)", n)
		}
		if !sess.fenced {
			t.Fatal("the session must be fenced")
		}
	})

	t.Run("working store: no persist failures counted", func(t *testing.T) {
		sess := newFenceSession(t, false)
		if ferr := sess.fenceStaleGrant("posted-refresh", fmt.Errorf("invalid_grant: x")); ferr == nil {
			t.Fatal("the fence must latch and return an error")
		}
		if n := sess.FencePersistFailures(); n != 0 {
			t.Fatalf("a working store must not count persist failures, got %d", n)
		}
		if !sess.fenced {
			t.Fatal("the session must be fenced")
		}
	})
}
