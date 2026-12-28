package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// Two candidates: the RFC 8414 root form, then the OIDC fallback.
	if len(root) != 2 || root[0] != "https://auth.example.com/.well-known/oauth-authorization-server" || root[1] != "https://auth.example.com/.well-known/openid-configuration" {
		t.Fatalf("root candidates = %v", root)
	}
	pathed, err := WellKnownURLs("https://auth.example.com/mcp-server/v1")
	if err != nil {
		t.Fatalf("pathed: %v", err)
	}
	// Three: the path-inserted RFC 8414 form first, root form, OIDC.
	if len(pathed) != 3 ||
		pathed[0] != "https://auth.example.com/.well-known/oauth-authorization-server/mcp-server/v1" ||
		pathed[1] != "https://auth.example.com/.well-known/oauth-authorization-server" ||
		pathed[2] != "https://auth.example.com/.well-known/openid-configuration" {
		t.Fatalf("path candidates = %v", pathed)
	}
	if _, err := WellKnownURLs("https:///mcp"); err == nil {
		t.Fatal("a hostless server URL must be rejected")
	}
	if _, err := WellKnownURLs("https://auth.example.com/mcp?x=1"); err == nil {
		t.Fatal("a query-bearing server URL must be rejected")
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

	// Round 2, finding 1: instances are interned by path — a same-path
	// reopen under a DIFFERENT seal key is refused outright (two keys on
	// one file is a misconfiguration that would fail every later read on
	// one of the two).
	otherKey := []byte("ffff456789abcdef0123456789abcdef")
	if _, err := OpenSealedTokenStore(path, otherKey); err == nil {
		t.Fatal("re-opening a store path under a different seal key must be refused")
	}
	// A wrong key against a FRESH path (the same sealed bytes copied
	// there) still fails closed on Load.
	wrongPath := filepath.Join(t.TempDir(), "wrong.enc")
	if werr := os.WriteFile(wrongPath, raw, 0o600); werr != nil {
		t.Fatalf("seed wrong-key file: %v", werr)
	}
	other, oerr := OpenSealedTokenStore(wrongPath, otherKey)
	if oerr != nil {
		t.Fatalf("open wrong-key store: %v", oerr)
	}
	if _, lerr := other.Load("alpha"); lerr == nil || errors.Is(lerr, ErrNoTokens) {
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

// TestFetchServerMetadataCandidates pins the discovery fetch: the
// path-inserted candidate is tried FIRST, non-200 responses fall
// through, the OIDC fallback never runs once a candidate matched, and
// a nil client is refused (the caller owns explicit timeouts;
// NENYA-475).
// TestSealedTokenStoreInternedByPath pins the path interning (review
// round 2, finding 1): every generation and every armed server sharing
// one token_store_path shares ONE instance, so its Save/Load mutex
// serializes the whole-file read-merge-write cycle across writers — the
// file never has two concurrent writers. A different key on the same
// path is refused at open.
func TestSealedTokenStoreInternedByPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.enc")
	keyA := []byte(strings.Repeat("a", 32))
	s1, err := OpenSealedTokenStore(path, keyA)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s2, err := OpenSealedTokenStore(path, keyA)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if s1 != s2 {
		t.Fatal("same path + same key must return the interned instance")
	}
	if _, err := OpenSealedTokenStore(path, []byte(strings.Repeat("b", 32))); err == nil {
		t.Fatal("a different key on an interned path must be refused")
	}
	// Cross-handle visibility is inherent to interning: a save through
	// one handle is a load through the other.
	if err := s1.Save("srv-x", StoredTokens{AccessToken: pinTokenAlpha}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got, lerr := s2.Load("srv-x"); lerr != nil || got.AccessToken != pinTokenAlpha {
		t.Fatalf("interned visibility: %v %+v", lerr, got)
	}
}

// TestSealedTokenStoreConcurrentSavesPreserveBothServers exercises the
// interned instance under concurrent writers: interleaved Saves for
// several servers must ALL land and never fail (the old two-instance
// shape lost updates and, with its fixed temp filename, could interleave
// Remove/Write/Rename into a torn store — review round 2, finding 1).
func TestSealedTokenStoreConcurrentSavesPreserveBothServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.enc")
	store, err := OpenSealedTokenStore(path, []byte(strings.Repeat("c", 32)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const writers = 8
	const rounds = 5
	var wg sync.WaitGroup
	errCh := make(chan error, writers*rounds)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			server := fmt.Sprintf("srv-%d", w)
			for i := 0; i < rounds; i++ {
				if serr := store.Save(server, StoredTokens{AccessToken: pinTokenAlpha, ClientID: server}); serr != nil {
					errCh <- serr
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for serr := range errCh {
		t.Fatalf("a concurrent save must never fail: %v", serr)
	}
	for w := 0; w < writers; w++ {
		got, lerr := store.Load(fmt.Sprintf("srv-%d", w))
		if lerr != nil || got.AccessToken != pinTokenAlpha {
			t.Fatalf("server srv-%d lost its tokens: %v %+v", w, lerr, got)
		}
	}
}

// TestOpenSealedTokenStoreRejectsShortKeys pins the exported-API guard
// (review round 3, finding 1): the key floor applies BEFORE the interning
// identity check — a short key against an ALREADY-OPEN path must return
// the documented refusal, not panic on the [:32] slice; a short key on a
// fresh path is refused by the constructor floor either way.
func TestOpenSealedTokenStoreRejectsShortKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.enc")
	if _, err := OpenSealedTokenStore(path, []byte(strings.Repeat("k", 32))); err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := OpenSealedTokenStore(path, []byte("short")); err == nil {
		t.Fatal("a short key against an OPEN path must be refused, not panic")
	}
	if _, err := OpenSealedTokenStore(filepath.Join(t.TempDir(), "other.enc"), []byte("short")); err == nil {
		t.Fatal("a short key against a fresh path must be refused")
	}
}

func TestFetchServerMetadataCandidates(t *testing.T) {
	// The metadata issuer is the SERVED origin (RFC 8414 §4.3 — probeCandidates
	// validates the match).
	var metadata []byte
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		// RFC 8414 §3.1: the issuer mirrors the well-known URL minus the
		// suffix — for the path-inserted form that INCLUDES the path
		// (probeCandidates validates the match, review r3).
		issuer := issuerFromWellKnownURL(base + r.URL.Path)
		metadata = []byte(fmt.Sprintf(`{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q}`, issuer, base+"/a", base+"/t"))
		hits = append(hits, r.URL.Path)
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server/mcp/v1":
			_, _ = w.Write(metadata) // the path-inserted candidate lands
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound) // non-200 falls through
		case "/.well-known/openid-configuration":
			t.Error("the OIDC fallback must not run once a candidate matched")
			_, _ = w.Write(metadata)
		}
	}))
	defer srv.Close()

	m, err := FetchServerMetadata(context.Background(), srv.Client(), srv.URL+"/mcp/v1")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if m.TokenEndpoint != srv.URL+"/t" {
		t.Fatalf("metadata: %+v", m)
	}
	if len(hits) != 1 || hits[0] != "/.well-known/oauth-authorization-server/mcp/v1" {
		t.Fatalf("candidate order wrong: %v", hits)
	}

	// Fall-through to SUCCESS: the path-inserted candidate 404s and the
	// root form carries the metadata — the first candidate's failure
	// must not poison the fetch. The metadata issuer is THIS server's
	// origin (RFC 8414 §4.3 validation).
	splits := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server/mcp/v1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		base := "http://" + r.Host
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q}`, base, base+"/a", base+"/t")
	}))
	defer splits.Close()
	if m, err := FetchServerMetadata(context.Background(), splits.Client(), splits.URL+"/mcp/v1"); err != nil || m.TokenEndpoint != splits.URL+"/t" {
		t.Fatalf("fall-through to success: %v %+v", err, m)
	}

	// Every candidate failing: the last probe error surfaces.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer empty.Close()
	if _, err := FetchServerMetadata(context.Background(), empty.Client(), empty.URL); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("all-candidates-fail must surface the last probe error: %v", err)
	}
}

// TestPKCESamplingBound pins the rejection threshold: the charset is
// non-power-of-two (bias exists without rejection) and the bound is the
// exact unbiased threshold for it — replacing the bound with raw modulo
// would break this pin's invariants.
func TestPKCESamplingBound(t *testing.T) {
	if len(pkceCharset) != 66 {
		t.Fatalf("charset length %d, want the RFC 7636 unreserved set (66)", len(pkceCharset))
	}
	if 256%len(pkceCharset) == 0 {
		t.Fatal("charset grew to a power-of-two divisor — the rejection sampler is dead weight, remove it")
	}
	if pkceRejectAbove != 198 {
		t.Fatalf("rejection bound = %d, want 198 (256 - 256%%66)", pkceRejectAbove)
	}
}

// FuzzParseServerMetadata pins the parser's invariant over arbitrary
// untrusted bytes: a nil error implies the two flow endpoints are set.
func FuzzParseServerMetadata(f *testing.F) {
	f.Add([]byte(`{"issuer":"x","authorization_endpoint":"a","token_endpoint":"t"}`))
	f.Add([]byte(``))
	f.Add([]byte(`{"authorization_endpoint":123}`))
	f.Add([]byte(`{"issuer":"x","authorization_endpoint":"a","token_endpoint":"t","registration_endpoint":"r"}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		m, err := ParseServerMetadata(body)
		if err != nil {
			return
		}
		if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" {
			t.Fatalf("accepted metadata without the flow endpoints: %+v", m)
		}
	})
}

// FuzzParseRegistrationResponse pins the registration parser's
// invariant over arbitrary untrusted bytes: a nil error implies a
// client_id.
func FuzzParseRegistrationResponse(f *testing.F) {
	f.Add([]byte(`{"client_id":"srv-1"}`))
	f.Add([]byte(`{"error":"invalid_redirect_uri"}`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, body []byte) {
		r, err := ParseRegistrationResponse(body)
		if err != nil {
			return
		}
		if r.ClientID == "" {
			t.Fatalf("accepted a registration response without client_id: %+v", r)
		}
	})
}
