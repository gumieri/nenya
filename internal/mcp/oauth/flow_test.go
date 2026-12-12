package oauth

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthorizeURL(t *testing.T) {
	m := &ServerMetadata{AuthorizationEndpoint: "https://auth.example.com/authorize?tenant=acme"}
	verifier := strings.Repeat("v", 43)
	u, err := AuthorizeURL(m, "client-1", "http://127.0.0.1:9925/cb", verifier, "state-value", []string{"mcp.read", "mcp.write"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, perr := url.Parse(u)
	if perr != nil {
		t.Fatal(perr)
	}
	if parsed.Scheme != "https" || parsed.Host != "auth.example.com" || parsed.Path != "/authorize" {
		t.Fatalf("authorize URL = %s", u)
	}
	q := parsed.Query()
	if q.Get("response_type") != "code" {
		t.Errorf("response_type = %q", q.Get("response_type"))
	}
	if q.Get("client_id") != "client-1" {
		t.Errorf("client_id = %q", q.Get("client_id"))
	}
	if q.Get("redirect_uri") != "http://127.0.0.1:9925/cb" {
		t.Errorf("redirect_uri = %q", q.Get("redirect_uri"))
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q, want S256 (a plain challenge is a downgrade)", q.Get("code_challenge_method"))
	}
	if q.Get("code_challenge") != ChallengeS256(verifier) {
		t.Errorf("code_challenge mismatch")
	}
	if q.Get("state") != "state-value" {
		t.Errorf("state = %q", q.Get("state"))
	}
	if q.Get("scope") != "mcp.read mcp.write" {
		t.Errorf("scope = %q", q.Get("scope"))
	}
	if q.Get("tenant") != "acme" {
		t.Errorf("existing endpoint query params must survive")
	}
	// The PKCE VERIFIER never travels — only its S256 challenge.
	if strings.Contains(u, verifier) {
		t.Fatal("the PKCE verifier must never appear in the authorize URL")
	}
	// Validation errors.
	if _, err := AuthorizeURL(&ServerMetadata{}, "c", "r", "v", "s", nil); err == nil {
		t.Error("a missing authorization endpoint must fail")
	}
	if _, err := AuthorizeURL(m, "", "r", "v", "s", nil); err == nil {
		t.Error("a missing client_id must fail")
	}
	if _, err := AuthorizeURL(m, "c", "", "v", "s", nil); err == nil {
		t.Error("a missing redirect_uri must fail")
	}
	if _, err := AuthorizeURL(m, "c", "r", "", "s", nil); err == nil {
		t.Error("a missing verifier must fail")
	}
	if _, err := AuthorizeURL(m, "c", "r", "short", "s", nil); err == nil {
		t.Error("a sub-43-char verifier must fail (RFC 7636 §4.1)")
	}
	if _, err := AuthorizeURL(m, "c", "r", strings.Repeat("v", 42)+" ", "s", nil); err == nil {
		t.Error("a verifier with a non-unreserved char must fail")
	}
	if _, err := AuthorizeURL(m, "c", "r", "v", "", nil); err == nil {
		t.Error("a missing state must fail")
	}
}

func TestExchangeCode(t *testing.T) {
	var gotForm url.Values
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.Form
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"at-1","token_type":"bearer","refresh_token":"rt-1","expires_in":3600}`)
	}))
	defer up.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	m := &ServerMetadata{TokenEndpoint: up.URL}

	toks, err := ExchangeCode(context.Background(), client, m, "client-1", "secret-1", "http://127.0.0.1:1/cb", strings.Repeat("v", 43), "the-code")
	if err != nil {
		t.Fatal(err)
	}
	if toks.AccessToken != "at-1" || toks.RefreshToken != "rt-1" {
		t.Fatalf("tokens = %+v", toks)
	}
	if !toks.ExpiresAt.After(time.Now()) {
		t.Fatalf("expires_in must fold into the absolute ExpiresAt: %v", toks.ExpiresAt)
	}
	if gotForm.Get("grant_type") != "authorization_code" {
		t.Errorf("grant_type = %q", gotForm.Get("grant_type"))
	}
	if gotForm.Get("code") != "the-code" || gotForm.Get("code_verifier") != strings.Repeat("v", 43) {
		t.Errorf("code/verifier = %q/%q", gotForm.Get("code"), gotForm.Get("code_verifier"))
	}
	// The body id is mandatory for the public-client case and must match
	// the BASIC credentials when both are present (6749bis).
	if gotForm.Get("client_id") != "client-1" {
		t.Errorf("client_id in body = %q", gotForm.Get("client_id"))
	}
	if gotForm.Get("redirect_uri") != "http://127.0.0.1:1/cb" {
		t.Errorf("redirect_uri = %q", gotForm.Get("redirect_uri"))
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("client-1:secret-1"))
	if gotAuth != wantAuth {
		t.Errorf("Authorization = %q, want %q (RFC 6749 §2.3.1 basic)", gotAuth, wantAuth)
	}
}

// TestExchangeCode_DefinitiveRejectionNoRetry pins the retry split: a
// token-endpoint ERROR OBJECT is definitive (a rejected code is not
// transient) — exactly one call, and the rune-safe rejection message
// surfaces.
func TestExchangeCode_DefinitiveRejectionNoRetry(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"bad code"}`)
	}))
	defer up.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	m := &ServerMetadata{TokenEndpoint: up.URL}
	_, err := ExchangeCode(context.Background(), client, m, "c", "", "http://127.0.0.1:1/cb", "v", "k")
	if err == nil || !strings.Contains(err.Error(), "invalid_grant: bad code") {
		t.Fatalf("err = %v, want the rune-safe rejection message", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("a definitive rejection must not retry, calls = %d", got)
	}
}

// TestExchangeCode_RetriesTransient5xx pins the other retry arm: a 5xx
// without a JSON error object is transport-grade and retries once to
// success.
func TestExchangeCode_RetriesTransient5xx(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"at-2"}`)
	}))
	defer up.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	m := &ServerMetadata{TokenEndpoint: up.URL}
	toks, err := ExchangeCode(context.Background(), client, m, "c", "", "http://127.0.0.1:1/cb", "v", "k")
	if err != nil {
		t.Fatal(err)
	}
	if toks.AccessToken != "at-2" {
		t.Fatalf("access_token = %q", toks.AccessToken)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("a transient 5xx must retry, calls = %d", got)
	}
}

func TestRefreshTokens(t *testing.T) {
	var gotForm url.Values
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.Form
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"at-3"}`)
	}))
	defer up.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	m := &ServerMetadata{TokenEndpoint: up.URL}
	toks, err := RefreshTokens(context.Background(), client, m, "client-1", "", "rt-stored")
	if err != nil {
		t.Fatal(err)
	}
	if toks.AccessToken != "at-3" {
		t.Fatalf("access_token = %q", toks.AccessToken)
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("refresh_token") != "rt-stored" {
		t.Errorf("grant/refresh = %q/%q", gotForm.Get("grant_type"), gotForm.Get("refresh_token"))
	}
	if gotForm.Get("client_id") != "client-1" {
		t.Errorf("client_id in body = %q", gotForm.Get("client_id"))
	}
}

// TestToken4xxWithoutErrorObjectNeverRetries pins 60f362af: a 4xx token
// response whose body is NOT an RFC 6749 §5.2 error object (a proxy's
// 404 HTML page, a malformed 400 body) is a DEFINITIVE client-class
// answer — retrying cannot change it. The pin drives the public refresh
// path with the real retry budget (tokenExchangeAttempts) and asserts
// the endpoint saw EXACTLY ONE round-trip for 4xx-no-object, while the
// 5xx control row keeps the §8 transient-retry mandate (budget spent).
func TestToken4xxWithoutErrorObjectNeverRetries(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		wantRun int
	}{
		{name: "404-html-no-error-object", status: http.StatusNotFound, body: "<html>gateway route not found</html>", wantRun: 1},
		{name: "400-malformed-no-error-object", status: http.StatusBadRequest, body: "completely not json", wantRun: 1},
		{name: "502-still-retries", status: http.StatusBadGateway, body: "<html>bad gateway</html>", wantRun: tokenExchangeAttempts},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer up.Close()
			client := &http.Client{Timeout: 5 * time.Second}
			m := &ServerMetadata{TokenEndpoint: up.URL}
			_, err := RefreshTokens(context.Background(), client, m, "client-1", "", "rt-stored")
			if err == nil {
				t.Fatal("a non-200 token response must fail the exchange")
			}
			if got := calls.Load(); got != int32(tt.wantRun) {
				t.Fatalf("token endpoint saw %d round-trips, want %d (a 4xx without an OAuth error object must not retry; 5xx retries to budget)", got, tt.wantRun)
			}
		})
	}
}

func TestParseTokenResponse_RejectsErrorObject(t *testing.T) {
	if _, err := ParseTokenResponse([]byte(`{"error":"server_error","error_description":"boom"}`)); err == nil || !strings.Contains(err.Error(), "server_error: boom") {
		t.Fatalf("err = %v, want the rune-safe error-object message", err)
	}
	if _, err := ParseTokenResponse([]byte(`{"token_type":"bearer"}`)); err == nil || !strings.Contains(err.Error(), "no access_token") {
		t.Fatalf("err = %v, want the missing access_token failure", err)
	}
}

// TestParseTokenResponse_FlexibleExpiresIn pins the three expires_in
// behaviors (round-2 L): a STRING value (non-compliant ASs quote it)
// decodes; an OMITTED value keeps the zero time (the caller's no-expiry
// contract); a HOSTILE magnitude clamps instead of overflowing
// time.Duration into a negative — already-expired — value.
func TestParseTokenResponse_FlexibleExpiresIn(t *testing.T) {
	toks, err := ParseTokenResponse([]byte(`{"access_token":"a","expires_in":"3600"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !toks.ExpiresAt.After(time.Now().Add(59 * time.Minute)) {
		t.Fatalf("string expires_in not folded: %v", toks.ExpiresAt)
	}

	toks, err = ParseTokenResponse([]byte(`{"access_token":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !toks.ExpiresAt.IsZero() {
		t.Fatalf("omitted expires_in must stay zero: %v", toks.ExpiresAt)
	}

	toks, err = ParseTokenResponse([]byte(`{"access_token":"a","expires_in":9223372036854775807}`))
	if err != nil {
		t.Fatal(err)
	}
	if toks.ExpiresAt.After(time.Now().Add(11 * 365 * 24 * time.Hour)) {
		t.Fatalf("expires_in must clamp at the 10-year ceiling: %v", toks.ExpiresAt)
	}
	if toks.ExpiresAt.Before(time.Now()) {
		t.Fatalf("the clamp must not invert the expiry: %v", toks.ExpiresAt)
	}
}

// TestFetchResourceMetadataFallthrough pins the candidate walk (round-2
// M): a 200 with an UNPARSEABLE body at the path-inserted candidate (a
// foreign app answering at the well-known path) falls through to the
// NEXT candidate — it does not abort the probe; the root candidate's
// valid document wins.
func TestFetchResourceMetadataFallthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			// 200 at the path-inserted candidate with a foreign body.
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>not metadata</html>"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"https://rs.example"}`))
		}
	}))
	defer srv.Close()

	meta, err := FetchResourceMetadata(context.Background(), srv.Client(), srv.URL+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Resource != "https://rs.example" {
		t.Fatalf("the root candidate must win after the unparseable 200: %+v", meta)
	}
}

func TestResourceWellKnownURLs(t *testing.T) {
	urls, err := ResourceWellKnownURLs("https://mcp.example.com/mcp/v1")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"https://mcp.example.com/.well-known/oauth-protected-resource/mcp/v1",
		"https://mcp.example.com/.well-known/oauth-protected-resource",
	}
	if len(urls) != len(want) {
		t.Fatalf("urls = %v, want %v (RFC 9728 §5: path-inserted then root)", urls, want)
	}
	for i := range want {
		if urls[i] != want[i] {
			t.Errorf("urls[%d] = %s, want %s", i, urls[i], want[i])
		}
	}
	if _, err := ResourceWellKnownURLs("ftp://x"); err == nil {
		t.Error("a non-http scheme must fail")
	}
}

func TestParseResourceMetadata(t *testing.T) {
	m, err := ParseResourceMetadata([]byte(`{"resource":"https://mcp.example.com","authorization_servers":["https://auth.example.com"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Resource != "https://mcp.example.com" || len(m.AuthorizationServers) != 1 {
		t.Fatalf("metadata = %+v", m)
	}
	if _, err := ParseResourceMetadata([]byte(`{"authorization_servers":["x"]}`)); err == nil {
		t.Fatal("a metadata document without resource must fail (RFC 9728 §3.3 REQUIRED)")
	}
}
