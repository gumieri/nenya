package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// tokenErrorOf extracts an RFC 6749 §5.2 error object (ok=true) with a
// rune-safe truncated message.
func tokenErrorOf(body []byte) (string, bool) {
	var probe struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || probe.Error == "" {
		return "", false
	}
	msg := probe.Error
	if probe.ErrorDescription != "" {
		msg = probe.Error + ": " + probe.ErrorDescription
	}
	return truncateRuneSafe(msg, maxErrorBytes), true
}

// AuthorizeURL builds the authorization-server redirect target for the
// authorization-code flow with PKCE (RFC 6749 §4.1 + RFC 7636 §4.3):
// response_type=code, the S256 code challenge, the anti-CSRF state, and
// the loopback redirect. scope is omitted when empty (the server then
// applies its default). An empty authorization endpoint, or an empty
// client/state/verifier/redirect, fails before any redirect is issued.
// The PKCE VERIFIER never travels — only its S256 challenge.
func AuthorizeURL(m *ServerMetadata, clientID, redirectURI, verifier, state string, scopes []string) (string, error) {
	if m == nil || m.AuthorizationEndpoint == "" {
		return "", fmt.Errorf("authorization endpoint missing from server metadata")
	}
	if clientID == "" {
		return "", fmt.Errorf("authorization requires a client_id")
	}
	if redirectURI == "" {
		return "", fmt.Errorf("authorization requires a redirect_uri")
	}
	if verifier == "" {
		return "", fmt.Errorf("authorization requires a PKCE verifier")
	}
	if state == "" {
		return "", fmt.Errorf("authorization requires an anti-CSRF state")
	}
	u, err := url.Parse(m.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("parsing authorization endpoint: %w", err)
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
	if msg, ok := tokenErrorOf(body); ok {
		return nil, fmt.Errorf("token endpoint rejected: %s", msg)
	}
	var raw struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token,omitempty"`
		ExpiresIn    int64  `json:"expires_in,omitempty"`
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
	if raw.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().Add(time.Duration(raw.ExpiresIn) * time.Second)
	}
	return t, nil
}

// ExchangeCode trades the authorization code for tokens at the token
// endpoint (RFC 6749 §4.1.3): the PKCE verifier proof, the loopback
// redirect echoed, and — for a confidential client — the secret via
// BASIC auth (the id also stays in the body; RFC 6749 §2.3.1).
// Transient transport failures and 5xx retry (§8 mandate); a
// token-endpoint ERROR OBJECT is definitive and never retries.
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

// tokenPOST performs one retrying token-endpoint exchange. The client
// must carry explicit timeouts (the default client is rejected — a
// hung token exchange would wedge the whole flow).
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
			if _, isErrObj := tokenErrorOf(b); isErrObj {
				// Definitive rejection (bad verifier/code/credentials):
				// hand the body to the parser and stop retrying.
				body = b
				return nil
			}
			return fmt.Errorf("token endpoint %d", resp.StatusCode)
		}
		body = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ParseTokenResponse(body)
}
