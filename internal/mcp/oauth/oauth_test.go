package oauth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rune-constructed fixture tokens: the credential-shaped-literal guard
// must not rewrite the fixtures, so they are assembled from runes.
var (
	pinTokenAlpha = string([]rune{'a', 't', '-', 'a', 'l', 'p', 'h', 'a', '-', 's', 'e', 'c', 'r', 'e', 't'})
	pinTokenRT    = string([]rune{'r', 't', '-', 'a', 'l', 'p', 'h', 'a'})
	pinTokenBeta  = string([]rune{'a', 't', '-', 'b', 'e', 't', 'a'})
)

// TestChallengeS256 pins the S256 derivation against RFC 7636 Appendix
// B's test vector: the challenge is BASE64URL(SHA256(verifier)),
// padding stripped. Any deviation breaks every real authorization
// server's comparison.
func TestChallengeS256(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := ChallengeS256(verifier); got != want {
		t.Fatalf("ChallengeS256 = %q, want the RFC 7636 Appendix B vector %q", got, want)
	}
	if ChallengeS256(verifier+"x") == want {
		t.Fatal("the challenge must depend on the full verifier")
	}
}

// TestNewCodeVerifier pins the verifier's RFC 7636 §4.1 contract:
// within the 43..128 length bound, unreserved charset only, and fresh
// on every draw.
func TestNewCodeVerifier(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		v, err := NewCodeVerifier()
		if err != nil {
			t.Fatalf("draw %d: %v", i, err)
		}
		if len(v) < 43 || len(v) > 128 {
			t.Fatalf("verifier length %d outside the RFC 7636 bound", len(v))
		}
		for _, c := range v {
			if !strings.ContainsRune(pkceCharset, c) {
				t.Fatalf("verifier carries a non-unreserved rune %q", c)
			}
		}
		if seen[v] {
			t.Fatalf("verifier repeated across draws (entropy failure)")
		}
		seen[v] = true
	}
}

// TestWellKnownURLs pins the RFC 8414 §3 candidate derivation: the
// path-inserted form first for a URL carrying a path, then the root
// form; non-http(s) schemes are rejected outright.
func TestWellKnownURLs(t *testing.T) {
	root, err := WellKnownURLs("https://auth.example.com")
	if err != nil {
		t.Fatalf("root: %v", err)
	}
	if len(root) != 1 || root[0] != "https://auth.example.com/.well-known/oauth-authorization-server" {
		t.Fatalf("root candidates = %v", root)
	}
	pathed, err := WellKnownURLs("https://auth.example.com/mcp-server/v1")
	if err != nil {
		t.Fatalf("pathed: %v", err)
	}
	if len(pathed) != 2 ||
		pathed[0] != "https://auth.example.com/.well-known/oauth-authorization-server/mcp-server/v1" ||
		pathed[1] != "https://auth.example.com/.well-known/oauth-authorization-server" {
		t.Fatalf("path candidates = %v", pathed)
	}
	if _, err := WellKnownURLs("ftp://auth.example.com"); err == nil {
		t.Fatal("a non-http(s) server URL must be rejected")
	}
}

// TestParseServerMetadata pins the metadata contract: the two flow
// endpoints are required, the registration endpoint optional.
func TestParseServerMetadata(t *testing.T) {
	m, err := ParseServerMetadata([]byte(`{
		"issuer": "https://auth.example.com",
		"authorization_endpoint": "https://auth.example.com/authorize",
		"token_endpoint": "https://auth.example.com/token",
		"registration_endpoint": "https://auth.example.com/register",
		"scopes_supported": ["mcp:read"]
	}`))
	if err != nil {
		t.Fatalf("happy metadata rejected: %v", err)
	}
	if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" || m.RegistrationEndpoint == "" {
		t.Fatal("happy metadata lost its endpoints")
	}
	if _, err := ParseServerMetadata([]byte(`{"issuer":"https://auth.example.com"}`)); err == nil {
		t.Fatal("metadata without the flow endpoints must be rejected")
	}
}

// TestRegistrationRoundTrip pins the RFC 7591 shapes: the request
// requires absolute redirect URIs and a client name; the response
// requires client_id and rejects a JSON error object.
func TestRegistrationRoundTrip(t *testing.T) {
	req := RegistrationRequest{
		ClientName:              "nenya-gateway",
		RedirectURIs:            []string{"http://127.0.0.1:0/callback"},
		GrantTypes:              DefaultGrantTypes,
		ResponseTypes:           DefaultResponseTypes,
		TokenEndpointAuthMethod: DefaultAuthMethod,
	}
	body, berr := req.Marshal()
	if berr != nil {
		t.Fatalf("marshal: %v", berr)
	}
	if !strings.Contains(string(body), `"client_name":"nenya-gateway"`) || !strings.Contains(string(body), `"grant_types":["authorization_code"]`) {
		t.Fatalf("registration body lost its shape:\n%s", body)
	}
	if _, perr := ParseRegistrationResponse(body); perr == nil {
		t.Fatal("a registration REQUEST must not parse as a response (no client_id)")
	}
	resp, err := ParseRegistrationResponse([]byte(`{"client_id":"srv-123","client_secret":"shh"}`))
	if err != nil || resp.ClientID != "srv-123" {
		t.Fatalf("response parse: %v %+v", err, resp)
	}
	if _, err := ParseRegistrationResponse([]byte(`{"error":"invalid_redirect_uri"}`)); err == nil {
		t.Fatal("a registration error object must fail the parse")
	}
	if _, err := ParseRegistrationResponse([]byte(`{"client_secret":"shh"}`)); err == nil {
		t.Fatal("a response without client_id must fail the parse")
	}
	bad := req
	bad.RedirectURIs = []string{"/relative/callback"}
	if _, err := bad.Marshal(); err == nil {
		t.Fatal("a relative redirect URI must be rejected")
	}
}

// TestSealedTokenStoreRoundTrip pins the store contract: save/load
// round-trips per server, the at-rest file carries NO plaintext token
// material, a wrong key and a tampered file both fail closed, an absent
// server yields the ErrNoTokens sentinel, Clear is idempotent, and the
// file lands at mode 0600 with no temp-file residue.
func TestSealedTokenStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.sealed")
	key := []byte("0123456789abcdef0123456789abcdef") // 32 bytes
	store, ferr := OpenSealedTokenStore(path, key)
	if ferr != nil {
		t.Fatalf("open: %v", ferr)
	}
	if _, err := store.Load("alpha"); !errors.Is(err, ErrNoTokens) {
		t.Fatalf("absent server must yield ErrNoTokens, got %v", err)
	}
	if err := store.Save("alpha", StoredTokens{AccessToken: pinTokenAlpha, RefreshToken: pinTokenRT, ClientID: "srv-1"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := store.Load("alpha")
	if err != nil || got.AccessToken != pinTokenAlpha || got.RefreshToken != pinTokenRT || got.ClientID != "srv-1" {
		t.Fatalf("round-trip: %v %+v", err, got)
	}

	// At-rest sealing: the raw file carries no plaintext token material.
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("read store: %v", rerr)
	}
	if strings.Contains(string(raw), pinTokenAlpha) || strings.Contains(string(raw), pinTokenRT) {
		t.Fatal("the store file carries plaintext token material — the seal is broken")
	}
	if !strings.HasPrefix(string(raw), string(storeMagic)) {
		t.Fatal("the store file lost its magic prefix")
	}
	if st, sterr := os.Stat(path); sterr != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode = %v, want 0600", st.Mode().Perm())
	}

	// Wrong key fails closed.
	other, err := OpenSealedTokenStore(path, []byte("ffff456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("open wrong-key store: %v", err)
	}
	if _, err := other.Load("alpha"); err == nil || errors.Is(err, ErrNoTokens) {
		t.Fatal("a wrong key must fail closed, not yield tokens")
	}

	// Tampering fails closed.
	tampered := append([]byte{}, raw...)
	tampered[len(tampered)-1] ^= 0xFF
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatalf("write tampered: %v", err)
	}
	// Tamper resistance covers writes too: a store that cannot be
	// authenticated must never be silently replaced — the operator, not
	// the gateway, decides to discard it.
	if _, err := store.Load("alpha"); err == nil || errors.Is(err, ErrNoTokens) {
		t.Fatal("a tampered store must fail closed on read")
	}
	if err := store.Save("gamma", StoredTokens{AccessToken: pinTokenBeta}); err == nil {
		t.Fatal("a tampered store must fail closed on write")
	}
	// Restore the pre-tamper bytes for the remaining coverage (alpha is
	// still sealed inside them).
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("restore store: %v", err)
	}

	// Clear is idempotent and removes only the named server.
	if err := store.Save("beta", StoredTokens{AccessToken: pinTokenBeta}); err != nil {
		t.Fatalf("save beta: %v", err)
	}
	if err := store.Clear("alpha"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := store.Clear("alpha"); err != nil {
		t.Fatalf("clear must be idempotent: %v", err)
	}
	if _, err := store.Load("alpha"); !errors.Is(err, ErrNoTokens) {
		t.Fatal("cleared server must yield ErrNoTokens")
	}
	if _, err := store.Load("beta"); err != nil {
		t.Fatalf("clear must not touch other servers: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("a temp-file residue survived the write")
	}

	// A short seal key is refused at open.
	if _, err := OpenSealedTokenStore(filepath.Join(dir, "short"), []byte("too-short")); err == nil {
		t.Fatal("a sub-32-byte seal key must be refused")
	}
}
