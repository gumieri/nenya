package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/tracing"
	"github.com/nenya/internal/util"
)

// Sentinel errors returned by the Streamable HTTP transport.
var (
	// ErrStreamableUnsupported classifies a server that rejected the
	// Streamable HTTP handshake before any session existed (404/405 on an
	// initialize POST with no established session). TransportAuto falls
	// back to the legacy SSE transport on it; an explicit streamable
	// configuration surfaces it as an ordinary connect failure.
	ErrStreamableUnsupported = errors.New("MCP server does not support the Streamable HTTP transport")
	// ErrSessionExpired classifies a 404 on a POST carrying an established
	// session id (spec: the server terminated or dropped the session). The
	// Client's single-flight recovery rebuilds the transport and re-runs
	// initialize, so the caller replays its call once on the fresh session.
	ErrSessionExpired = errors.New("MCP streamable session expired")
)

// maxStreamableBodyBytes bounds a JSON response body read. Same threat
// model as the legacy per-line SSE cap: a hostile server must not be able
// to OOM the gateway with one oversized response.
const maxStreamableBodyBytes = 1 << 20 // 1 MiB

// StreamableTransport is the MCP Streamable HTTP implementation of the
// Transport interface (JSON-RPC over POST, Mcp-Session-Id lifecycle).
//
// Security posture mirrors the legacy SSE transport: the same-origin
// redirect policy (a cross-origin redirect would hand a configured
// credential header to another host), netutil transport security, bounded
// response bodies, and the same credential classification (401/403 →
// ErrAuthRejected). POSTs go to the configured URL only — there is no
// server-negotiated endpoint to bind.
//
// A transport is single-use once connected: session recovery always builds
// a fresh instance, so a Connect on an already-connected instance is a
// caller bug and is rejected like the legacy transport's.
//
// The transport spawns no long-lived goroutines: every request is parsed on
// the calling goroutine, bounded by RequestTimeout (http.Client.Timeout
// covers body reads). SetGatewayMetrics is retained for interface parity.
type StreamableTransport struct {
	cfg        TransportConfig
	httpClient *http.Client

	connected atomic.Bool
	ready     atomic.Bool
	closed    atomic.Bool
	// session holds the server-assigned Mcp-Session-Id (string). Stored
	// atomically: a response capturing it races nothing — reads happen on
	// the request goroutine before the POST is sent.
	session atomic.Value
	nextID  atomic.Int64
}

// Compile-time proof that the Streamable transport satisfies the interface.
var _ Transport = (*StreamableTransport)(nil)

// NewStreamableTransport creates a Streamable HTTP transport.
func NewStreamableTransport(cfg TransportConfig) *StreamableTransport {
	cfg.setDefaults()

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

	return &StreamableTransport{
		cfg: cfg,
		httpClient: &http.Client{
			// Client.Timeout is the hard backstop covering the whole
			// exchange including the (possibly SSE) body read; ctx bounds
			// are applied by the callers on top.
			Timeout:       cfg.RequestTimeout + 5*time.Second,
			Transport:     transport,
			CheckRedirect: redirectPolicyFor(cfg.URL),
		},
	}
}

// Connect validates the configured URL and marks the transport usable.
// Streamable HTTP has no transport-level handshake — every message rides a
// request-scoped POST — so the MCP initialize handshake (Client) is the
// session establishment; a dead server surfaces on the first POST and is
// handled by the client's recovery path. Concurrent or repeated Connects
// are refused (single-use like the legacy transport); a validation failure
// releases the slot so a corrected configuration may retry.
func (t *StreamableTransport) Connect(_ context.Context) error {
	if t.closed.Load() {
		return ErrTransportClosed
	}
	if t.connected.Swap(true) {
		return ErrTransportAlreadyConnected
	}
	base, err := url.Parse(t.cfg.URL)
	if err != nil {
		t.connected.Store(false)
		return fmt.Errorf("invalid MCP server URL: %w", err)
	}
	if base.Host == "" {
		t.connected.Store(false)
		return fmt.Errorf("invalid MCP server URL: missing host")
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		t.connected.Store(false)
		return fmt.Errorf("invalid MCP server URL: unsupported scheme %q", base.Scheme)
	}
	// NENYA-145: redact userinfo before echoing a configured URL.
	// NENYA-369: credential-shaped query values are redacted too.
	t.cfg.Logger.Debug("MCP streamable transport ready", "url", netutil.SafeURL(t.cfg.URL))
	t.ready.Store(true)
	return nil
}

// SendRequest issues one JSON-RPC request as a POST carrying
// Accept: application/json, text/event-stream and blocks until the matching
// response arrives (JSON body or SSE frames on the same response), ctx is
// canceled, or RequestTimeout elapses.
func (t *StreamableTransport) SendRequest(ctx context.Context, method string, params any) (*Response, error) {
	if t.closed.Load() {
		return nil, ErrTransportClosed
	}
	if !t.ready.Load() {
		return nil, ErrTransportNotReady
	}

	id := t.nextID.Add(1)
	reqBytes, err := json.Marshal(Request{
		JSONRPC: JSONRPCVersion2,
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}

	postCtx, cancel := context.WithTimeout(ctx, t.cfg.RequestTimeout)
	defer cancel()

	httpResp, err := t.post(postCtx, reqBytes)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("POST to MCP server failed: %w", err)
	}
	return t.receive(postCtx, httpResp, id)
}

// SendNotification posts a fire-and-forget JSON-RPC notification, bounded
// by RequestTimeout. Accepts 200 and 202; any 4xx/5xx fails.
func (t *StreamableTransport) SendNotification(ctx context.Context, method string, params any) error {
	if t.closed.Load() {
		return ErrTransportClosed
	}
	if !t.ready.Load() {
		return ErrTransportNotReady
	}

	reqBytes, err := json.Marshal(Notification{
		JSONRPC: JSONRPCVersion2,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return fmt.Errorf("marshaling notification: %w", err)
	}

	postCtx, cancel := context.WithTimeout(ctx, t.cfg.RequestTimeout)
	defer cancel()

	httpResp, err := t.post(postCtx, reqBytes)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("sending notification: %w", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	if httpResp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxStreamableBodyBytes))
		return fmt.Errorf("notification rejected with status %d: %s", httpResp.StatusCode, string(body))
	}
	// Capture the session only from an accepted notification (2xx): the
	// classification-first rule from receive applies here too.
	t.captureSession(httpResp)
	_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096))
	return nil
}

// post sends one JSON-RPC message. Mirrors the legacy sendHTTPPost retry
// semantics (§8): network errors and 5xx retried once more; a refused
// credential (401/403) is permanent and never re-sent; every other 4xx is
// terminal and handed back for classification.
func (t *StreamableTransport) post(ctx context.Context, reqBytes []byte) (*http.Response, error) {
	return util.DoWithRetryResp(ctx, 2, func() (*http.Response, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.URL, bytes.NewReader(reqBytes))
		if reqErr != nil {
			// Deterministic construction failure: retrying it cannot help —
			// mark permanent so the retry helper surfaces it immediately.
			return nil, &util.PermanentError{Err: fmt.Errorf("creating POST request: %w", reqErr)}
		}
		if herr := applyTransportHeaders(httpReq, t.cfg); herr != nil {
			// Armed-but-unarmed cannot heal inside this retry loop —
			// only re-authorization can (review round 1, finding 2).
			return nil, &util.PermanentError{Err: fmt.Errorf("stamping POST headers: %w", herr)}
		}
		if sid := t.sessionID(); sid != "" {
			httpReq.Header.Set("Mcp-Session-Id", sid)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json, text/event-stream")
		// NENYA-488d: propagate the W3C trace context on the streamable
		// JSON-RPC POST — the gateway roots the upstream.mcp_loop span
		// and the server-side leg otherwise starts blind (review round 1
		// MAJOR: this transport has its own builders and was missed; it
		// is the more common path — transport: auto probes streamable
		// first). No span in ctx → no header.
		if tp := tracing.TraceparentFromContext(ctx); tp != "" {
			httpReq.Header.Set("traceparent", tp)
		}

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
			// NENYA-183: a refused credential is classified so the gateway
			// can mark the server unavailable and fail closed. Permanent:
			// the retry helper must not re-send the refused credential
			// (§8: 4xx is never retried).
			_ = resp.Body.Close()
			return nil, &util.PermanentError{Err: classifyConnectStatus(resp.StatusCode)}
		}
		return resp, nil
	})
}

// receive classifies the POST reply and extracts the JSON-RPC response:
// session lifecycle errors (404/405), 202-with-no-deliverable-response,
// JSON bodies, and SSE frames on the same response. The session id is
// captured ONLY from a 2xx reply: a hostile server or middlebox may echo
// an Mcp-Session-Id on a rejection, and capturing it would flip the
// ErrStreamableUnsupported classification into ErrSessionExpired (breaking
// the auto fallback) — classify first, capture second.
func (t *StreamableTransport) receive(ctx context.Context, httpResp *http.Response, id int64) (*Response, error) {
	defer func() { _ = httpResp.Body.Close() }()

	switch {
	case httpResp.StatusCode == http.StatusGone:
		// 410 is the unambiguous removal status in every session state
		// (c255b375): the endpoint is provably gone — recovery must not
		// retry it forever.
		_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096))
		return nil, fmt.Errorf("%w (HTTP %d)", ErrServerGone, httpResp.StatusCode)

	case httpResp.StatusCode == http.StatusNotFound || httpResp.StatusCode == http.StatusMethodNotAllowed:
		_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096))
		if t.sessionID() == "" {
			// No session was ever established: the server rejected the
			// Streamable handshake itself (a legacy-only server 404/405s
			// the POST endpoint).
			return nil, fmt.Errorf("%w (HTTP %d)", ErrStreamableUnsupported, httpResp.StatusCode)
		}
		// Spec: a 404 after the session was established means the server
		// terminated it — recoverable via the client's re-initialize.
		return nil, fmt.Errorf("%w (HTTP %d)", ErrSessionExpired, httpResp.StatusCode)

	case httpResp.StatusCode == http.StatusAccepted:
		// 202 is a notification reply. For a REQUEST it means the response
		// would arrive over the optional GET server stream, which this
		// transport does not run (the gateway loop needs no server-initiated
		// messages) — surface honestly instead of waiting out the timeout.
		_, _ = io.Copy(io.Discard, io.LimitReader(httpResp.Body, 4096))
		return nil, fmt.Errorf("MCP server returned %d for a request; no server stream is running to deliver it", httpResp.StatusCode)

	case httpResp.StatusCode != http.StatusOK:
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, maxStreamableBodyBytes))
		return nil, fmt.Errorf("MCP endpoint returned status %d: %s", httpResp.StatusCode, string(body))
	}
	t.captureSession(httpResp)

	if strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream") {
		return t.readSSEResponse(ctx, httpResp.Body, id)
	}

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, maxStreamableBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading MCP response: %w", err)
	}
	if len(body) > maxStreamableBodyBytes {
		// Truncated by the bound: the parse failure below would read as a
		// confusing "unexpected end of JSON input" — say what happened.
		// Boundary matches the SSE path (an exactly-cap-sized body parses).
		return nil, fmt.Errorf("MCP response body exceeded the %d byte cap", maxStreamableBodyBytes)
	}
	var rpcResp Response
	if uerr := json.Unmarshal(body, &rpcResp); uerr != nil {
		return nil, fmt.Errorf("unmarshaling MCP response: %w", uerr)
	}
	resp, ours, err := responseForID(&rpcResp, id)
	if err != nil {
		return nil, err
	}
	if !ours {
		// Legacy-parity note: unlike awaitResponse (which waits on the
		// async channel), a POST JSON body IS this request's reply — a
		// mismatched id is a broken server, surfaced immediately.
		return nil, fmt.Errorf("MCP response id mismatch: got %v, want %d", rpcResp.ID, id)
	}
	return resp, nil
}

// readSSEResponse consumes an SSE-framed response body until the frame
// carrying the matching JSON-RPC response arrives. Server-pushed
// notifications and unrelated responses are skipped; every data line is
// bounded by readBoundedLine like the legacy stream reader, and each
// event's accumulated data is bounded by maxStreamableBodyBytes total (a
// hostile server streaming data lines without a blank line must not grow
// memory at network speed for the whole request window). Divergence from
// the legacy dispatcher, documented: an ID-less JSON-RPC ERROR frame in
// the response stream surfaces as this request's error (legacy drops
// ID-less frames silently) — on a request-scoped response stream there is
// no later frame that could carry the error elsewhere.
func (t *StreamableTransport) readSSEResponse(ctx context.Context, body io.Reader, id int64) (*Response, error) {
	reader := bufio.NewReader(body)
	var dataLines []string
	total := 0
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		line, err := readBoundedLine(reader)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("MCP SSE response ended before the matching response: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			// Event boundary: the accumulated data lines are one event.
			if len(dataLines) > 0 {
				resp, ours, err := decodeSSEData(dataLines, id)
				if err != nil || ours {
					return resp, err
				}
				dataLines = dataLines[:0]
				total = 0
			}
			continue
		}
		if data, ok := sseFieldValue(line, "data"); ok && data != "" {
			// An empty data value can never contribute to a matchable JSON
			// payload and would grow the slice with zero cap progress —
			// skip it (same shape as the legacy readMultiLineEvent).
			total += len(data)
			if total > maxStreamableBodyBytes {
				return nil, fmt.Errorf("MCP SSE response event exceeded the %d byte cap", maxStreamableBodyBytes)
			}
			dataLines = append(dataLines, data)
		}
		// event:/id:/retry: fields and comments carry nothing this
		// transport needs for response matching.
	}
}

// decodeSSEData decodes one SSE event's joined data lines and matches it
// against the pending request id: unrelated responses and notifications are
// skipped (ours=false, nil error); a matching error response returns
// (nil, true, err); a matching success returns (resp, true, nil).
func decodeSSEData(dataLines []string, id int64) (*Response, bool, error) {
	payload := strings.Join(dataLines, "\n")
	var rpcResp Response
	if err := json.Unmarshal([]byte(payload), &rpcResp); err != nil {
		// Not JSON (server push of an unknown shape): skip the event.
		return nil, false, nil
	}
	return responseForID(&rpcResp, id)
}

// responseForID classifies one decoded JSON-RPC message against the pending
// request id, mirroring the legacy awaitResponse semantics: an ID-less
// error reply surfaces as an error (hostile/broken server), an ID-less
// non-error is a notification (skipped on the SSE path), and a numeric id
// must match. An unrelated response is skipped (ours=false).
func responseForID(rpcResp *Response, id int64) (*Response, bool, error) {
	if rpcResp.ID == nil {
		if rpcResp.Error != nil {
			return nil, true, rpcResp.Error
		}
		return nil, false, nil
	}
	respID, ok := rpcResp.ID.(float64)
	if !ok || int64(respID) != id {
		return nil, false, nil
	}
	if rpcResp.Error != nil {
		return rpcResp, true, rpcResp.Error
	}
	return rpcResp, true, nil
}

// captureSession stores the server-assigned Mcp-Session-Id, if any. The
// spec allows the server to assign it at any response; in practice it is
// the initialize reply.
func (t *StreamableTransport) captureSession(httpResp *http.Response) {
	if sid := httpResp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.session.Store(sid)
	}
}

// sessionID returns the established session id or "" when none exists.
func (t *StreamableTransport) sessionID() string {
	if v, ok := t.session.Load().(string); ok {
		return v
	}
	return ""
}

// Ready reports whether the transport can carry a request.
func (t *StreamableTransport) Ready() bool {
	return t.connected.Load() && !t.closed.Load()
}

// Close terminates the session (DELETE with Mcp-Session-Id when one was
// established) and closes the transport. Best-effort: a failed DELETE is
// logged at Debug and does not fail the close — the server-side session
// expires on its own.
func (t *StreamableTransport) Close() error {
	if !t.closed.CompareAndSwap(false, true) {
		return nil
	}
	t.ready.Store(false)
	sid := t.sessionID()
	if sid == "" || !t.connected.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), t.cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.cfg.URL, http.NoBody)
	if err != nil {
		t.cfg.Logger.Debug("MCP streamable session delete skipped", "err", err)
		return nil //nolint:nilerr // best-effort teardown
	}
	if herr := applyTransportHeaders(req, t.cfg); herr != nil {
		// Armed-but-unarmed refuses the teardown request too (review
		// round 1, finding 2) — the session delete is best-effort, so
		// the refusal logs and stands down rather than half-sending.
		t.cfg.Logger.Debug("MCP streamable session delete refused", "err", herr)
		return nil
	}
	// Deliberately detached from any request context (Background +
	// timeout): best-effort teardown that must outlive the caller — so
	// no W3C traceparent is propagated here; the server-side leg of a
	// DEAD request's trace would be noise (NENYA-488d, review round 1).
	req.Header.Set("Mcp-Session-Id", sid)
	resp, err := t.httpClient.Do(req)
	if err != nil {
		t.cfg.Logger.Debug("MCP streamable session delete failed", "err", err)
		return nil //nolint:nilerr // best-effort teardown
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	t.cfg.Logger.Debug("MCP streamable session delete", "status", resp.StatusCode)
	return nil
}

// SetGatewayMetrics satisfies the Transport interface. The Streamable
// transport spawns no goroutines of its own, so there is nothing to track
// — the call is accepted and ignored (the legacy transport tracks its SSE
// reader/keepalive goroutines through the same hook).
func (t *StreamableTransport) SetGatewayMetrics(_ *infra.Metrics) {}
