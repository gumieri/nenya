package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp/oauth"
)

const ClientVersion = "0.1.0"

// Client communicates with an MCP server over one of the supported
// transports (legacy HTTP+SSE or Streamable HTTP; see ClientConfig.Transport).
// It handles initialization, tool discovery, and tool invocation.
type Client struct {
	transport Transport
	name      string
	logger    *slog.Logger
	cfg       ClientConfig
	metrics   *infra.Metrics
	// negotiatedKind records the transport kind that actually works. It is
	// "" until an "auto" client falls back from Streamable HTTP to legacy
	// SSE, after which recovery rebuilds the fallback kind instead of
	// re-probing on every session rebuild.
	negotiatedKind string

	mu          sync.RWMutex
	tools       []Tool
	toolsMap    map[string]Tool
	initialized atomic.Bool
	// closed gates resurrection: a Recover completing after Close must not
	// re-mark the client initialized and leave a live SSE session on a
	// "closed" client (AUD-09 review — realistic under the reload drain,
	// where Close lands while in-flight CallTools still recover).
	closed atomic.Bool
	// gone records a PROVABLY removed endpoint (404/410 on the connect or
	// reconnect handshake — ErrServerGone): a permanent mark, so the
	// gateway stops serving the stale catalog and fails selection closed
	// instead of retrying a removed URL forever (c255b375).
	gone       atomic.Bool
	serverInfo ImplementationInfo
	// instructions is the initialize result's usage guidance (NENYA-371),
	// guarded by mu like serverInfo.
	instructions string
	// recoveryGen counts completed session recoveries; recoverMu makes
	// recovery single-flight so concurrent broken-session callers trigger
	// exactly one rebuild and then each replay their call once.
	recoverMu   sync.Mutex
	recoveryGen uint64
}

// ClientConfig holds the parameters for creating a new MCP Client.
type ClientConfig struct {
	Name string
	URL  string
	// Headers carry credential/configured headers applied to every
	// transport request.
	Headers map[string]string
	// Transport selects the wire protocol: "" or "sse" (legacy HTTP+SSE,
	// the default for backward compatibility), "streamable" (MCP Streamable
	// HTTP), or "auto" (probe Streamable HTTP, fall back to legacy SSE when
	// the server rejects the POST handshake). Constants: TransportSSE,
	// TransportStreamable, TransportAuto.
	Transport         string
	ConnectTimeout    time.Duration
	RequestTimeout    time.Duration
	IdleTimeout       time.Duration
	KeepAliveInterval time.Duration
	Logger            *slog.Logger
	// OAuth, when armed (7915dcf5 part 2a), drives the upstream
	// authorization flow for this server: Initialize authorizes BEFORE the
	// transport connects (fail closed — an armed server never dispatches
	// unauthenticated, NENYA-183), and the session's bearer rides every
	// transport request. Nil = plain header auth only.
	OAuth *oauth.Session
}

// transportConfig builds the TransportConfig shared by every transport
// construction site on this client (newTransport, fallbackToSSE) — one
// literal instead of three that can drift.
func (c *Client) transportConfig() TransportConfig {
	return TransportConfig{
		URL:               c.cfg.URL,
		Headers:           c.cfg.Headers,
		ConnectTimeout:    c.cfg.ConnectTimeout,
		RequestTimeout:    c.cfg.RequestTimeout,
		IdleTimeout:       c.cfg.IdleTimeout,
		KeepAliveInterval: c.cfg.KeepAliveInterval,
		Logger:            c.logger,
		BearerToken:       c.oauthBearer(),
	}
}

// oauthBearer maps the armed session's bearer into the transport hook; nil
// when OAuth is not armed (the pre-wiring wire, byte for byte).
func (c *Client) oauthBearer() func() (string, bool) {
	if c.cfg.OAuth == nil {
		return nil
	}
	// Opportunistic refresh-before-expiry (409): every request checks
	// the expiry window and kicks at most ONE background refresh — the
	// hook NEVER blocks, and the stale token still serves this request
	// (the rotation lands for the next one).
	return func() (string, bool) {
		c.cfg.OAuth.RefreshIfDue(time.Now())
		return c.cfg.OAuth.Bearer()
	}
}

// newTransport builds the transport for this client's configuration. The
// negotiated kind wins over the configured one: an "auto" client that fell
// back to legacy SSE keeps speaking SSE across session rebuilds instead of
// re-probing (and re-failing) the Streamable handshake on every recovery.
func (c *Client) newTransport() Transport {
	kind := c.cfg.Transport
	if kind == TransportSSE {
		kind = "" // legacy default spelling
	}
	if c.negotiatedKind != "" {
		kind = c.negotiatedKind
	}
	if kind == TransportStreamable || kind == TransportAuto {
		return NewStreamableTransport(c.transportConfig())
	}
	return NewHTTPTransport(c.transportConfig())
}

// NewClient creates a new MCP client with the given configuration. No
// connection is initiated here — Initialize connects and handshakes.
func NewClient(cfg ClientConfig) *Client {
	name := cfg.Name
	if name == "" {
		name = "nenya"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	c := &Client{
		name:     name,
		logger:   logger,
		cfg:      cfg,
		toolsMap: make(map[string]Tool),
	}
	c.transport = c.newTransport()
	return c
}

// currentTransport returns the live transport under a read lock, so
// callers never race the swap performed by session recovery.
func (c *Client) currentTransport() Transport {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.transport
}

// AuthorizeInteractive runs the armed session's full interactive grant
// (7915dcf5 part 2a, review round 1 finding 1): discovery, dynamic
// registration, the loopback authorize with PKCE, the exchange, the sealed
// save. It is the wiring's out-of-boot recovery path for a server whose
// store held no tokens at boot (Initialize's fast path fails with
// oauth.ErrNeedsAuth there); the caller owns the operator window — the
// session bounds the browser wait to oauth.AuthorizeWaitTimeout. A client
// without an armed session refuses.
func (c *Client) AuthorizeInteractive(ctx context.Context) error {
	if c.cfg.OAuth == nil {
		return errors.New("oauth is not armed for this client")
	}
	return c.cfg.OAuth.Authorize(ctx)
}

// EnsureAuthorized runs the armed session's NON-interactive fast path: a
// store hit returns nil, a token-less session returns the wrapped
// oauth.ErrNeedsAuth, a failed store fails explicitly. The out-of-band
// sibling watcher polls THIS instead of handshaking, so exactly one
// Initialize runs per client even when generations share a pending grant
// (review round 2, finding 1). An unarmed client is trivially authorized.
func (c *Client) EnsureAuthorized(ctx context.Context) error {
	if c.cfg.OAuth == nil {
		return nil
	}
	return c.cfg.OAuth.EnsureAuthorized(ctx)
}

// GrantPending reports whether another grant is in flight for this
// client's server URL. The out-of-band sibling watcher uses it as the
// death signal (review round 3, finding 4): a freed slot with no tokens
// stored means the sibling ended without settling — the operator's
// printed URL is dead and a fresh one must surface.
func (c *Client) GrantPending() bool {
	if c.cfg.OAuth == nil {
		return false
	}
	return oauth.GrantPending(c.cfg.OAuth.ServerURL())
}

func (c *Client) Initialize(ctx context.Context) error {
	if c.cfg.OAuth != nil {
		// 7915dcf5 part 2a: authorize BEFORE the transport connects — an
		// OAuth-armed server must never dispatch unauthenticated
		// (NENYA-183's fail-closed contract). EnsureAuthorized is the
		// NON-interactive fast path (review round 1, finding 1): stored
		// tokens win, an empty store fails with ErrNeedsAuth and the
		// wiring completes the grant interactively OUT of the
		// boot-critical path (Client.AuthorizeInteractive). Either way
		// the transport connects only with a usable credential.
		if err := c.cfg.OAuth.EnsureAuthorized(ctx); err != nil {
			return fmt.Errorf("oauth: %w", err)
		}
		// NENYA-485: surface fence-persist durability debt at connect time
		// — a nonzero count means a shutdown raced a rotation and the
		// stored grant may be half-rotated (re-authorize to heal).
		if n := c.cfg.OAuth.FencePersistFailures(); n > 0 {
			c.logger.Warn("oauth session carries unresolved fence-persist failures; the stored grant may be half-rotated",
				"count", n, "server", c.cfg.OAuth.ServerURL())
		}
	}
	tr := c.currentTransport()
	if err := tr.Connect(ctx); err != nil {
		c.markGoneIfRemoved(err)
		return fmt.Errorf("connect failed: %w", err)
	}

	params := InitializeParams{
		ProtocolVersion: "2025-03-26",
		Capabilities:    ClientCapabilities{},
		ClientInfo: ImplementationInfo{
			Name:    c.name,
			Version: ClientVersion,
		},
	}

	resp, err := tr.SendRequest(ctx, "initialize", params)
	if err != nil && c.cfg.Transport == TransportAuto && errors.Is(err, ErrStreamableUnsupported) {
		// auto negotiation: a server that rejected the Streamable handshake
		// before any session existed falls back to the legacy SSE transport
		// exactly once per client lifetime — the negotiated kind is
		// recorded, so session rebuilds do not re-probe. The fallback
		// installs the legacy transport and closes the probed one: `tr`
		// must be re-bound, or the mandatory notifications/initialized
		// (and every error-path Close below) would target a dead transport.
		tr, resp, err = c.retryInitializeOverSSE(ctx, tr, params)
	}
	if err != nil {
		_ = tr.Close()
		c.markGoneIfRemoved(err)
		return fmt.Errorf("initialize failed: %w", err)
	}

	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		// A half-initialized client can never recover (single-use transport):
		// tear the stream down instead of leaking it.
		_ = tr.Close()
		return fmt.Errorf("marshaling initialize result: %w", err)
	}

	var initResult InitializeResult
	if err := json.Unmarshal(resultBytes, &initResult); err != nil {
		_ = tr.Close()
		return fmt.Errorf("parsing initialize result: %w", err)
	}

	c.mu.Lock()
	// A Close concurrent with this handshake wins: never resurrect a
	// closed client (the fresh transport is torn down, the caller's
	// recovery fails, and a later retry is refused the same way).
	if c.closed.Load() {
		c.mu.Unlock()
		_ = tr.Close()
		return fmt.Errorf("client closed during initialization")
	}
	c.serverInfo = initResult.ServerInfo
	c.instructions = initResult.Instructions
	c.initialized.Store(true)
	c.mu.Unlock()
	c.logger.Info("MCP client initialized",
		"server", initResult.ServerInfo.Name,
		"version", initResult.ServerInfo.Version,
		"protocol", initResult.ProtocolVersion)

	if err := tr.SendNotification(ctx, "notifications/initialized", nil); err != nil {
		c.logger.Warn("failed to send initialized notification", "err", err)
	}

	return nil
}

func (c *Client) RefreshTools(ctx context.Context) ([]Tool, error) {
	resp, err := c.currentTransport().SendRequest(ctx, "tools/list", nil)
	if err != nil {
		return nil, fmt.Errorf("tools/list failed: %w", err)
	}

	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, fmt.Errorf("marshaling tools result: %w", err)
	}

	var listResult ListToolsResult
	if err := json.Unmarshal(resultBytes, &listResult); err != nil {
		return nil, fmt.Errorf("parsing tools result: %w", err)
	}

	c.mu.Lock()
	c.tools = listResult.Tools
	c.toolsMap = make(map[string]Tool, len(listResult.Tools))
	for _, tool := range listResult.Tools {
		c.toolsMap[tool.Name] = tool
	}
	c.mu.Unlock()

	c.logger.Info("MCP tools refreshed", "count", len(listResult.Tools))
	return listResult.Tools, nil
}

func (c *Client) ListTools() []Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tools
}

func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]any) (*CallToolResult, error) {
	if !c.initialized.Load() {
		// Not initialized: either never initialized or a concurrent
		// recovery is mid-flight. Route through Recover — single-flight,
		// so this joins the in-flight rebuild instead of failing.
		if err := c.Recover(ctx); err != nil {
			return nil, fmt.Errorf("client not initialized: %w", err)
		}
	}

	c.mu.RLock()
	_, known := c.toolsMap[name]
	c.mu.RUnlock()

	if !known {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}

	params := CallToolParams{
		Name:      name,
		Arguments: arguments,
	}

	resp, err := c.currentTransport().SendRequest(ctx, "tools/call", params)
	if err != nil {
		// Transport-level failure: the server may have restarted or
		// expired the session. Recover single-flight, then replay the
		// call exactly once — on the transport current after recovery.
		if recErr := c.Recover(ctx); recErr != nil {
			// %w on recErr: the recovery error carries the fence
			// classification when the refresh inside recovery was
			// refused — burying it under %v delayed the needs_auth
			// flip by one failed call (review round 1, finding 1).
			return nil, fmt.Errorf("tools/call %s failed: %w (recovery failed: %w)", name, err, recErr)
		}
		resp, err = c.currentTransport().SendRequest(ctx, "tools/call", params)
		if err != nil {
			return nil, fmt.Errorf("tools/call %s failed after session recovery: %w", name, err)
		}
	}

	if resp.Error != nil {
		return nil, fmt.Errorf("tool %s error: %s (code %d)", name, resp.Error.Message, resp.Error.Code)
	}

	resultBytes, err := json.Marshal(resp.Result)
	if err != nil {
		return nil, fmt.Errorf("marshaling tool result: %w", err)
	}

	var callResult CallToolResult
	if err := json.Unmarshal(resultBytes, &callResult); err != nil {
		return nil, fmt.Errorf("parsing tool result: %w", err)
	}

	return &callResult, nil
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.currentTransport().SendRequest(ctx, "ping", nil)
	return err
}

func (c *Client) ServerInfo() ImplementationInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

func (c *Client) ServerName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo.Name
}

// Instructions returns the usage guidance the server announced in its
// initialize result (NENYA-371). Empty until initialized; refreshed by the
// handshake on every session recovery. Remote-controlled text — callers
// must apply the untrusted-content posture before composing it anywhere
// privileged.
func (c *Client) Instructions() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.instructions
}

func (c *Client) Ready() bool {
	return c.initialized.Load() && c.currentTransport().Ready()
}

// Gone reports whether the endpoint was PROVABLY removed (404/410 on a
// connect or reconnect handshake): the mark is permanent — recovery cannot
// succeed against a removed URL — so the gateway hard-drops the server
// (fails selection closed, stops serving the stale catalog) instead of
// retrying forever (c255b375).
func (c *Client) Gone() bool {
	return c.gone.Load()
}

// markGoneIfRemoved records the permanent gone mark when err classifies as
// ErrServerGone.
func (c *Client) markGoneIfRemoved(err error) {
	if errors.Is(err, ErrServerGone) {
		c.gone.Store(true)
	}
}

// Recover rebuilds the transport and re-runs the initialization handshake
// after a broken or expired server session (server restart, endpoint
// rotation). Recovery is single-flight: the first caller performs the
// rebuild while concurrent callers block on the same attempt; once it
// completes, every waiter replays its in-flight call exactly once
// (CallTool). Bounded by ctx — including the 5-minute multi-turn loop
// deadline. A failed recovery leaves the client untouched for a later
// retry.
func (c *Client) Recover(ctx context.Context) error {
	c.mu.Lock()
	gen := c.recoveryGen
	c.mu.Unlock()

	c.recoverMu.Lock()
	defer c.recoverMu.Unlock()

	// Another goroutine already recovered this generation: the replay on
	// the fresh transport is all this caller needs.
	c.mu.RLock()
	done := c.recoveryGen > gen && c.initialized.Load() && c.transport.Ready()
	c.mu.RUnlock()
	if done {
		return nil
	}

	if err := c.reinitialize(ctx); err != nil {
		c.markGoneIfRemoved(err)
		return err
	}

	// c255b375: a successful recovery replays against a possibly-changed
	// server — refresh the catalog so tools the server dropped stop passing
	// the local known-check (they would surface as upstream JSON-RPC
	// errors) and tools it added become visible without a SIGHUP.
	// Best-effort: a refresh failure leaves the session recovered (the
	// replay answers from the old catalog) without failing the call.
	refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, refreshErr := c.RefreshTools(refreshCtx)
	if refreshErr != nil {
		c.logger.Warn("MCP tool list refresh after recovery failed; serving the pre-outage catalog",
			"err", refreshErr)
	}

	c.mu.Lock()
	c.recoveryGen++
	c.mu.Unlock()
	return nil
}

// RecoveryGeneration reports the client's session-recovery counter: it bumps
// once per successful Recover (reconnect + catalog refresh). Callers use it
// to distinguish a REAL reconnect from keepalive-ping liveness — the
// transport's ready flag flips on a single successful ping without any
// recovery, so a stale-catalog recovery transition must not trust it alone
// (c255b375 round 2).
func (c *Client) RecoveryGeneration() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.recoveryGen
}

// fallbackToSSE swaps the client to the legacy SSE transport after the
// Streamable handshake was rejected (TransportAuto). The swap happens under
// the client mutex and refuses a concurrent Close; the discarded Streamable
// transport closes outside the lock. Metrics attach under the same lock as
// reinitialize's (before any concurrent reader can pick the transport up
// and Connect it — SetGatewayMetrics must land before Connect).
func (c *Client) fallbackToSSE(discard Transport) (Transport, error) {
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return nil, fmt.Errorf("client closed during transport fallback")
	}
	legacy := NewHTTPTransport(c.transportConfig())
	c.transport = legacy
	c.negotiatedKind = TransportSSE
	if c.metrics != nil {
		legacy.SetGatewayMetrics(c.metrics)
	}
	c.mu.Unlock()

	_ = discard.Close()
	return legacy, nil
}

// retryInitializeOverSSE completes the TransportAuto fallback: swap to the
// legacy SSE transport, reconnect, and re-send the initialize handshake.
// Returns the now-live transport (the caller must use it for the
// notifications/initialized notification and every subsequent Close — the
// probed transport is closed by the swap), the handshake result, and the
// handshake error.
func (c *Client) retryInitializeOverSSE(ctx context.Context, discard Transport, params InitializeParams) (Transport, *Response, error) {
	tr, ferr := c.fallbackToSSE(discard)
	if ferr != nil {
		return discard, nil, ferr
	}
	c.logger.Info("MCP server rejected Streamable HTTP, falling back to legacy SSE transport")
	if cerr := tr.Connect(ctx); cerr != nil {
		return tr, nil, fmt.Errorf("connect failed on legacy SSE fallback: %w", cerr)
	}
	resp, serr := tr.SendRequest(ctx, "initialize", params)
	return tr, resp, serr
}

// reinitialize swaps in a fresh transport and re-runs the handshake. The
// swap happens UNDER the client mutex — currentTransport and Recover's
// readiness check read the field under RLock, and an unsynchronized write
// is the data race behind the recovery single-flight flake (AUD-09 /
// NENYA-217). The old transport closes and the handshake runs OUTSIDE the
// lock: Close joins the SSE reader goroutine, and Initialize takes the
// mutex itself (serverInfo) — holding it across them would deadlock.
// A half-initialized rebuild tears the new stream down via Initialize's
// post-connect error paths (a Connect failure leaves a dead-but-retryable
// transport installed — nothing to leak: it never connected, so no SSE
// goroutines exist).
func (c *Client) reinitialize(ctx context.Context) error {
	c.mu.Lock()
	old := c.transport
	c.initialized.Store(false)
	fresh := c.newTransport()
	c.transport = fresh
	if c.metrics != nil {
		fresh.SetGatewayMetrics(c.metrics)
	}
	c.mu.Unlock()

	_ = old.Close()
	err := c.Initialize(ctx)
	if err == nil {
		return nil
	}
	// An upstream 401/403 on the handshake means the bearer went stale
	// while the session was idle: refresh ONCE, then retry the handshake
	// exactly once with the rotated bearer (409).
	if rerr := c.refreshForAuthRetry(ctx, err); rerr != nil {
		return rerr
	}
	return c.Initialize(ctx)
}

// refreshForAuthRetry reacts to an upstream 401/403 (ErrAuthRejected)
// during the recovery handshake by refreshing the OAuth session ONCE
// and reporting whether the caller may retry (nil return). Any other
// error passes through untouched — a non-auth failure never burns the
// refresh. A failed refresh wraps the ORIGINAL rejection (never
// masquerading as a transport error) so callers and the gateway keep
// the auth classification; a fenced grant (invalid_grant,
// oauth.ErrGrantFenced) refuses without a retry — the wiring surfaces
// needs_auth (part 2b) instead of looping the token endpoint.
func (c *Client) refreshForAuthRetry(ctx context.Context, origErr error) error {
	if c.cfg.OAuth == nil || !errors.Is(origErr, ErrAuthRejected) {
		return origErr
	}
	if rerr := c.cfg.OAuth.Refresh(ctx); rerr != nil {
		return fmt.Errorf("%w (token refresh failed, not retried: %w)", origErr, rerr)
	}
	return nil
}

func (c *Client) Close() error {
	// Set the gate under the same mutex the Initialize tail checks, so a
	// recovery handshake cannot store initialized=true after Close ran.
	c.mu.Lock()
	c.closed.Store(true)
	c.mu.Unlock()
	c.initialized.Store(false)
	return c.currentTransport().Close()
}

// SetGatewayMetrics sets the metrics instance for tracking MCP transport
// goroutines. Must be called before Connect/Initialize: afterwards the
// transport's goroutines read the field concurrently. The instance is
// retained so session recovery re-attaches it to the rebuilt transport.
func (c *Client) SetGatewayMetrics(metrics *infra.Metrics) {
	c.metrics = metrics
	c.transport.SetGatewayMetrics(metrics)
}
