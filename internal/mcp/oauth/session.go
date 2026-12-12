package oauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nenya/internal/util"
)

// authorizeWaitTimeout bounds the loopback wait for the operator's browser
// to complete the authorization: the session fails closed after it (the
// wiring logs the URL, so the operator can retry; 409/2b adds the needs_auth
// state machinery around this).
const authorizeWaitTimeout = 5 * time.Minute

// sealKeyMinBytes is the smallest acceptable seal key: an AES-256-GCM key.
const sealKeyMinBytes = 32

// SessionConfig arms one MCP server's OAuth session (7915dcf5 part 2a).
// ServerURL is the protected resource whose host anchors discovery;
// RedirectURI is the loopback redirect the authorization code lands on
// (port 0 binds an ephemeral listener); Store persists the sealed tokens
// keyed by ServerURL; OnAuthorizeURL surfaces the authorize URL before the
// loopback wait (the production wiring logs it at WARN — the operator's
// browser completes the flow).
type SessionConfig struct {
	ServerURL      string
	ClientID       string // pre-registered; empty → dynamic registration
	ClientSecret   string // the pre-registered client's resolved secret
	Scopes         []string
	RedirectURI    string
	Store          *SealedTokenStore
	HTTPClient     *http.Client
	Logger         *slog.Logger
	OnAuthorizeURL func(authorizeURL string)
}

// Session drives one MCP server's OAuth lifecycle end to end: RFC 9728 /
// RFC 8414 discovery, dynamic client registration when no client_id is
// pre-configured, sealed-token reuse, and — when the store holds no tokens —
// the RFC 8252 loopback authorization-code flow with PKCE S256 and
// anti-CSRF state. Slice boundary (409, part 2b): proactive refresh,
// single-flight refresh, dead-grant fencing and the needs_auth state
// machine; a session whose tokens go stale mid-flight keeps serving
// Bearer() until the transport's fail-closed 401 classification surfaces.
type Session struct {
	cfg    SessionConfig
	tokens *StoredTokens
	mu     sync.Mutex
}

// NewSession validates the armed configuration without touching the
// network: discovery and authorization happen in EnsureAuthorized.
func NewSession(cfg SessionConfig) (*Session, error) {
	if cfg.ServerURL == "" {
		return nil, fmt.Errorf("oauth session requires the MCP server URL")
	}
	if cfg.RedirectURI == "" {
		return nil, fmt.Errorf("oauth session requires the loopback redirect URI")
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("oauth session requires the sealed token store")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Session{cfg: cfg}, nil
}

// EnsureAuthorized makes the session ready to serve bearer tokens: stored
// tokens win (seal-key access is the operator's prior grant); otherwise the
// flow runs — discovery, dynamic registration when needed, the loopback
// authorize, the code exchange, the sealed save. It fails closed with an
// explicit error when the flow cannot complete (no operator visit, AS
// unreachable, exchange refused) — the transport must never degrade into an
// unauthenticated request for an OAuth-armed server (NENYA-183's contract).
func (s *Session) EnsureAuthorized(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens != nil && s.tokens.AccessToken != "" {
		return nil
	}
	if tok, err := s.cfg.Store.Load(s.cfg.ServerURL); err == nil && tok.AccessToken != "" {
		s.tokens = &tok
		return nil
	} else if err != nil && !errors.Is(err, ErrNoTokens) {
		// A store the seal key cannot open (or a corrupt file) must not
		// silently degrade into a fresh interactive grant: fail closed.
		return fmt.Errorf("reading the sealed token store: %w", err)
	}

	meta, err := FetchServerMetadata(ctx, s.cfg.HTTPClient, s.cfg.ServerURL)
	if err != nil {
		return fmt.Errorf("oauth discovery for %s: %w", s.cfg.ServerURL, err)
	}
	clientID, clientSecret := s.cfg.ClientID, s.cfg.ClientSecret
	if clientID == "" {
		if meta.RegistrationEndpoint == "" {
			return fmt.Errorf("no pre-registered client_id and the authorization server publishes no registration endpoint")
		}
		clientID, clientSecret, err = s.registerClient(ctx, meta)
		if err != nil {
			return fmt.Errorf("dynamic client registration: %w", err)
		}
	}

	tokens, err := s.runAuthorizeFlow(ctx, meta, clientID, clientSecret)
	if err != nil {
		return err
	}
	s.tokens = tokens
	return nil
}

// runAuthorizeFlow carries the interactive half of the session: the
// loopback bind, the PKCE-backed authorize URL (surfaced to the operator),
// the code await, the exchange, and the sealed save. Extracted from
// EnsureAuthorized for the complexity gate — the session pins bind it end
// to end (TestSessionEndToEndAuthorize exercises every step; the
// fail-closed pin exercises its error surface).
func (s *Session) runAuthorizeFlow(ctx context.Context, meta *ServerMetadata, clientID, clientSecret string) (*StoredTokens, error) {
	listener, err := StartLoopbackRedirect(s.cfg.RedirectURI)
	if err != nil {
		return nil, fmt.Errorf("binding the loopback redirect listener: %w", err)
	}
	defer listener.Close()

	verifier, err := NewCodeVerifier()
	if err != nil {
		return nil, fmt.Errorf("PKCE verifier: %w", err)
	}
	state, err := NewState()
	if err != nil {
		return nil, fmt.Errorf("anti-CSRF state: %w", err)
	}
	scopes := s.cfg.Scopes
	if len(scopes) == 0 {
		scopes = meta.ScopesSupported
	}
	authorizeURL, err := AuthorizeURL(meta, clientID, listener.RedirectURI(), verifier, state, scopes)
	if err != nil {
		return nil, fmt.Errorf("authorizing: %w", err)
	}
	// The operator (or the wiring's log) completes the flow from here.
	if s.cfg.OnAuthorizeURL != nil {
		s.cfg.OnAuthorizeURL(authorizeURL)
	}
	s.cfg.Logger.Warn("MCP OAuth: visit the authorization URL to grant access",
		"server", s.cfg.ServerURL, "authorize_url", authorizeURL)

	code, err := listener.AwaitCode(ctx, state, authorizeWaitTimeout)
	if err != nil {
		return nil, fmt.Errorf("awaiting the authorization code (the flow must complete in a browser): %w", err)
	}
	tokens, err := ExchangeCode(ctx, s.cfg.HTTPClient, meta, clientID, clientSecret, listener.RedirectURI(), verifier, code)
	if err != nil {
		return nil, fmt.Errorf("code exchange: %w", err)
	}
	tokens.ClientID = clientID
	if err := s.cfg.Store.Save(s.cfg.ServerURL, *tokens); err != nil {
		return nil, fmt.Errorf("sealing the tokens: %w", err)
	}
	return tokens, nil
}

// registerClient runs the RFC 7591 dynamic registration round-trip: the
// only outbound dispatch slice 2 adds, so it carries the standard transient
// retry (AGENTS §8).
func (s *Session) registerClient(ctx context.Context, meta *ServerMetadata) (string, string, error) {
	req := RegistrationRequest{
		ClientName:    "nenya-mcp-gateway",
		RedirectURIs:  []string{s.cfg.RedirectURI},
		GrantTypes:    []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"},
	}
	body, err := req.Marshal()
	if err != nil {
		return "", "", fmt.Errorf("registration payload: %w", err)
	}
	var resp *RegistrationResponse
	err = util.DoWithRetry(ctx, 3, func() error {
		httpReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, meta.RegistrationEndpoint, strings.NewReader(string(body)))
		if rerr != nil {
			return rerr
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpResp, derr := s.cfg.HTTPClient.Do(httpReq)
		if derr != nil {
			return derr
		}
		defer func() { _ = httpResp.Body.Close() }()
		if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
			return fmt.Errorf("registration endpoint answered %d", httpResp.StatusCode)
		}
		raw, rerr := io.ReadAll(io.LimitReader(httpResp.Body, 1<<16))
		if rerr != nil {
			return rerr
		}
		resp, err = ParseRegistrationResponse(raw)
		return err
	})
	if err != nil {
		return "", "", err
	}
	return resp.ClientID, resp.ClientSecret, nil
}

// Bearer reports the current access token for transport injection.
func (s *Session) Bearer() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil || s.tokens.AccessToken == "" {
		return "", false
	}
	return s.tokens.AccessToken, true
}

// ResolveSealKey resolves the token store's seal key from a secret
// REFERENCE (part 2's NENYA-166 semantics) and applies the AES-256 floor.
func ResolveSealKey(ctx context.Context, ref string) ([]byte, error) {
	value, err := ResolveSecretRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sealKeyBytes(value, ref)
}

// ResolveSecretRef resolves a secret reference (env:/file: only — an inline
// value is refused outright: it would sit in the config file beside the
// material it protects) to its non-empty resolved bytes, bounded by ctx (a
// blocking FIFO takes the deadline instead of wedging the wiring; the read
// goroutine is documented fire-and-forget). The wiring re-resolves on every
// session construction, so config reloads stay continuous (409/2b adds the
// explicit reload-continuity guard).
func ResolveSecretRef(ctx context.Context, ref string) (string, error) {
	switch {
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		if name == "" {
			return "", fmt.Errorf("secret env reference carries no variable name")
		}
		value := os.Getenv(name)
		if value == "" {
			return "", fmt.Errorf("secret %s resolves to an empty value", ref)
		}
		return value, nil
	case strings.HasPrefix(ref, "file:"):
		path := strings.TrimPrefix(ref, "file:")
		if path == "" {
			return "", fmt.Errorf("secret file reference carries no path")
		}
		type readResult struct {
			data []byte
			err  error
		}
		ch := make(chan readResult, 1)
		go func() {
			rd, rerr := os.ReadFile(path)
			ch <- readResult{rd, rerr}
		}()
		var data []byte
		var err error
		select {
		case r := <-ch:
			data, err = r.data, r.err
		case <-ctx.Done():
			return "", fmt.Errorf("reading the secret file %s: %w (bounded read; the file read continues detached)", path, ctx.Err())
		}
		if err != nil {
			return "", fmt.Errorf("reading the secret file %s: %w", path, err)
		}
		value := strings.TrimRight(string(data), "\r\n")
		if value == "" {
			return "", fmt.Errorf("secret file %s resolves to an empty value", ref)
		}
		return value, nil
	case ref == "":
		return "", fmt.Errorf("secret reference is empty")
	default:
		return "", fmt.Errorf("secret must be an env:/file: reference, never an inline value")
	}
}

// sealKeyBytes applies the fail-closed floor: present and at least one
// AES-256 key long.
func sealKeyBytes(value, source string) ([]byte, error) {
	if value == "" {
		return nil, fmt.Errorf("seal key %s resolves to an empty value", source)
	}
	if len(value) < sealKeyMinBytes {
		return nil, fmt.Errorf("seal key %s resolves to %d bytes, below the %d-byte AES-256 floor", source, len(value), sealKeyMinBytes)
	}
	return []byte(value), nil
}
