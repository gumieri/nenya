package oauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nenya/internal/util"
)

// AuthorizeWaitTimeout bounds the loopback wait for the operator's browser
// to complete the authorization: the session fails closed after it. The
// wiring grants the interactive grant a window of exactly this length —
// it cannot ride the boot/reload context, which is bounded far shorter
// (review round 1, finding 1); 409/2b adds the needs_auth state machinery
// around this.
const AuthorizeWaitTimeout = 5 * time.Minute

// sealKeyMinBytes is the smallest acceptable seal key: an AES-256-GCM key.
const sealKeyMinBytes = 32

// ErrNeedsAuth reports that an OAuth-armed session holds NO usable tokens
// and the interactive grant has not run. EnsureAuthorized — the boot/reload
// fast path — returns it wrapped whenever the store is empty; the
// completion is Session.Authorize, which the wiring runs OUT of the
// boot-critical path with a dedicated AuthorizeWaitTimeout window (review
// round 1, finding 1: a browser flow can never fit a bounded boot context).
// Callers classify it with errors.Is; it never authorizes an
// unauthenticated dispatch (NENYA-183's contract).
var ErrNeedsAuth = errors.New("oauth: interactive authorization required")

// ErrGrantPending reports that ANOTHER grant for the same server URL is
// already in flight process-wide (review round 2, finding 1): a reload
// re-arming a server mid-grant, or a second armed server sharing the
// resource, must not run a second consent — the caller waits for the
// sibling's tokens instead.
var ErrGrantPending = errors.New("oauth: a grant is already in flight for this server")

// grantMu / grantSlots are the process-wide single-flight registry keyed
// by server URL: one interactive grant per server at a time, across
// gateway generations and session instances.
var (
	grantMu    sync.Mutex
	grantSlots = map[string]struct{}{}
)

// GrantPending reports whether a grant slot is currently held for
// serverURL. The gateway's sibling watcher uses it as the death signal
// (review round 3, finding 4): a freed slot with no tokens stored means
// the slot-holder ended without settling and its printed URL is dead.
func GrantPending(serverURL string) bool {
	grantMu.Lock()
	defer grantMu.Unlock()
	_, ok := grantSlots[serverURL]
	return ok
}

// beginGrant claims the grant slot for serverURL, reporting whether the
// caller won it.
func beginGrant(serverURL string) bool {
	grantMu.Lock()
	defer grantMu.Unlock()
	if _, ok := grantSlots[serverURL]; ok {
		return false
	}
	grantSlots[serverURL] = struct{}{}
	return true
}

// endGrant releases the grant slot.
func endGrant(serverURL string) {
	grantMu.Lock()
	defer grantMu.Unlock()
	delete(grantSlots, serverURL)
}

// SessionConfig arms one MCP server's OAuth session (7915dcf5 part 2a).
// ServerURL is the protected resource whose host anchors discovery;
// RedirectURI is the loopback redirect the authorization code lands on
// (port 0 binds an ephemeral listener); Store persists the sealed tokens
// keyed by ServerURL; OnAuthorizeURL surfaces the authorize URL before the
// loopback wait (the production wiring logs it at WARN — the operator's
// browser completes the flow). HTTPClient is REQUIRED and carries
// caller-owned timeouts (the wiring passes a bounded client), mirroring
// tokenPOST's stance.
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
// anti-CSRF state. The contract splits in two (review round 1, finding 1):
// EnsureAuthorized is the NON-interactive fast path (stored tokens or
// ErrNeedsAuth — it never blocks on the operator); Authorize carries the
// interactive grant. Slice boundary (409, part 2b): proactive refresh,
// single-flight refresh, dead-grant fencing and the needs_auth state
// machine; a session whose tokens go stale mid-flight keeps serving
// Bearer() until the transport's fail-closed 401 classification surfaces.
type Session struct {
	cfg    SessionConfig
	tokens *StoredTokens
	mu     sync.Mutex

	// refreshMu serializes token refreshes per session (409's
	// single-flight): concurrent Refresh callers coalesce into ONE
	// token-endpoint call, and Bearer NEVER takes this lock — the stale
	// token keeps serving during a refresh (the mu-held shape stays
	// first-grant-only, per the 2a review constraint).
	refreshMu sync.Mutex
	// fenced marks a DEFINITIVELY revoked refresh grant (invalid_grant):
	// the refresh token was cleared, the access token keeps serving, and
	// later Refresh calls refuse without a round-trip until a fresh
	// Authorize clears the fence.
	fenced bool
	// fencePersistFailures counts fence-path token-persistence failures
	// (NENYA-485): a shutdown racing a rotation can leave a half-rotated
	// stored grant — the count is the operator-visible surface.
	fencePersistFailures atomic.Uint64
	// lastRefresh stamps the last COMPLETED attempt (success or
	// failure) for the single-flight contract: a caller that entered
	// BEFORE the attempt completed adopts its outcome without a second
	// round-trip; lastRefreshErr carries that outcome.
	lastRefresh    time.Time
	lastRefreshErr error
	// refreshInFlight dedups the opportunistic kicks (RefreshIfDue) so a
	// hot bearer hook spawns at most one background refresh.
	refreshInFlight atomic.Bool
}

// NewSession validates the armed configuration without touching the
// network: discovery and authorization happen in Authorize; the boot/reload
// fast path is EnsureAuthorized.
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
		// No http.DefaultClient fallback (AGENTS §4): discovery, DCR and
		// the exchange must ride caller-owned timeouts, the same stance
		// tokenPOST takes.
		return nil, fmt.Errorf("oauth session requires an HTTP client with caller-owned timeouts")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Session{cfg: cfg}, nil
}

// EnsureAuthorized makes the session ready to serve bearer tokens from
// tokens ALREADY held: the in-memory copy wins, then the sealed store.
// It never touches the network and never blocks on the operator — a bare
// session returns ErrNeedsAuth wrapped (the interactive completion is
// Authorize, which the wiring runs out of the boot-critical path with a
// dedicated AuthorizeWaitTimeout window). A store the seal key cannot
// open fails closed instead of silently proceeding to a fresh grant.
// The ctx parameter is accepted for signature stability — 409/2b's
// token revalidation will consume it.
func (s *Session) EnsureAuthorized(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureAuthorizedLocked()
}

// ServerURL returns the session's MCP server URL — the identity the
// process-wide grant registry and the interned token store key on.
func (s *Session) ServerURL() string { return s.cfg.ServerURL }

// ErrGrantFenced reports that the session holds NO usable refresh
// grant: a refresh grant DEFINITIVELY revoked by the authorization
// server (RFC 6749 §5.2 invalid_grant — the refresh token was cleared
// so it is never re-posted, while a still-valid access token keeps
// serving until its natural 401), or an access-token-only session
// (the persisted fence re-encountered after a restart, or a grant that
// never carried a refresh token). In both cases re-authorization is
// the only recovery: Refresh refuses without a round-trip, the wiring
// surfaces needs_auth (part 2b) instead of retrying, and a fresh
// Authorize clears the fence.
var ErrGrantFenced = errors.New("oauth: no usable refresh grant (fenced or never issued)")

// refreshMargin is how close to expiry the opportunistic
// refresh-before-expiry (RefreshIfDue) kicks in; Bearer itself never
// blocks or waits.
const refreshMargin = 5 * time.Minute

// Refresh trades the stored refresh token for fresh tokens (RFC 6749
// §6) under the per-session refresh lock: concurrent callers coalesce
// into ONE token-endpoint call — the winner rotates, losers that queued
// behind a COMPLETED rotation return without a second call — and
// Bearer serves the STALE token throughout (the session mutex is never
// held across the endpoint round-trip). The rotation persists to the
// sealed store so a reload sees it; a rotated refresh_token replaces
// the stored one, a response without one keeps it. Classification: a
// definitive invalid_grant FENCES the grant (refresh token cleared —
// never re-posted — access token kept; ErrGrantFenced); any transient
// failure (network, 5xx, other error objects) leaves the credential
// intact and unfenced — a later Refresh re-attempts.
func (s *Session) Refresh(ctx context.Context) error {
	entered := time.Now()
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	fenced := s.fenced
	var refresh, clientID string
	if s.tokens != nil {
		refresh = s.tokens.RefreshToken
		clientID = s.tokens.ClientID
	}
	s.mu.Unlock()
	if fenced {
		return fmt.Errorf("%w: the refresh grant was revoked", ErrGrantFenced)
	}
	// Single-flight coalescing: a caller that entered BEFORE a
	// sibling's completed attempt adopts that attempt's OUTCOME
	// (success or failure) without a second round-trip — exactly one
	// endpoint call per contention burst; a caller that entered after
	// the attempt runs its own.
	if !s.lastRefresh.IsZero() && entered.Before(s.lastRefresh) {
		return s.lastRefreshErr
	}
	if refresh == "" {
		// An access-token-only session (the persisted fence
		// re-encountered after a restart, or a grant that never
		// carried a refresh token) cannot refresh: re-authorization
		// is required. Classified as the fence so the gateway surfaces
		// needs_auth instead of a doomed cooldown cycle (review round
		// 1, finding 2) — refused before any network I/O.
		return fmt.Errorf("%w: the session holds no refresh token", ErrGrantFenced)
	}
	if clientID == "" {
		clientID = s.cfg.ClientID
	}
	meta, err := FetchServerMetadataForResource(ctx, s.cfg.HTTPClient, s.cfg.ServerURL)
	if err != nil {
		err = fmt.Errorf("refresh discovery: %w", err)
		s.lastRefresh, s.lastRefreshErr = time.Now(), err
		return err
	}
	fresh, err := RefreshTokens(ctx, s.cfg.HTTPClient, meta, clientID, s.cfg.ClientSecret, refresh)
	if err != nil {
		var rejected *TokenRejectedError
		if errors.As(err, &rejected) && IsFenceWorthyRefreshRejection(rejected.Code) {
			if ferr := s.fenceStaleGrant(refresh, err); ferr != nil {
				return ferr
			}
			// Superseded by a sibling's fresh grant (see
			// fenceStaleGrant): the stale rejection surfaces
			// transient-classified below.
		}
		err = fmt.Errorf("refreshing tokens: %w", err)
		s.lastRefresh, s.lastRefreshErr = time.Now(), err
		return err
	}
	// Merge (flow.go's documented semantics): a response WITHOUT
	// refresh_token keeps the stored one; ClientID is ours.
	s.mu.Lock()
	merged := *fresh
	if merged.RefreshToken == "" {
		merged.RefreshToken = refresh
	}
	merged.ClientID = clientID
	s.tokens = &merged
	s.mu.Unlock()
	if s.storeRefreshUnchanged(refresh) {
		if err := s.persistTokens(); err != nil {
			err = fmt.Errorf("refreshing tokens: %w", err)
			s.lastRefresh, s.lastRefreshErr = time.Now(), err
			return err
		}
	}
	// else: a sibling landed a fresher grant mid-flight — keep this
	// rotation in-memory for THIS generation but do not clobber the
	// store (the same stale-persist hazard as the fence path).
	s.lastRefresh, s.lastRefreshErr = time.Now(), nil
	return nil
}

// storeRefreshUnchanged reports whether the sealed store still holds
// the refresh token THIS attempt posted — i.e. no sibling generation
// landed a fresher grant while the round-trip was in flight (review
// round 1, finding 3). A missing or unreadable store counts as
// unchanged (nothing known to clobber).
func (s *Session) storeRefreshUnchanged(posted string) bool {
	tok, err := s.cfg.Store.Load(s.cfg.ServerURL)
	if err != nil {
		return true
	}
	return tok.RefreshToken == posted || tok.RefreshToken == ""
}

// fenceStaleGrant latches the fence for THIS session's dead grant and
// persists the cleared refresh token — unless a sibling generation
// landed a fresher grant while the round-trip ran (the store-unchanged
// guard, review round 1, finding 3): then the fresh grant is
// authoritative and NEITHER the store is clobbered NOR the fence
// latched. Returns the classified fence error, or nil when superseded
// (the caller surfaces the stale rejection transient-classified; the
// draining generation dies with its stale in-memory tokens).
func (s *Session) fenceStaleGrant(posted string, cause error) error {
	if !s.storeRefreshUnchanged(posted) {
		return nil
	}
	s.mu.Lock()
	if s.tokens != nil {
		s.tokens.RefreshToken = ""
	}
	s.fenced = true
	s.mu.Unlock()
	err := fmt.Errorf("%w: %w", ErrGrantFenced, cause)
	s.lastRefresh, s.lastRefreshErr = time.Now(), err
	// NENYA-485: the persist is the fence's durability — a failure here
	// (a shutdown racing the rotation) can leave a half-rotated stored
	// grant. Surface it loudly instead of dropping it best-effort: the
	// fence still latches in memory and the fence error still returns.
	if perr := s.persistTokens(); perr != nil {
		s.fencePersistFailures.Add(1)
		slog.Warn("oauth: fence-path token persistence failed; a shutdown may leave a half-rotated stored grant",
			"server", s.cfg.ServerURL, "err", perr)
	}
	return err
}

// FencePersistFailures reports how many fence-path token persistences have
// failed since session creation (NENYA-485) — a nonzero count means a
// shutdown may have left a half-rotated stored grant behind.
func (s *Session) FencePersistFailures() uint64 {
	return s.fencePersistFailures.Load()
}

// persistTokens writes the in-memory tokens through to the sealed store
// (caller holds refreshMu or is inside Authorize's mu-held flow).
func (s *Session) persistTokens() error {
	s.mu.Lock()
	tokens := s.tokens
	s.mu.Unlock()
	if tokens == nil {
		return nil
	}
	return s.cfg.Store.Save(s.cfg.ServerURL, *tokens)
}

// RefreshIfDue kicks the opportunistic refresh-before-expiry: when the
// access token is within refreshMargin of a known expiry, ONE
// background refresh spawns (single-flight dedups concurrent kicks; a
// fenced or refresh-less session skips). The caller NEVER blocks —
// Bearer semantics are unchanged, and the goroutine is a documented
// fire-and-forget-with-bound (it dies with the token endpoint's
// caller-owned timeout or the sibling's completion).
func (s *Session) RefreshIfDue(now time.Time) {
	s.mu.Lock()
	tokens := s.tokens
	fenced := s.fenced
	s.mu.Unlock()
	if fenced || tokens == nil || tokens.RefreshToken == "" || tokens.ExpiresAt.IsZero() {
		return
	}
	if until := tokens.ExpiresAt.Sub(now); until >= refreshMargin {
		return
	}
	if !s.refreshInFlight.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.refreshInFlight.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.Refresh(ctx) // stale serving makes the failure non-fatal; the next kick retries
	}()
}

// ensureAuthorizedLocked is the mutex-held body shared by the fast path
// and the tail of Authorize. Callers hold s.mu.
func (s *Session) ensureAuthorizedLocked() error {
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
	return fmt.Errorf("%w: no stored tokens for %s; the interactive grant (Session.Authorize) has not run", ErrNeedsAuth, s.cfg.ServerURL)
}

// Authorize runs the full interactive grant: discovery, the loopback bind,
// dynamic client registration when no client_id is pre-configured (against
// the BOUND redirect, review round 1 finding 7), the PKCE-backed authorize
// URL surfaced to the operator, the code await (bounded by
// AuthorizeWaitTimeout and ctx — the caller owns the window), the exchange,
// and the sealed save. It fails closed with an explicit error when the flow
// cannot complete (no operator visit, AS unreachable, exchange refused) —
// the transport must never degrade into an unauthenticated request for an
// OAuth-armed server (NENYA-183's contract). The session mutex is held
// across the whole flow: until 409/2b adds refresh, an in-flight grant
// simply means no tokens exist to serve yet.
func (s *Session) Authorize(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureAuthorizedLocked(); err == nil {
		// Tokens materialized since construction (reload race, or a
		// sibling generation's fresh grant through the shared store):
		// the fence referred to the OLD refresh grant — clear it.
		s.fenced = false
		return nil
	} else if !errors.Is(err, ErrNeedsAuth) {
		return err // the store itself failed closed
	}
	// Process-wide single-flight (review round 2, finding 1): a sibling
	// generation or a co-armed server over the same resource waits for
	// this grant instead of racing it — two consents, two DCRs, and two
	// writers to one sealed store file is exactly the shape the store
	// interning cannot fix for the SAME server identity.
	if !beginGrant(s.cfg.ServerURL) {
		return fmt.Errorf("%w: %s", ErrGrantPending, s.cfg.ServerURL)
	}
	defer endGrant(s.cfg.ServerURL)

	meta, err := FetchServerMetadataForResource(ctx, s.cfg.HTTPClient, s.cfg.ServerURL)
	if err != nil {
		return fmt.Errorf("oauth discovery for %s: %w", s.cfg.ServerURL, err)
	}
	// The loopback listener binds BEFORE dynamic registration so the
	// registered redirect is the BOUND one (review round 1, finding 7):
	// with a port-0 redirect, registering the configured URI and using the
	// bound one at authorize/exchange time would rely on the AS granting
	// RFC 8252 §7.3 port variance for the exchange too.
	listener, err := StartLoopbackRedirect(s.cfg.RedirectURI)
	if err != nil {
		return fmt.Errorf("binding the loopback redirect listener: %w", err)
	}
	defer listener.Close()

	clientID, clientSecret := s.cfg.ClientID, s.cfg.ClientSecret
	if clientID == "" {
		if meta.RegistrationEndpoint == "" {
			return fmt.Errorf("no pre-registered client_id and the authorization server publishes no registration endpoint")
		}
		clientID, clientSecret, err = s.registerClient(ctx, meta, listener.RedirectURI())
		if err != nil {
			return fmt.Errorf("dynamic client registration: %w", err)
		}
	}

	tokens, err := s.runAuthorizeFlow(ctx, listener, meta, clientID, clientSecret)
	if err != nil {
		return err
	}
	s.tokens = tokens
	// A fresh interactive grant replaces whatever grant was fenced.
	s.fenced = false
	return nil
}

// runAuthorizeFlow carries the interactive half of the session once the
// listener is bound and the client identity settled: the PKCE-backed
// authorize URL (surfaced to the operator), the code await, the exchange,
// and the sealed save. Extracted from the authorize path for the complexity
// gate — the session pins bind it end to end (TestSessionEndToEndAuthorize
// exercises every step; the fail-closed pin exercises its error surface).
func (s *Session) runAuthorizeFlow(ctx context.Context, listener *LoopbackRedirect, meta *ServerMetadata, clientID, clientSecret string) (*StoredTokens, error) {
	verifier, err := NewCodeVerifier()
	if err != nil {
		return nil, fmt.Errorf("PKCE verifier: %w", err)
	}
	state, err := NewState()
	if err != nil {
		return nil, fmt.Errorf("anti-CSRF state: %w", err)
	}
	// Scope fallback (review round 1, finding 9): an UNCONFIGURED scope set
	// requests the AS's entire advertised scopes_supported. This is the
	// owned choice — maximal grant in one consent, so an under-configured
	// deployment still functions — and it is deliberately NOT narrowed
	// silently: operators who want minimal scope set agents' scopes in
	// config. 409/2b may revisit with per-server scope policy.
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
	// NENYA-476 exemption (deliberate): the authorization URL is FUNCTIONAL
	// output — the operator must open it verbatim to complete the grant —
	// so the query-credential redactor would break grants whose IdP uses
	// credential-shaped keys (e.g. ?key=) as routing hints. Nenya-side
	// credentials never ride the authorize URL (the client secret is a
	// token-POST Basic credential), so the raw-URL leak class here is
	// limited to values a hostile metadata document planted in its OWN
	// link — attacker-chosen text, not a nenya secret.
	s.cfg.Logger.Warn("MCP OAuth: visit the authorization URL to grant access",
		"server", s.cfg.ServerURL, "authorize_url", authorizeURL)

	code, err := listener.AwaitCode(ctx, state, AuthorizeWaitTimeout)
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

// dcrRetryAttempts is the transient-retry budget for the registration
// round-trip (AGENTS §8), matching tokenExchangeAttempts' idiom.
const dcrRetryAttempts = 3

// registerClient runs the RFC 7591 dynamic registration round-trip: the
// only outbound dispatch slice 2 adds, so it carries the standard transient
// retry (AGENTS §8). redirectURI is the BOUND loopback redirect (finding 7).
// The request declares the public-client auth method (PKCE carries the
// proof); the RESPONSE's negotiated token_endpoint_auth_method is honored
// (finding 8) — an AS that registers method "none" while issuing a secret
// gets an exchange WITHOUT basic auth, and an omitted method defaults to
// client_secret_basic per RFC 7591 §4. A definitive 4xx (anything but 429)
// is PermanentError: the AS refused THIS registration and retrying it
// cannot help (review round 1, finding 6).
func (s *Session) registerClient(ctx context.Context, meta *ServerMetadata, redirectURI string) (string, string, error) {
	req := RegistrationRequest{
		ClientName:              "nenya-mcp-gateway",
		RedirectURIs:            []string{redirectURI},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: DefaultAuthMethod,
	}
	body, err := req.Marshal()
	if err != nil {
		return "", "", fmt.Errorf("registration payload: %w", err)
	}
	var resp *RegistrationResponse
	err = util.DoWithRetry(ctx, dcrRetryAttempts, func() error {
		httpReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, meta.RegistrationEndpoint, bytes.NewReader(body))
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
			raw, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<16))
			detail := singleLine(string(raw))
			if detail == "" {
				detail = "(no body)"
			}
			serr := fmt.Errorf("registration endpoint answered %d: %s", httpResp.StatusCode, detail)
			if httpResp.StatusCode >= 400 && httpResp.StatusCode < 500 && httpResp.StatusCode != http.StatusTooManyRequests {
				return &util.PermanentError{Err: serr}
			}
			return serr
		}
		raw, rerr := io.ReadAll(io.LimitReader(httpResp.Body, 1<<16))
		if rerr != nil {
			return rerr
		}
		resp, rerr = ParseRegistrationResponse(raw)
		return rerr
	})
	if err != nil {
		return "", "", err
	}
	// Honor the negotiated method (review round 1 finding 8, hardened
	// round 2): omitted → client_secret_basic per RFC 7591 §4; "none"
	// (case/space tolerant — non-RFC spellings exist in the wild) means
	// the AS registered a public client, so the secret, if one was issued
	// alongside, is NOT presented at the token endpoint; anything else is
	// refused EXPLICITLY — silently sending basic against an AS that
	// negotiated client_secret_post would just 401 the exchange with no
	// indication of the mismatch.
	negotiated := strings.TrimSpace(resp.TokenEndpointAuthMethod)
	switch {
	case negotiated == "", strings.EqualFold(negotiated, "client_secret_basic"):
		// omitted → client_secret_basic per RFC 7591 §4; explicit basic is
		// tokenPOST's native shape — the secret stays presented
	case strings.EqualFold(negotiated, "none"):
		// The AS registered a public client: the secret, if one was issued
		// alongside, is NOT presented at the token endpoint.
		resp.ClientSecret = ""
	default:
		return "", "", fmt.Errorf("authorization server negotiated the unsupported token endpoint auth method %q (supported: none, client_secret_basic)", singleLine(resp.TokenEndpointAuthMethod))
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
// goroutine is documented fire-and-forget). Values are TrimSpace'd on both
// spellings, matching the config package's provider_keys resolver so one
// reference resolves identically everywhere (review round 1, non-blocking).
// The wiring re-resolves on every session construction, so config reloads
// stay continuous for the UNCHANGED-key common case; a seal-key ROTATION
// while a store path is open is refused until process restart — the
// interning identity is the path itself (review round 3, finding 2's
// documented consequence; 409/2b adds the explicit reload-continuity
// guard).
func ResolveSecretRef(ctx context.Context, ref string) (string, error) {
	switch {
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimSpace(strings.TrimPrefix(ref, "env:"))
		if name == "" {
			return "", fmt.Errorf("secret env reference carries no variable name")
		}
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" {
			return "", fmt.Errorf("secret %s resolves to an empty value", ref)
		}
		return value, nil
	case strings.HasPrefix(ref, "file:"):
		path := strings.TrimSpace(strings.TrimPrefix(ref, "file:"))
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
		value := strings.TrimSpace(string(data))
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

// singleLine collapses an AS error body onto one bounded line, so the
// payload reaches logs and unavailable reasons without forging log lines
// or flooding them (review round 1, finding 6).
func singleLine(s string) string {
	return truncateRuneSafe(strings.Join(strings.Fields(s), " "), maxErrorBytes)
}
