package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/util"
)

// Sentinel errors returned by HTTPTransport methods.
var (
	// ErrAuthRejected marks an MCP server that refused the configured
	// credential (HTTP 401/403 on the SSE handshake or a POST). Callers fail
	// closed on it: a server the operator declared credentialed must not
	// silently degrade into a tool-less request (NENYA-183).
	ErrAuthRejected = errors.New("MCP server rejected the configured credential")
	// ErrServerGone classifies a 404/410 that proves the endpoint is
	// removed: a 410 in any state, or a 404 on the legacy SSE handshake
	// (which has no session semantics — the URL is neither a streamable nor
	// a legacy endpoint). Callers hard-drop the server instead of serving a
	// stale catalog forever (c255b375).
	ErrServerGone = errors.New("MCP endpoint removed (404/410)")
	// ErrTransportClosed is returned when the transport has been closed.
	ErrTransportClosed = errors.New("mcp transport: closed")
	// ErrTransportNotReady is returned when no live SSE stream is available.
	ErrTransportNotReady = errors.New("mcp transport: not ready")
	// ErrTransportAlreadyConnected is returned by Connect when a stream was
	// already established or a connection attempt is in flight; transports
	// are single-use.
	ErrTransportAlreadyConnected = errors.New("mcp transport: already connected")
)

// TransportConfig configures an HTTPTransport.
type TransportConfig struct {
	URL               string
	Headers           map[string]string
	ConnectTimeout    time.Duration
	RequestTimeout    time.Duration
	IdleTimeout       time.Duration
	KeepAliveInterval time.Duration
	Logger            *slog.Logger
	// BearerToken, when armed (7915dcf5 part 2a), supplies the OAuth
	// access token stamped on EVERY outgoing MCP request — the legacy SSE
	// handshake, the message POSTs, and the streamable POST/DELETE. The
	// hook overrides a static Authorization header: for an OAuth-armed
	// server the token IS the credential (NENYA-183 — an armed server
	// must not degrade into a static or absent credential). An armed hook
	// that yields no token REFUSES the request (review round 1, finding
	// 2) — recovery re-authorization follows. Nil = plain header auth
	// only, byte-identical to the pre-wiring wire.
	BearerToken func() (string, bool)
}

// applyTransportHeaders stamps the configured static headers and — when
// armed — the OAuth bearer onto an outgoing MCP request. Shared by the
// legacy HTTP+SSE transport (setHeaders) and the streamable transport
// (POST/DELETE) so the injection cannot drift between wire shapes. An
// ARMED hook that yields no token REFUSES the request (review round 1,
// finding 2): the transport must never degrade an armed server into a
// static or absent credential (NENYA-183) — the refusal surfaces as the
// request's error and recovery re-authorization follows.
func applyTransportHeaders(req *http.Request, cfg TransportConfig) error {
	var tok string
	if cfg.BearerToken != nil {
		t, ok := cfg.BearerToken()
		t = strings.TrimSpace(t)
		if !ok || t == "" {
			return fmt.Errorf("oauth bearer armed but the session produced no token: refusing the request (%w)", errBearerUnarmed)
		}
		tok = t
	}
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return nil
}

// errBearerUnarmed classifies the armed-but-unarmed refusal for callers
// that need to distinguish it from wire failures.
var errBearerUnarmed = errors.New("bearer unarmed")

func (c *TransportConfig) setDefaults() {
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.ConnectTimeout <= 0 {
		c.ConnectTimeout = 10 * time.Second
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 30 * time.Second
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 60 * time.Second
	}
	if c.KeepAliveInterval <= 0 {
		c.KeepAliveInterval = 4 * time.Second
	}
}

// HTTPTransport is the HTTP+SSE implementation of the MCP client transport
// wire protocol.
// A transport is single-use once connected: it serves exactly one SSE stream
// for its lifetime and is torn down by Close. A Connect attempt that fails
// before the stream is established may be retried.
type HTTPTransport struct {
	cfg        TransportConfig
	httpClient *http.Client

	mu        sync.Mutex
	closed    atomic.Bool
	ready     atomic.Bool
	gwMetrics *infra.Metrics

	sessionEndpoint string
	baseHost        string
	sseCancel       context.CancelFunc
	sseBody         io.ReadCloser
	readLoopStarted atomic.Bool
	// connecting guards against concurrent Connect calls; guarded by mu.
	connecting bool

	// streamCtx owns the SSE stream lifetime: derived from Background so a
	// short-lived caller context (e.g. Initialize's) cannot kill the stream
	// after Connect returns. Canceled only by Close.
	streamCtx    context.Context
	streamCancel context.CancelFunc

	pendingMu sync.Mutex
	pending   map[int64]chan *Response
	nextID    atomic.Int64

	eventCh   chan sseEvent
	closeCh   chan struct{}
	closeOnce sync.Once
	doneCh    chan struct{}
}

type sseEvent struct {
	Event string
	Data  string
}

// classifyConnectStatus maps a non-200 SSE handshake status to its error.
// A 401/403 is reported as ErrAuthRejected so the gateway can fail closed
// instead of silently serving without the server's tools (NENYA-183).
func classifyConnectStatus(status int) error {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%w: status %d", ErrAuthRejected, status)
	}
	if status == http.StatusNotFound || status == http.StatusGone {
		// The legacy SSE handshake has no session semantics: a 404 here
		// means the URL is neither a streamable nor a legacy endpoint —
		// the endpoint is removed (c255b375). Evidence strength varies by
		// negotiation: on TransportAuto the URL already failed the
		// streamable probe, so a 404/410 here is conclusive; on an
		// explicitly `transport: "sse"` client the 404 is first-probe
		// evidence and a transient routing flap latches the gone mark
		// until reload (the same permanent bias as the 401/403 latch
		// above).
		return fmt.Errorf("%w: status %d", ErrServerGone, status)
	}
	return fmt.Errorf("SSE connection returned status %d", status)
}

// NewHTTPTransport creates a transport for the given config. Call Connect to
// establish the SSE stream; Close tears it down.
func NewHTTPTransport(cfg TransportConfig) *HTTPTransport {
	cfg.setDefaults()

	t := &HTTPTransport{
		cfg:     cfg,
		pending: make(map[int64]chan *Response),
		eventCh: make(chan sseEvent, 64),
		closeCh: make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
	t.streamCtx, t.streamCancel = context.WithCancel(context.Background())

	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: cfg.RequestTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       cfg.IdleTimeout,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   2,
		Proxy:                 http.ProxyFromEnvironment,
	}
	netutil.ApplyTransportSecurity(transport)
	t.httpClient = &http.Client{
		Timeout:       cfg.RequestTimeout + 5*time.Second,
		Transport:     transport,
		CheckRedirect: t.redirectPolicy(),
	}

	return t
}

// maxMCPRedirects caps how many hops a redirect chain may take before the
// transport refuses it.
const maxMCPRedirects = 5

func (t *HTTPTransport) redirectPolicy() func(req *http.Request, via []*http.Request) error {
	return redirectPolicyFor(t.cfg.URL)
}

// redirectPolicyFor is the origin-binding redirect policy shared by both
// transports (HTTP+SSE and Streamable HTTP). It refuses redirects that
// leave the configured MCP origin or downgrade to plaintext http
// (NENYA-183). net/http forwards custom headers (including a configured
// credential header) to the redirect target, and the SSE endpoint-event
// binding only covers the negotiated POST endpoint, so a cross-origin
// redirect would hand the credential to another host. A URL with no
// parseable origin refuses every redirect rather than falling back to
// net/http's permissive default.
func redirectPolicyFor(baseURL string) func(req *http.Request, via []*http.Request) error {
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" {
		// No parseable origin: refuse every redirect rather than fall back to
		// net/http's default, which re-sends custom credential headers.
		return func(req *http.Request, via []*http.Request) error {
			return errors.New("redirect refused: the MCP origin is not parseable")
		}
	}
	baseHost := base.Host
	secureOrigin := base.Scheme == "https"
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxMCPRedirects {
			return fmt.Errorf("stopped after %d redirects", maxMCPRedirects)
		}
		if !strings.EqualFold(req.URL.Host, baseHost) {
			return fmt.Errorf("redirect to a different origin (%s) refused", req.URL.Host)
		}
		if secureOrigin && req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to plaintext %s refused", req.URL.Scheme)
		}
		return nil
	}
}

// SetGatewayMetrics sets the metrics instance for tracking MCP goroutines.
// Must be called before Connect: afterwards the transport's goroutines read
// the field concurrently.
func (t *HTTPTransport) SetGatewayMetrics(metrics *infra.Metrics) {
	t.gwMetrics = metrics
}

func (t *HTTPTransport) trackGoroutineStart() {
	if t.gwMetrics != nil {
		t.gwMetrics.IncMCPActiveGoroutines()
	}
}

func (t *HTTPTransport) trackGoroutineEnd() {
	if t.gwMetrics != nil {
		t.gwMetrics.DecMCPActiveGoroutines()
	}
}

// reserveConnectSlot atomically reserves the single Connect slot, rejecting
// closed, already-connected, or concurrently-connecting transports.
// connectTransport returns a transport for the connect phase only: the
// shared transport cloned with dial/TLS/header timeouts tightened to
// ConnectTimeout. ResponseHeaderTimeout bounds stalled servers without
// affecting the established stream's body lifetime.
func (t *HTTPTransport) connectTransport() http.RoundTripper {
	tr, ok := t.httpClient.Transport.(*http.Transport)
	if !ok {
		return t.httpClient.Transport
	}
	clone := tr.Clone()
	clone.ResponseHeaderTimeout = t.cfg.ConnectTimeout
	// Zero means "no timeout": treat it as unbounded and clamp it too.
	if clone.TLSHandshakeTimeout == 0 || clone.TLSHandshakeTimeout > t.cfg.ConnectTimeout {
		clone.TLSHandshakeTimeout = t.cfg.ConnectTimeout
	}
	if clone.DialContext != nil {
		baseDial := clone.DialContext
		clone.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCtx, cancel := context.WithTimeout(ctx, t.cfg.ConnectTimeout)
			defer cancel()
			return baseDial(dialCtx, network, addr)
		}
	}
	return clone
}

func (t *HTTPTransport) reserveConnectSlot() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.closed.Load():
		return ErrTransportClosed
	case t.sseBody != nil || t.connecting || t.readLoopStarted.Load():
		// readLoopStarted makes the transport single-use: after the stream
		// dies (sseReadLoop nils sseBody) a re-Connect would spawn a second
		// sseReadLoop and double-close doneCh — rejected instead.
		return ErrTransportAlreadyConnected
	default:
		t.connecting = true
		return nil
	}
}

// Connect establishes the SSE stream, performs the endpoint handshake, and
// spawns the read/dispatch/keepalive goroutines. The stream's lifetime is
// owned by the transport (torn down by Close), not by ctx; ctx bounds only
// the connect phase. A second call after a successful connect (or while one
// is in flight, or after the stream died) returns ErrTransportAlreadyConnected;
// after Close it returns ErrTransportClosed. A failed connect attempt (no
// stream established) may be retried.
func (t *HTTPTransport) Connect(ctx context.Context) error {
	// Reserve the connect slot atomically: concurrent Connect calls must not
	// both reach the stream spawn (double doneCh close = process crash).
	if err := t.reserveConnectSlot(); err != nil {
		return err
	}
	// Every failure exit below must release the slot via connectFailed.
	connectFailed := func() {
		t.mu.Lock()
		t.connecting = false
		t.mu.Unlock()
	}

	baseURL, err := url.Parse(t.cfg.URL)
	if err != nil {
		connectFailed()
		return fmt.Errorf("invalid MCP server URL: %w", err)
	}

	// Build the SSE URL via path joining: string suffix checks would mangle
	// URLs carrying query strings or fragments.
	sseURL := *baseURL
	switch {
	case strings.HasSuffix(sseURL.Path, "/sse"):
		// Already an SSE endpoint; leave path (and query) untouched.
	case strings.HasSuffix(sseURL.Path, "/"):
		sseURL.Path += "sse"
	default:
		if sseURL.Path == "" {
			sseURL.Path = "/sse"
		} else {
			sseURL.Path += "/sse"
		}
	}
	sseURLStr := sseURL.String()

	t.mu.Lock()
	t.baseHost = baseURL.Host
	t.mu.Unlock()

	// NENYA-145: redact userinfo before echoing a configured URL.
	// NENYA-369: credential-shaped query values are redacted too — Z.AI's
	// legacy MCP SSE fallback puts the API key in the URL query.
	t.cfg.Logger.Debug("connecting to MCP SSE endpoint", "url", netutil.RedactURLQueryCredentials(netutil.RedactURLUserinfo(sseURLStr)))

	// The SSE stream lifetime is owned by the transport (streamCtx, canceled
	// only by Close) so a short-lived caller context (e.g. Initialize's)
	// cannot kill the stream after Connect returns. The per-request client
	// timeout is likewise bypassed — it would kill the stream mid-session.
	sseCtx, sseCancel := context.WithCancel(t.streamCtx)
	req, herr := t.newSSEHandshakeRequest(sseCtx, sseURLStr)
	if herr != nil {
		sseCancel()
		connectFailed()
		return herr
	}

	// connectCtx (caller-bounded) bounds the total connect phase including
	// the endpoint-event read below (via readEndpointWithTimeout). The SSE
	// dial/header wait itself rides sseCtx (no client Timeout) and is bounded
	// by the shared transport's Dialer.Timeout/ResponseHeaderTimeout.
	connectCtx, connectCancel := context.WithTimeout(ctx, t.cfg.ConnectTimeout)
	defer connectCancel()

	// SSE GET uses a client without Timeout: the stream lives for the
	// connection lifetime (sseCtx), while the shared client's Timeout would
	// forcibly kill it mid-session. The connect-scoped transport bounds the
	// dial/header wait by ConnectTimeout — ResponseHeaderTimeout stops
	// time-to-headers only, so the established stream is not affected.
	connectClient := &http.Client{Transport: t.connectTransport(), CheckRedirect: t.redirectPolicy()}

	// Body intentionally kept open for SSE reading; closed via t.sseBody in sseReadLoop/Close().
	resp, err := util.DoWithRetryResp(connectCtx, 3, func() (*http.Response, error) { //nolint:bodyclose // SSE body lifecycle spans goroutines
		var fetchErr error
		resp, fetchErr := connectClient.Do(req)
		if fetchErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, fetchErr
		}
		if resp.StatusCode >= 500 {
			// Retryable upstream failure.
			_ = resp.Body.Close()
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			// 4xx and other statuses are terminal (§8: 4xx is never
			// retried): hand the response back so the caller fails once.
			return resp, nil
		}
		return resp, nil
	})
	if err != nil {
		sseCancel()
		connectFailed()
		return fmt.Errorf("SSE connection failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Terminal non-200 (e.g. 401/403): not retried, fail once.
		status := resp.StatusCode
		_ = resp.Body.Close()
		sseCancel()
		connectFailed()
		return classifyConnectStatus(status)
	}

	t.mu.Lock()
	t.sessionEndpoint = ""
	t.sseBody = resp.Body
	t.mu.Unlock()

	sseReader := bufio.NewReader(resp.Body)

	// Bound the SSE handshake (headers + first endpoint event) even when the
	// server stalls mid-line: the reader itself is not context-aware, so the
	// read runs in a helper goroutine and connectCtx bounds the wait; the
	// error path below closes the body, which unblocks a parked Read.
	endpointURL, err := t.readEndpointWithTimeout(connectCtx, sseReader, baseURL)
	if err != nil {
		t.abortHandshake(sseCancel, connectFailed)
		return err
	}

	// Install the stream only if Close has not won the race.
	t.mu.Lock()
	if t.closed.Load() {
		t.mu.Unlock()
		sseCancel()
		_ = resp.Body.Close()
		connectFailed()
		return ErrTransportClosed
	}
	t.sessionEndpoint = endpointURL
	t.sseCancel = sseCancel
	t.mu.Unlock()

	t.cfg.Logger.Debug("received MCP session endpoint", "endpoint", endpointURL)

	t.readLoopStarted.Store(true)
	go func() {
		t.trackGoroutineStart()
		t.sseReadLoop(sseReader)
		t.trackGoroutineEnd()
	}()
	go func() {
		t.trackGoroutineStart()
		t.eventDispatchLoop()
		t.trackGoroutineEnd()
	}()
	go func() {
		t.trackGoroutineStart()
		t.keepaliveLoop()
		t.trackGoroutineEnd()
	}()

	return t.completeConnect()
}

// completeConnect finalizes a successful connect: releases the connect slot,
// marks the transport ready, and reports failure instead of success when
// Close has won the race.
func (t *HTTPTransport) completeConnect() error {
	t.mu.Lock()
	t.connecting = false
	closedNow := t.closed.Load()
	t.mu.Unlock()
	if closedNow {
		// Close won the race between our closed check and completion; Close
		// is guaranteed to tear the stream down via streamCancel and its
		// re-snapshot. Report failure, not success, on a closed transport.
		// (AUD-57: a second lock-free load here was a dead duplicate — Close
		// stores `closed` atomically WITHOUT the mutex, so neither check is
		// tighter than the other, both returned the same error, and the
		// residual window is masked by Ready()'s !closed mask anyway.)
		return ErrTransportClosed
	}
	// The stream may have died between the goroutine spawn and here; never
	// mark a dead single-use transport ready.
	select {
	case <-t.doneCh:
	default:
		t.ready.Store(true)
	}
	return nil
}

// abortHandshake rolls back a failed endpoint handshake: cancels the stream,
// closes and unregisters the body, and releases the connect slot.
func (t *HTTPTransport) abortHandshake(sseCancel context.CancelFunc, connectFailed func()) {
	sseCancel()
	t.mu.Lock()
	body := t.sseBody
	t.sseBody = nil
	t.mu.Unlock()
	if body != nil {
		_ = body.Close()
	}
	connectFailed()
}

// readEndpointWithTimeout bounds readSSEInitialEndpoint with ctx even though
// the underlying blocking read (readBoundedLine) cannot be interrupted: on
// ctx expiry the helper
// returns immediately and the caller closes the body, which unblocks the
// helper goroutine (result channel is buffered so it never leaks).
func (t *HTTPTransport) readEndpointWithTimeout(ctx context.Context, reader *bufio.Reader, baseURL *url.URL) (string, error) {
	type endpointResult struct {
		endpoint string
		err      error
	}
	ch := make(chan endpointResult, 1)
	go func() {
		t.trackGoroutineStart()
		endpoint, err := readSSEInitialEndpoint(ctx, reader, baseURL, t.cfg.Logger)
		t.trackGoroutineEnd()
		ch <- endpointResult{endpoint, err}
	}()
	select {
	case r := <-ch:
		return r.endpoint, r.err
	case <-ctx.Done():
		return "", fmt.Errorf("waiting for MCP session endpoint: %w", ctx.Err())
	}
}

func readSSEInitialEndpoint(ctx context.Context, reader *bufio.Reader, baseURL *url.URL, logger *slog.Logger) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for MCP session endpoint: %w", ctx.Err())
		default:
		}

		line, err := readBoundedLine(reader)
		if err != nil {
			return "", fmt.Errorf("reading SSE endpoint event: %w", err)
		}

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if !strings.HasPrefix(line, "data:") {
			continue
		}

		data, _ := sseFieldValue(line, "data")
		data = strings.TrimSpace(data)

		var parsed struct {
			Endpoint string `json:"endpoint"`
		}
		if jsonErr := json.Unmarshal([]byte(data), &parsed); jsonErr != nil {
			// Lenient fallback for non-compliant servers that send the raw
			// endpoint URL instead of the spec's JSON object. Logged at Warn
			// because it yields an unverifiable endpoint; compliant servers
			// never hit this path.
			logger.Warn("non-JSON SSE endpoint event, treating raw data as endpoint", "data", data)
			parsed.Endpoint = data
		}

		if parsed.Endpoint == "" {
			continue
		}

		endpointURL := parsed.Endpoint
		if !strings.HasPrefix(endpointURL, "http") {
			// Resolve relative endpoints, then fall through to the SAME
			// host validation as absolute ones: without it a crafted value
			// like "@evil.com/x" would become userinfo and hijack the POST
			// target (exfiltrating auth headers).
			endpointURL = baseURL.Scheme + "://" + baseURL.Host + endpointURL
		}

		epURL, err := url.Parse(endpointURL)
		// The scheme must match too: an https origin answering with a
		// plaintext http endpoint would send the configured credential in
		// cleartext (NENYA-183 review).
		if err != nil || epURL.Host != baseURL.Host || epURL.Scheme != baseURL.Scheme {
			gotHost, gotScheme := "", ""
			if err == nil {
				gotHost, gotScheme = epURL.Host, epURL.Scheme
			}
			logger.Warn("MCP server sent endpoint with unexpected origin, rejecting",
				"expected_origin", baseURL.Scheme+"://"+baseURL.Host,
				"got_origin", gotScheme+"://"+gotHost, "endpoint", endpointURL)
			return "", fmt.Errorf("MCP session endpoint origin mismatch: expected %s://%s, got %s://%s",
				baseURL.Scheme, baseURL.Host, gotScheme, gotHost)
		}

		return endpointURL, nil
	}
}

func (t *HTTPTransport) sendHTTPPost(ctx context.Context, endpoint string, reqBytes []byte) (*http.Response, error) {
	return util.DoWithRetryResp(ctx, 2, func() (*http.Response, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("creating POST request: %w", reqErr)
		}
		if herr := t.setHeaders(httpReq); herr != nil {
			// Armed-but-unarmed cannot heal inside this retry loop —
			// only re-authorization can. Refuse permanently (review
			// round 1, finding 2).
			return nil, &util.PermanentError{Err: fmt.Errorf("stamping POST headers: %w", herr)}
		}
		httpReq.Header.Set("Content-Type", "application/json")

		resp, doErr := t.httpClient.Do(httpReq)
		if doErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, doErr
		}
		if resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			// NENYA-183: a refused credential on the POST path (e.g. a token
			// that expired mid-session) is classified so the gateway can mark
			// the server unavailable and fail closed on later requests. It is
			// wrapped as permanent so the retry helper does not re-send the
			// refused credential (§8: 4xx is never retried).
			_ = resp.Body.Close()
			return nil, &util.PermanentError{Err: classifyConnectStatus(resp.StatusCode)}
		}
		if resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusNotFound {
			// c255b375: a removal status on the negotiated POST endpoint is
			// classified like the handshake (same evidence caveat: strongest
			// on TransportAuto, where the URL already failed the streamable
			// probe). SCOPE: this classification is consumed at DISCOVERY —
			// a Connect/handshake 404/410 latches the client's gone mark. A
			// handshake-alive/POST-removed endpoint does NOT latch it at
			// runtime: the replay path surfaces the error as a failed tool
			// call, and the markGoneIfRemoved sites see only reinitialize/
			// handshake errors (round 2: honest comment for the observed
			// classification boundary).
			_ = resp.Body.Close()
			return nil, &util.PermanentError{Err: classifyConnectStatus(resp.StatusCode)}
		}
		return resp, nil
	})
}

// SendRequest issues a JSON-RPC request over the SSE session's POST endpoint
// and blocks until the response arrives, ctx expires, or RequestTimeout
// elapses. Requires a live stream (ErrTransportNotReady otherwise).
func (t *HTTPTransport) SendRequest(ctx context.Context, method string, params any) (*Response, error) {
	if t.closed.Load() {
		return nil, ErrTransportClosed
	}
	if !t.ready.Load() {
		return nil, ErrTransportNotReady
	}

	id := t.nextID.Add(1)
	req := Request{
		JSONRPC: JSONRPCVersion2,
		ID:      id,
		Method:  method,
		Params:  params,
	}

	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}

	t.pendingMu.Lock()
	ch := make(chan *Response, 1)
	t.pending[id] = ch
	t.pendingMu.Unlock()

	if t.closed.Load() {
		// Close raced between the ready check and registration above: its
		// failPending has already fired, so no response can ever arrive.
		// Fail fast instead of waiting out RequestTimeout.
		return nil, ErrTransportClosed
	}

	defer func() {
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
	}()

	t.mu.Lock()
	endpoint := t.sessionEndpoint
	t.mu.Unlock()

	if endpoint == "" {
		return nil, ErrTransportNotReady
	}

	postCtx, cancel := context.WithTimeout(ctx, t.cfg.RequestTimeout)
	defer cancel()

	httpResp, err := t.sendHTTPPost(postCtx, endpoint, reqBytes)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("POST to MCP endpoint failed: %w", err)
	}
	return t.awaitResponse(postCtx, httpResp, id, ch)
}

// awaitResponse interprets the POST reply: 202 means the response arrives
// asynchronously over SSE (wait on ch); otherwise the body must carry the
// JSON-RPC response for the given request ID.
func (t *HTTPTransport) awaitResponse(ctx context.Context, httpResp *http.Response, id int64, ch chan *Response) (*Response, error) {
	defer func() { _ = httpResp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading MCP response: %w", err)
	}

	if httpResp.StatusCode == http.StatusAccepted {
		return t.waitForJSONRPCResponse(ctx, ch)
	}

	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("MCP endpoint returned status %d: %s", httpResp.StatusCode, string(body))
	}

	var rpcResp Response
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, fmt.Errorf("unmarshaling MCP response: %w", err)
	}

	if rpcResp.ID == nil {
		if rpcResp.Error != nil {
			// Hostile/broken server: an ID-less error reply must surface as
			// an error, not as a successful response with no result.
			return nil, rpcResp.Error
		}
		return &rpcResp, nil
	}

	respID, ok := rpcResp.ID.(float64)
	if ok && int64(respID) == id {
		if rpcResp.Error != nil {
			return &rpcResp, rpcResp.Error
		}
		return &rpcResp, nil
	}

	return t.waitForJSONRPCResponse(ctx, ch)
}

func (t *HTTPTransport) waitForJSONRPCResponse(ctx context.Context, ch chan *Response) (*Response, error) {
	select {
	case result := <-ch:
		if result.Error != nil {
			// Asynchronously delivered JSON-RPC errors (over SSE or the
			// failPending drain) must surface as errors, matching the POST
			// fast-path — callers like Initialize/Ping check err only.
			return result, result.Error
		}
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SendNotification posts a fire-and-forget JSON-RPC notification to the
// session endpoint, bounded by RequestTimeout. Requires a live stream.
// ctx must be non-nil.
func (t *HTTPTransport) SendNotification(ctx context.Context, method string, params any) error {
	if t.closed.Load() {
		return ErrTransportClosed
	}
	if !t.ready.Load() {
		return ErrTransportNotReady
	}
	return t.postNotification(ctx, method, params)
}

// postNotification sends a notification POST without the readiness gate so
// the keepalive loop can probe (and recover) an unhealthy transport. Fails
// on any 4xx/5xx response — a rejected POST means the session is broken.
func (t *HTTPTransport) postNotification(ctx context.Context, method string, params any) error {
	notif := Notification{
		JSONRPC: JSONRPCVersion2,
		Method:  method,
		Params:  params,
	}

	reqBytes, err := json.Marshal(notif)
	if err != nil {
		return fmt.Errorf("marshaling notification: %w", err)
	}

	t.mu.Lock()
	endpoint := t.sessionEndpoint
	t.mu.Unlock()

	if endpoint == "" {
		return ErrTransportNotReady
	}

	// Notifications are decoupled from any HTTP request; bounded by
	// RequestTimeout. ctx must be non-nil; a nil ctx is a caller bug and is
	// not repaired here.
	reqCtx, cancel := context.WithTimeout(ctx, t.cfg.RequestTimeout)
	defer cancel()

	resp, err := t.sendHTTPPost(reqCtx, endpoint, reqBytes)
	if err != nil {
		return fmt.Errorf("sending notification: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 400 {
		return fmt.Errorf("notification rejected with status %d", resp.StatusCode)
	}
	return nil
}

// Ready reports whether the transport can currently carry requests: the SSE
// stream is live, the session endpoint is known, and no keepalive failure
// has marked it unhealthy. Cleared by Close.
func (t *HTTPTransport) Ready() bool {
	return t.ready.Load() && !t.closed.Load()
}

// failPending fails all in-flight requests with the given error message and
// empties the pending map. Caller-safe from both Close and sseReadLoop
// cleanup: pending channels are buffered(1) so sends never block.
func (t *HTTPTransport) failPending(message string) {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for id, ch := range t.pending {
		ch <- &Response{
			JSONRPC: JSONRPCVersion2,
			Error:   &Error{Code: ErrCodeInternal, Message: message},
		}
		delete(t.pending, id)
	}
}

// Close tears down the transport exactly once: cancels the SSE stream and
// its lifetime context, fails all pending requests, and waits up to 5s for
// the read loop to exit. Idempotent; always returns nil.
func (t *HTTPTransport) Close() error {
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		t.ready.Store(false)

		t.mu.Lock()
		sseCancel := t.sseCancel
		t.mu.Unlock()

		if sseCancel != nil {
			sseCancel()
		}
		// Kill the stream lifetime context: any Connect still mid-flight is
		// torn down and future streams cannot outlive the transport.
		t.streamCancel()
		close(t.closeCh)

		t.failPending("transport closed")

		// The done channel is only closed by the SSE read loop; skip the
		// grace wait when that loop never started (Connect failed or was
		// never called) — otherwise every unconnected client stalls
		// shutdown for the full grace period, sequentially per client.
		if t.readLoopStarted.Load() {
			timer := time.NewTimer(5 * time.Second)
			select {
			case <-t.doneCh:
			case <-timer.C:
			}
			timer.Stop()
		}

		// Re-snapshot: Connect may have installed the stream after the first
		// snapshot (Close raced a mid-flight Connect). Cancel and close
		// outside t.mu — body.Close can block on a parked reader.
		t.mu.Lock()
		if t.sseCancel != nil {
			t.sseCancel()
		}
		sseBody := t.sseBody
		t.sseBody = nil
		t.mu.Unlock()
		if sseBody != nil {
			_ = sseBody.Close()
		}
	})
	return nil
}

// newSSEHandshakeRequest builds the legacy handshake GET and stamps the
// transport headers; an armed-but-unarmed bearer refuses here (review
// round 1, finding 2). Extracted so Connect stays under the complexity
// gate; the returned error names the failing construction step.
func (t *HTTPTransport) newSSEHandshakeRequest(ctx context.Context, sseURLStr string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sseURLStr, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("creating SSE request: %w", err)
	}
	if err := t.setHeaders(req); err != nil {
		return nil, fmt.Errorf("stamping request headers: %w", err)
	}
	return req, nil
}

func (t *HTTPTransport) setHeaders(req *http.Request) error {
	if err := applyTransportHeaders(req, t.cfg); err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	return nil
}

func (t *HTTPTransport) keepaliveLoop() {
	ticker := time.NewTicker(t.cfg.KeepAliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-t.closeCh:
			return
		case <-t.doneCh:
			// Stream died (not via Close): stop pinging a dead session.
			return
		case <-ticker.C:
			// Ping regardless of readiness, bypassing the ready gate via
			// postNotification: after a transient blip the next successful
			// ping restores readiness, so one failed POST cannot brick the
			// client for its lifetime.
			pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := t.postNotification(pingCtx, "ping", nil); err != nil {
				cancel()
				if !t.closed.Load() {
					t.cfg.Logger.Warn("MCP keepalive ping failed", "err", err)
					t.ready.Store(false)
				}
				continue
			}
			cancel()
			// Restore readiness only if the stream is still live: a ping
			// completing exactly as the stream dies must not resurrect the
			// flag on a transport that can never serve again.
			select {
			case <-t.doneCh:
			default:
				if !t.closed.Load() {
					t.ready.Store(true)
				}
			}
		}
	}
}

// maxSSELineBytes bounds a single SSE line: a malicious server must not be
// able to OOM the gateway with one unterminated line.
const maxSSELineBytes = 1 << 20 // 1 MiB

// readBoundedLine reads one '\n'-terminated line, failing if it exceeds
// maxSSELineBytes (ReadString would otherwise grow unbounded).
func readBoundedLine(reader *bufio.Reader) (string, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxSSELineBytes {
			return "", fmt.Errorf("SSE line exceeds %d bytes", maxSSELineBytes)
		}
		switch err {
		case nil:
			return string(line), nil
		case bufio.ErrBufferFull:
			// Line longer than the read buffer; keep accumulating.
		default:
			return "", err
		}
	}
}

// sseFieldValue returns the value of an SSE field line ("data:" / "event:")
// tolerating the missing space real (non-compliant but common) servers emit.
// This is NENYA-197's grammar — the field name is case-sensitive and at most
// ONE optional space separates it from the value; a second space (or any
// other byte) belongs to the value and is the caller's to trim or decode.
// ok is false for non-field lines (comments, other fields). Pre-fix, the
// readers required the canonical "data: " spelling, so no-space frames were
// skipped: the endpoint event never parsed (Connect timed out) and
// stream-pushed JSON-RPC responses were silently dropped (every request
// waited out its full RequestTimeout — AUD-06).
func sseFieldValue(line, field string) (string, bool) {
	if !strings.HasPrefix(line, field+":") {
		return "", false
	}
	return strings.TrimPrefix(line[len(field)+1:], " "), true
}

func readMultiLineEvent(reader *bufio.Reader) string {
	for {
		nextLine, readErr := readBoundedLine(reader)
		if readErr != nil {
			break
		}
		nextLine = strings.TrimSpace(nextLine)
		if nextLine == "" {
			break
		}
		if data, ok := sseFieldValue(nextLine, "data"); ok && data != "" {
			return data
		}
	}
	return ""
}

func (t *HTTPTransport) sseReadLoop(reader *bufio.Reader) {
	defer close(t.doneCh)
	defer func() {
		// The stream died without Close: fail in-flight requests now so
		// they get a transport-level error instead of waiting out their
		// full RequestTimeout.
		t.failPending("SSE stream lost")
		t.mu.Lock()
		body := t.sseBody
		t.sseBody = nil
		t.mu.Unlock()
		if body != nil {
			_ = body.Close()
		}
	}()

	for {
		select {
		case <-t.closeCh:
			return
		default:
		}

		line, err := readBoundedLine(reader)
		if err != nil {
			if !t.closed.Load() {
				t.cfg.Logger.Warn("SSE connection lost, marking transport as not ready", "err", err)
				t.ready.Store(false)
			}
			return
		}

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		var eventType, eventData string

		// NENYA-197's tolerance grammar applies here too (AUD-06): the field
		// name is case-sensitive and at most one optional space separates it
		// from the value — a no-space data line is a real frame, not a
		// non-SSE line to skip (dropping it silently stalled every request
		// waiting for its JSON-RPC response).
		if v, ok := sseFieldValue(line, "event"); ok {
			eventType = v
			eventData = readMultiLineEvent(reader)
		} else if v, ok := sseFieldValue(line, "data"); ok {
			eventData = v
		} else if !strings.HasPrefix(line, ":") {
			continue
		}

		if eventData == "" {
			continue
		}

		select {
		case t.eventCh <- sseEvent{Event: eventType, Data: eventData}:
		case <-t.closeCh:
			return
		}
	}
}

func (t *HTTPTransport) eventDispatchLoop() {
	for {
		select {
		case <-t.closeCh:
			return
		case <-t.doneCh:
			// Stream died (not via Close): stop dispatching events.
			return
		case event := <-t.eventCh:
			if event.Data == "" {
				continue
			}

			if event.Event == "endpoint" {
				endpointURL, ok := t.parseAndValidateEndpoint(event.Data)
				if !ok {
					continue
				}
				t.mu.Lock()
				t.sessionEndpoint = endpointURL
				t.mu.Unlock()
				// Only mark ready if the stream is still live and the
				// transport is not closed (select may pick a ready event
				// case even when closeCh is also ready).
				select {
				case <-t.doneCh:
				default:
					if !t.closed.Load() {
						t.ready.Store(true)
					}
				}
				continue
			}

			var rpcResp Response
			if err := json.Unmarshal([]byte(event.Data), &rpcResp); err != nil {
				t.cfg.Logger.Debug("ignoring non-JSON SSE event", "event", event.Event, "data", event.Data)
				continue
			}

			dispatchJSONRPCResponse(t, rpcResp)
		}
	}
}

func dispatchJSONRPCResponse(t *HTTPTransport, rpcResp Response) {
	if rpcResp.ID == nil {
		return
	}

	var idKey int64
	switch id := rpcResp.ID.(type) {
	case float64:
		idKey = int64(id)
	case int64:
		idKey = id
	default:
		return
	}

	t.pendingMu.Lock()
	ch, ok := t.pending[idKey]
	if ok {
		delete(t.pending, idKey)
	}
	t.pendingMu.Unlock()

	if ok {
		select {
		case ch <- &rpcResp:
		default:
			t.cfg.Logger.Warn("dropping response for pending request, channel full", "id", idKey)
		}
	}
}

// SessionEndpoint returns the dynamic POST endpoint negotiated during the
// SSE handshake, or "" before the handshake completes.
func (t *HTTPTransport) SessionEndpoint() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionEndpoint
}

// parseAndValidateEndpoint validates the dynamic MCP endpoint event: the
// endpoint must share the SSE connection's host. Relative endpoints are
// resolved against the configured origin, matching the handshake path.
func (t *HTTPTransport) parseAndValidateEndpoint(data string) (string, bool) {
	var parsed struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return "", false
	}
	if parsed.Endpoint == "" {
		return "", false
	}
	t.mu.Lock()
	baseHost := t.baseHost
	t.mu.Unlock()
	scheme := "http"
	if u, parseErr := url.Parse(t.cfg.URL); parseErr == nil && u.Scheme != "" {
		scheme = u.Scheme
	}
	endpointURL := parsed.Endpoint
	if !strings.HasPrefix(endpointURL, "http") {
		endpointURL = scheme + "://" + baseHost + endpointURL
	}
	epURL, err := url.Parse(endpointURL)
	if err != nil {
		return "", false
	}
	if epURL.Host != baseHost || epURL.Scheme != scheme {
		t.cfg.Logger.Warn("MCP server sent dynamic endpoint with unexpected origin, rejecting",
			"expected_origin", scheme+"://"+baseHost,
			"got_origin", epURL.Scheme+"://"+epURL.Host, "endpoint", parsed.Endpoint)
		return "", false
	}
	return endpointURL, true
}
