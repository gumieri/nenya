package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

func (p *Proxy) handlePassthrough(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, keyRef string) {
	ctxLogger := gw.Logger.With("operation", "passthrough", "api_key", keyRef)
	provider, providerName, subPath, upstreamURL, herr := resolvePassthroughRequest(gw, w, r, ctxLogger)
	if herr != nil {
		return
	}

	bodyBytes, berr := readPassthroughBody(gw, w, r, providerName)
	if renderBodyReadError(w, berr) {
		return
	}

	ctx, cancel := buildPassthroughContextAndCancel(r.Context(), provider)
	defer cancel()

	ctxLogger = ctxLogger.With(
		"provider", providerName,
		"method", r.Method,
		"path", subPath,
	)

	// Gateway Hardening II (round 3): the head-await circuit gates the
	// INITIAL dispatch too — an open circuit fails fast with zero upstream
	// dispatches instead of feeding a poisoned provider one request per
	// client attempt (Allow consumes a half-open probe slot; the commit
	// path records success, so a recovered provider re-admits).
	if gw.AgentState != nil && !gw.AgentState.CB.Allow(headAwaitCBKey("proxy", providerName)) {
		ctxLogger.Warn("passthrough dispatch gated by open circuit", "provider", providerName)
		writeStructuredError(w, http.StatusBadGateway, infra.ErrorKindNetworkError, "Upstream provider error")
		return
	}

	resp, err := p.executePassthroughUpstream(gw, ctx, r, upstreamURL, bodyBytes, provider)
	if err != nil {
		ctxLogger.Error("upstream request failed", "err", err)
		writeStructuredError(w, http.StatusBadGateway, infra.ErrorKindNetworkError, "Upstream provider error")
		return
	}
	defer func() {
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()

	contentType := resp.Header.Get("Content-Type")
	isSSE := strings.Contains(contentType, "text/event-stream")
	if !isSSE {
		// Non-SSE responses count at round-trip success (the pre-guard
		// site — round 2: the SSE move-to-commit must not drop JSON/binary
		// passthrough traffic from the stats).
		gw.Stats.RecordRequest("proxy:"+providerName, 0)
		gw.Metrics.RecordUpstreamRequest("proxy:"+providerName, "", providerName)
	}
	var lastHeadVerdict headAwaitVerdict
	if isSSE {
		// Gateway Hardening II (e0b02d44): hold the SSE head before the
		// first client write — headers copy AFTER the guard, so a failed
		// attempt's headers (Set-Cookie, rate-limit CORS surfaces) never
		// contaminate the retried stream or the structured 502.
		maxAttempts := passthroughMaxAttempts(gw, provider)
		guarded := func() (*http.Response, error) {
			if gw.AgentState != nil && !gw.AgentState.CB.Allow(headAwaitCBKey("proxy", providerName)) {
				// The head-await charges opened this circuit: fail fast
				// (round 2: the charge must gate, not just count).
				return nil, fmt.Errorf("circuit open for proxy:%s", providerName)
			}
			return p.executePassthroughUpstream(gw, ctx, r, upstreamURL, bodyBytes, provider)
		}
		var ok bool
		resp, lastHeadVerdict, ok = p.awaitPassthroughStreamHead(gw, ctx, resp, providerName, guarded, maxAttempts)
		if !ok {
			kind := resolveHeadAwaitErrorKind(lastHeadVerdict)
			ctxLogger.Warn("passthrough stream head failed on every attempt",
				"provider", providerName, "attempts", maxAttempts, "outcome", string(kind))
			writeStructuredError(w, http.StatusBadGateway, kind, "Upstream provider error")
			return
		}
		// Round 2: a retry may degrade to non-SSE — re-evaluate the relay
		// path from the FINAL response instead of piping JSON through the
		// SSE pipe. Counting happens once on the committed response (the
		// degraded case was never counted pre-guard — it was SSE-headed).
		isSSE = strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
		gw.Stats.RecordRequest("proxy:"+providerName, 0)
		gw.Metrics.RecordUpstreamRequest("proxy:"+providerName, "", providerName)
	}

	ctxLogger.Info("upstream response", "status", resp.StatusCode)

	routing.CopyHeaders(resp.Header, w.Header())
	w.WriteHeader(resp.StatusCode)

	if isSSE {
		timeout := resolveStreamIdleTimeout(gw, providerName)
		p.pipeSSE(pipeSSEOpts{
			Ctx:                ctx,
			Gw:                 gw,
			Logger:             ctxLogger,
			Src:                resp.Body,
			Dst:                w,
			ProviderName:       providerName,
			StallTimeout:       timeout,
			ClientStallTimeout: resolveStreamStallTimeout(gw),
		})
	} else {
		writeUpstreamResponse(ctx, w, resp, ctxLogger)
	}
}

// resolvePassthroughRequest validates a /proxy/* request and resolves the
// dispatch coordinates (validate → resolve: provider lookup, credential
// presence, endpoint path, traversal safety, rate limit). A non-nil error
// has ALREADY been rendered to w (writeStructuredError / the rate-limit
// rejection shape); the caller stops without writing again. Every rejection
// keeps its Warn line (review round 1: traversal probes and decode failures
// are security telemetry, not silent rejects).
func resolvePassthroughRequest(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, ctxLogger *slog.Logger) (*config.Provider, string, string, string, *httpError) {
	reject := func(code int, kind infra.ErrorKind, message, warn string) (*config.Provider, string, string, string, *httpError) {
		if warn != "" {
			ctxLogger.Warn(warn, "path", r.URL.Path)
		}
		writeStructuredError(w, code, kind, message)
		return nil, "", "", "", &httpError{Code: code, Message: message, Kind: kind}
	}
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segments) < 2 {
		return reject(http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Invalid passthrough path format", "invalid path format")
	}
	providerName := segments[1]
	if providerName == "" {
		return reject(http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Missing provider name", "missing provider name")
	}
	provider, ok := gw.Providers[providerName]
	if !ok {
		ctxLogger.Warn("unknown provider", "provider", providerName)
		writeStructuredError(w, http.StatusNotFound, infra.ErrorKindModelNotFound, "Unknown provider")
		return nil, "", "", "", &httpError{Code: http.StatusNotFound, Message: "Unknown provider", Kind: infra.ErrorKindModelNotFound}
	}
	if provider.APIKey == "" && provider.AuthStyle != config.AuthStyleNone {
		ctxLogger.Warn("provider not configured", "provider", providerName)
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Provider not configured")
		return nil, "", "", "", &httpError{Code: http.StatusServiceUnavailable, Message: "Provider not configured", Kind: infra.ErrorKindInternal}
	}
	if len(segments) < 3 {
		return reject(http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Missing endpoint path", "missing endpoint path")
	}
	subPath := path.Join(segments[2:]...)
	decodedPath, err := url.PathUnescape(subPath)
	if err != nil {
		return reject(http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Invalid path", "path decode failed")
	}
	cleanPath := path.Clean(decodedPath)
	if strings.Contains(cleanPath, "..") || strings.Contains(decodedPath, "..") {
		return reject(http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Invalid path", "path traversal attempt")
	}
	subPath = cleanPath

	if allowed, rej := gw.RateLimiter.CheckDetailed(provider.Name, provider.BaseURL, 0); !allowed {
		gw.Metrics.RecordRateLimitRejected(infra.ExtractHost(provider.BaseURL))
		writeRateLimitRejection(gw.Logger, w, provider.Name, rej)
		return nil, "", "", "", &httpError{Code: http.StatusTooManyRequests, Message: "rate limited", Kind: infra.ErrorKindRateLimited}
	}
	upstreamURL := buildPassthroughURL(provider, subPath, r.URL.RawQuery)
	return provider, providerName, subPath, upstreamURL, nil
}

// executePassthroughUpstream performs the retried upstream HTTP round-trip for passthrough.
func (p *Proxy) executePassthroughUpstream(gw *gateway.NenyaGateway, ctx context.Context, r *http.Request, upstreamURL string, bodyBytes []byte, provider *config.Provider) (*http.Response, error) {
	maxAttempts := passthroughMaxAttempts(gw, provider)
	return p.doUpstreamRoundTrip(ctx, gw, r.Method, upstreamURL, bodyBytes, provider.Name, "", r.Header, r.Header.Get("Content-Type"), maxAttempts)
}

// passthroughMaxAttempts resolves the passthrough dispatch retry budget
// (per-provider override, else the governance default) — shared by the
// round-trip and the Gateway Hardening II head-await loop (e0b02d44).
func passthroughMaxAttempts(gw *gateway.NenyaGateway, provider *config.Provider) int {
	if provider.MaxRetryAttempts > 0 {
		return provider.MaxRetryAttempts
	}
	return gw.Config.Governance.EffectiveMaxRetryAttempts()
}

func readPassthroughBody(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, providerName string) ([]byte, *httpError) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
		return nil, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, gw.Config.Server.MaxBodyBytes)
	defer func() { _ = r.Body.Close() }()
	return readRequestBody(r, gw, "failed to read passthrough request body", "provider", providerName)
}

func buildPassthroughURL(provider *config.Provider, subPath, rawQuery string) string {
	upstreamURL := provider.BaseURL + "/" + subPath
	if rawQuery != "" {
		upstreamURL += "?" + rawQuery
	}
	return upstreamURL
}

func buildPassthroughContextAndCancel(ctx context.Context, provider *config.Provider) (context.Context, func()) {
	if provider.TimeoutSeconds > 0 {
		timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(provider.TimeoutSeconds)*time.Second)
		return timeoutCtx, cancel
	}
	return ctx, func() {}
}

// pipeSSE streams SSE data from src to dst with stall detection.
// When stallTimeout is 0, stall detection is disabled and data is copied directly.
// pipeSSEOpts groups the passthrough SSE copier's inputs (AGENTS.md §11).
type pipeSSEOpts struct {
	Ctx          context.Context
	Gw           *gateway.NenyaGateway
	Logger       *slog.Logger
	Src          io.Reader
	Dst          http.ResponseWriter
	ProviderName string
	StallTimeout time.Duration
	// ClientStallTimeout is the per-write client-stall deadline (NENYA-155);
	// 0 disables.
	ClientStallTimeout time.Duration
}

// pipeSSE copies SSE data from src to dst with stall detection. Known caveat
// (accepted): the copier does not parse frames, so an upstream that sends
// [DONE] and then holds the connection open trips the idle timer after
// logical completion and appends a second terminal — spec-compliant clients
// stop at [DONE], but the stall counter can over-count.
func (p *Proxy) pipeSSE(o pipeSSEOpts) {
	if o.StallTimeout <= 0 {
		p.pipeSSERaw(o)
		return
	}

	stallR := newStallReader(o.Ctx, o.Src, o.StallTimeout, 0)
	buf := make([]byte, 4096)
	defer func() {
		stallR.Stop()
		_, _ = stallR.DrainPending(100 * time.Millisecond)
	}()

	for {
		n, err := stallR.Read(buf)
		if n > 0 {
			ArmClientWriteDeadline(o.Dst, o.ClientStallTimeout)
			if _, writeErr := o.Dst.Write(buf[:n]); writeErr != nil {
				p.handlePassthroughWriteError(o.Gw, o.Logger, o.ProviderName, writeErr)
				return
			}
			flushPassthrough(o.Dst)
		}
		if err != nil {
			p.handlePassthroughReadError(o.Gw, o.Logger, o.Dst, o.ProviderName, err)
			return
		}

		if o.Ctx.Err() != nil {
			o.Logger.Debug("passthrough SSE stream canceled by context")
			return
		}
	}
}

// flushPassthrough flushes when the response writer supports it.
func flushPassthrough(dst http.ResponseWriter) {
	if flusher, ok := dst.(http.Flusher); ok {
		flusher.Flush()
	}
}

// pipeSSERaw copies SSE data from src to dst without stall detection.
func (p *Proxy) pipeSSERaw(o pipeSSEOpts) {
	buf := make([]byte, 4096)
	for {
		n, err := o.Src.Read(buf)
		if n > 0 {
			ArmClientWriteDeadline(o.Dst, o.ClientStallTimeout)
			if _, writeErr := o.Dst.Write(buf[:n]); writeErr != nil {
				p.handlePassthroughWriteError(o.Gw, o.Logger, o.ProviderName, writeErr)
				return
			}
			flushPassthrough(o.Dst)
		}
		if err != nil {
			if err != io.EOF {
				o.Logger.Debug("passthrough SSE read error", "err", err)
			}
			return
		}
		if o.Ctx.Err() != nil {
			o.Logger.Debug("passthrough SSE stream canceled by context")
			return
		}
	}
}

// handlePassthroughWriteError resolves a client write error on the passthrough
// SSE path (NENYA-155): a per-write deadline timeout is classified
// client_stalled — the peer stopped reading — and recorded, never charged to
// provider health. There is no fallback chain here, and no terminal can be
// delivered to a socket that is not draining.
func (p *Proxy) handlePassthroughWriteError(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, providerName string, err error) {
	if isWriteTimeout(err) {
		ctxLogger.Info("passthrough SSE client stalled, aborting upstream copy",
			"provider", providerName)
		if gw != nil {
			gw.Metrics.RecordClientStalled("", providerName)
		}
		return
	}
	ctxLogger.Debug("SSE write error", "err", err)
}

// handlePassthroughReadError resolves a stalled-reader error on the passthrough
// SSE path: a stall must not abort silently — the client gets the same
// structured gateway_error terminal (error_kind=provider_timeout, NENYA-156)
// as the chat path, plus stall telemetry. The copier is a raw byte copier, so
// the terminal is ALWAYS separated by an event boundary first (a blank line is
// a spec no-op at a true boundary): gluing it onto a truncated final event is
// the NENYA-169 defect class. Other errors are logged only.
func (p *Proxy) handlePassthroughReadError(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, dst http.ResponseWriter, providerName string, err error) {
	if !errors.Is(err, errStreamStalled) {
		if err != io.EOF {
			ctxLogger.Debug("passthrough SSE read error", "err", err)
		}
		return
	}
	ctxLogger.Warn("passthrough SSE stream stalled, emitting stall terminal",
		"provider", providerName)
	// A blank line at a true boundary is a no-op for SSE parsers.
	ArmClientWriteDeadline(dst, resolveStreamStallTimeout(gw))
	_, _ = dst.Write([]byte("\n\n"))
	_, _ = dst.Write(stallSSEFrames())
	flushPassthrough(dst)
	if gw != nil {
		gw.Metrics.RecordStreamStall("", providerName)
	}
}
