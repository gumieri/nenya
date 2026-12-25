package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nenya/internal/util"
)

// tokenExchangeAttempts is the transient-error retry budget for the
// token-endpoint POSTs (the AGENTS §8 mandate: outbound token POSTs
// retry — a TLS handshake timeout or a 5xx must not kill a flow that
// already succeeded through authorization). A token-endpoint ERROR
// OBJECT is definitive and never retries.
const tokenExchangeAttempts = 3

// maxErrorBytes caps rendered error messages (rune-safe — see
// truncateRuneSafe).
const maxErrorBytes = 200

// truncateRuneSafe cuts a message to max bytes WITHOUT splitting a
// multi-byte rune (a byte cut would produce invalid UTF-8 in error
// text) and appends an ellipsis when trimmed. Shared by the DCR and
// token-endpoint error renderers.
func truncateRuneSafe(msg string, max int) string {
	if len(msg) <= max {
		return msg
	}
	cut := msg[:max]
	// Strip any split multi-byte rune: continuation bytes AND a lead
	// byte whose continuation was cut (the lead alone is invalid UTF-8).
	for len(cut) > 0 && cut[len(cut)-1]&0x80 != 0 {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// flexibleSeconds decodes expires_in as a JSON number or a numeric
// string (non-compliant authorization servers quote it).
func flexibleSeconds(raw json.RawMessage) (int64, error) {
	var secs int64
	if err := json.Unmarshal(raw, &secs); err == nil {
		return secs, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("decoding expires_in: %w", err)
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("token response carries an unparsable expires_in: %s", truncateRuneSafe(s, 60))
	}
	return secs, nil
}

// foldExpiresIn folds expires_in into the absolute ExpiresAt.
// Non-compliant ASs send it as a STRING — accept both; a value whose
// Duration would overflow clamps to a 10-year ceiling (a negative
// ExpiresAt would read as already-expired and loop refreshes).
func foldExpiresIn(raw json.RawMessage, t *StoredTokens) error {
	if len(raw) == 0 {
		return nil
	}
	secs, err := flexibleSeconds(raw)
	if err != nil {
		return err
	}
	if secs > 0 {
		const maxSecs = int64(10*365) * 24 * 3600
		if secs > maxSecs {
			secs = maxSecs
		}
		t.ExpiresAt = time.Now().Add(time.Duration(secs) * time.Second)
	}
	return nil
}

// tokenErrorOf extracts an RFC 6749 §5.2 error object (ok=true) with a
// rune-safe truncated message.
// TokenRejectedError is the RFC 6749 §5.2 error object the token
// endpoint returned — a DEFINITIVE rejection (tokenPOST stops retrying
// on it). Code is the OAuth error code (e.g. invalid_grant); the
// refresh lifecycle fences via IsFenceWorthyRefreshRejection
// (invalid_grant and invalid_scope — NENYA-485).
type TokenRejectedError struct {
	Code        string
	Description string
}

func (e *TokenRejectedError) Error() string {
	if e.Description == "" {
		return "token endpoint rejected: " + e.Code
	}
	return "token endpoint rejected: " + e.Code + ": " + e.Description
}

// tokenErrorOf extracts the RFC 6749 §5.2 error object's code and
// description from a token-endpoint body, normalizing the legacy "code"
// field spelling some providers return instead of "error" (NENYA-485).
// ok=false means the body is not a definitive rejection (the caller
// retries transient shapes).
func tokenErrorOf(body []byte) (code, desc string, ok bool) {
	var probe struct {
		Error            string          `json:"error"`
		ErrorDescription string          `json:"error_description"`
		Code             json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return "", "", false
	}
	code = probe.Error
	if code == "" {
		// Legacy spelling: consult "code" only when it decodes to a
		// non-empty string — a numeric code (a proxy's HTTP status echo)
		// must not poison the RFC field's classification (round-1 MINOR:
		// a typed string field made a hybrid body fail the whole probe).
		var legacy string
		if jerr := json.Unmarshal(probe.Code, &legacy); jerr == nil && legacy != "" {
			code = legacy
		}
	}
	if code == "" {
		return "", "", false
	}
	if probe.ErrorDescription != "" {
		return code, truncateRuneSafe(probe.ErrorDescription, maxErrorBytes), true
	}
	return code, "", true
}

// IsFenceWorthyRefreshRejection reports whether a token-endpoint rejection
// code definitively kills the grant (NENYA-485): invalid_grant (RFC 6749
// §5.2 — revoked, expired, or rotated) and invalid_scope — fenced-with-
// reauth, because a grant whose scope can no longer be satisfied has no
// refresh path; re-authorization is the only recovery. Everything else
// (invalid_request, invalid_client, slow_down, ...) stays
// transient-classified.
func IsFenceWorthyRefreshRejection(code string) bool {
	switch code {
	case "invalid_grant", "invalid_scope":
		return true
	}
	return false
}

// validateAuthorizeInputs checks the flow's mandatory inputs and the
// RFC 7636 §4.1 verifier shape (43-128 unreserved chars — a
// mis-generated verifier would round-trip a useless challenge).
func validateAuthorizeInputs(m *ServerMetadata, clientID, redirectURI, verifier, state string) error {
	if m == nil || m.AuthorizationEndpoint == "" {
		return fmt.Errorf("authorization endpoint missing from server metadata")
	}
	if clientID == "" {
		return fmt.Errorf("authorization requires a client_id")
	}
	if redirectURI == "" {
		return fmt.Errorf("authorization requires a redirect_uri")
	}
	if verifier == "" {
		return fmt.Errorf("authorization requires a PKCE verifier")
	}
	if err := validateVerifier(verifier); err != nil {
		return err
	}
	if state == "" {
		return fmt.Errorf("authorization requires an anti-CSRF state")
	}
	return nil
}

// validateVerifier checks the RFC 7636 §4.1 verifier shape (43-128
// unreserved chars — a mis-generated verifier would round-trip a
// useless challenge).
func validateVerifier(verifier string) error {
	if len(verifier) < 43 || len(verifier) > 128 {
		return fmt.Errorf("the PKCE verifier must be 43-128 chars (RFC 7636 §4.1), got %d", len(verifier))
	}
	for _, r := range verifier {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' || r == '~' {
			continue
		}
		return fmt.Errorf("the PKCE verifier carries a character outside the RFC 7636 §4.1 unreserved set: %q", r)
	}
	return nil
}

// AuthorizeURL builds the authorization-server redirect target for the
// authorization-code flow with PKCE (RFC 6749 §4.1 + RFC 7636 §4.3):
// response_type=code, the S256 code challenge, the anti-CSRF state, and
// the loopback redirect. scope is omitted when empty (the server then
// applies its default). An empty authorization endpoint, or an empty
// client/state/verifier/redirect, fails before any redirect is issued.
// The PKCE VERIFIER never travels — only its S256 challenge.
func AuthorizeURL(m *ServerMetadata, clientID, redirectURI, verifier, state string, scopes []string) (string, error) {
	if err := validateAuthorizeInputs(m, clientID, redirectURI, verifier, state); err != nil {
		return "", err
	}
	u, aerr := url.Parse(m.AuthorizationEndpoint)
	if aerr != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("authorization endpoint must be an absolute http(s) URL, got %q", m.AuthorizationEndpoint)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("code_challenge", ChallengeS256(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ParseTokenResponse decodes an RFC 6749 §5.1 token response into the
// storable shape: access_token is mandatory, expires_in (seconds) folds
// into the absolute ExpiresAt (the zero time when the server omits it),
// and refresh_token is optional (a refresh response WITHOUT one means
// the server rotates nothing — the caller keeps the stored token). A
// JSON error object (RFC 6749 §5.2) fails with the rune-safe truncated
// description.
func ParseTokenResponse(body []byte) (*StoredTokens, error) {
	if code, desc, ok := tokenErrorOf(body); ok {
		return nil, &TokenRejectedError{Code: code, Description: desc}
	}
	var raw struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token,omitempty"`
		ExpiresIn    json.RawMessage `json:"expires_in,omitempty"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decoding token response: %w", err)
	}
	if raw.AccessToken == "" {
		return nil, fmt.Errorf("token response carries no access_token")
	}
	t := &StoredTokens{
		AccessToken:  raw.AccessToken,
		RefreshToken: raw.RefreshToken,
	}
	if err := foldExpiresIn(raw.ExpiresIn, t); err != nil {
		return nil, err
	}
	return t, nil
}

// ExchangeCode trades the authorization code for tokens at the token
// endpoint (RFC 6749 §4.1.3): the PKCE verifier proof, the loopback
// redirect echoed, and — for a confidential client — the secret via
// BASIC auth (the id also stays in the body; RFC 6749 §2.3.1).
// Transient transport failures and 5xx retry (§8 mandate); a
// token-endpoint ERROR OBJECT is definitive and never retries, and a
// 4xx WITHOUT one is definitive too (60f362af — never retried).
func ExchangeCode(ctx context.Context, client *http.Client, m *ServerMetadata, clientID, clientSecret, redirectURI, verifier, code string) (*StoredTokens, error) {
	if m == nil || m.TokenEndpoint == "" {
		return nil, fmt.Errorf("token endpoint missing from server metadata")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	}
	return tokenPOST(ctx, client, m.TokenEndpoint, clientID, clientSecret, form)
}

// RefreshTokens trades a refresh token for fresh tokens (RFC 6749 §6).
// The caller merges: a response WITHOUT refresh_token keeps the stored
// one (rotation is optional per grant).
func RefreshTokens(ctx context.Context, client *http.Client, m *ServerMetadata, clientID, clientSecret, refreshToken string) (*StoredTokens, error) {
	if m == nil || m.TokenEndpoint == "" {
		return nil, fmt.Errorf("token endpoint missing from server metadata")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}
	return tokenPOST(ctx, client, m.TokenEndpoint, clientID, clientSecret, form)
}

// tokenPOST performs one retrying token-endpoint exchange. A nil
// client is rejected — the caller owns its timeouts (a hung token
// exchange would wedge the whole flow); the wiring slice gates the
// client's construction. Retry classes: transport errors and 5xx retry
// to the budget; a response with an RFC 6749 §5.2 error object is
// definitive (parsed, never retried); a 4xx WITHOUT an error object is
// definitive too (60f362af — PermanentError stops the budget at the
// first answer, since retrying a client-class response cannot change
// it).
func tokenPOST(ctx context.Context, client *http.Client, endpoint, clientID, clientSecret string, form url.Values) (*StoredTokens, error) {
	if client == nil {
		return nil, fmt.Errorf("token exchange requires an HTTP client with explicit timeouts")
	}
	var body []byte
	err := util.DoWithRetry(ctx, tokenExchangeAttempts, func() error {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if rerr != nil {
			return rerr
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		if clientSecret != "" {
			req.SetBasicAuth(clientID, clientSecret)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			return derr
		}
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			return rerr
		}
		if resp.StatusCode != http.StatusOK {
			if _, _, isErrObj := tokenErrorOf(b); isErrObj {
				// Definitive rejection (bad verifier/code/credentials):
				// hand the body to the parser and stop retrying.
				body = b
				return nil
			}
			err := fmt.Errorf("token endpoint %d: %s", resp.StatusCode, truncateRuneSafe(strings.TrimSpace(string(b)), 120))
			if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < 500 {
				// 60f362af: a 4xx WITHOUT an OAuth error object is still a
				// definitive client-class answer (a proxy's 404 HTML page,
				// a malformed 400 body) — retrying cannot change it.
				// PermanentError stops DoWithRetry immediately; 5xx and
				// other classes keep the §8 transient-retry mandate.
				return &util.PermanentError{Err: err}
			}
			return err
		}
		body = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ParseTokenResponse(body)
}
