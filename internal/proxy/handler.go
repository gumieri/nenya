package proxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/pprof"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/auth"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/util"
)

// MaxModelNameLength is the maximum allowed length for model names.
const MaxModelNameLength = 256

// fallbackAuthBodyLimit bounds the auth-time body read on chat routes when
// the server configuration carries no MaxBodyBytes.
const fallbackAuthBodyLimit = 10 << 20

// Proxy handles HTTP requests and routes them to upstream AI providers.
type Proxy struct {
	gw          atomic.Pointer[gateway.NenyaGateway]
	ShutdownCtx context.Context
	Shutdown    atomic.Bool
	// autoSaveWG tracks fire-and-forget MCP auto-save goroutines so the
	// drain sequence can wait (bounded) for a mid-CallTool save to finish
	// instead of killing it at process exit.
	autoSaveWG sync.WaitGroup
}

// StoreGateway sets the gateway instance for the proxy.
func (p *Proxy) StoreGateway(gw *gateway.NenyaGateway) {
	p.gw.Store(gw)
}

// Gateway returns the current gateway instance.
func (p *Proxy) Gateway() *gateway.NenyaGateway {
	return p.gw.Load()
}

// WaitAutoSave blocks until all in-flight MCP auto-save goroutines have
// finished or the context is done, whichever comes first. Called during
// drain so shutdown cannot kill an auto-save mid-CallTool.
func (p *Proxy) WaitAutoSave(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		p.autoSaveWG.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// ServeHTTP handles incoming HTTP requests and routes them to appropriate handlers.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer p.recoverPanic(w)

	// Anti-sniffing hardening (code-scanning #32/#33): the gateway serves
	// HTML only via the opt-in /debug/pprof surfaces — every other response
	// is application/json, text/event-stream, or text/plain, relayed
	// verbatim to non-browser API clients — and nosniff forbids a browser
	// from content-sniffing a non-HTML payload into an HTML execution
	// context. Set at the entry so every route (structured errors, metrics,
	// SSE, passthrough) carries it, before any handler writes headers.
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if p.Shutdown.Load() {
		// Drain window: the signal arrived and the listener is closing,
		// but in-flight requests are still completing. Reject anything
		// new instead of accepting work the process cannot finish.
		w.Header().Set("Retry-After", "5")
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Server is shutting down")
		return
	}

	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}

	// AUD-07 (NENYA-215): admission is gated on the loaded gateway's drain
	// state. A reload swaps in the new gateway FIRST and only then drains
	// the old one; a request that already loaded the swapped-out gateway is
	// refused here instead of being served from closing resources
	// (destroyed SecureMem, closed MCP clients). Every route is gated —
	// with one exemption: GET /healthz. The Kubernetes liveness probe polls
	// /healthz on a window comparable to the drain bound, so a 503 during a
	// long-stream drain would get the pod killed mid-drain, defeating the
	// drain it is meant to observe; healthz reads only status fields and
	// the engine probe (no SecureMem/MCP use), so it is drain-safe.
	healthProbe := r.Method == http.MethodGet && r.URL.Path == "/healthz"
	if !healthProbe {
		release, ok := gw.EnterRequest()
		if !ok {
			w.Header().Set("Retry-After", "2")
			writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway is draining for reload")
			return
		}
		defer release()
	}

	// DNS-rebinding hardening (NENYA-34): browser-context requests are
	// refused unless explicitly allowlisted, on every route including the
	// no-auth GET surfaces.
	if p.enforceBrowserGuard(gw, w, r) {
		return
	}

	if handler := p.resolveRoute(r.URL.Path); handler != nil {
		handler(gw, w, r)
		return
	}
	writeStructuredError(w, http.StatusNotFound, infra.ErrorKindInvalidRequest, "Not Found")
}

type routeHandler func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request)

func (p *Proxy) recoverPanic(w http.ResponseWriter) {
	if rec := recover(); rec != nil {
		if gw := p.Gateway(); gw != nil {
			gw.Logger.Error("panic recovered", "err", rec)
			gw.Metrics.RecordPanic()
		}
		writeStructuredError(w, http.StatusInternalServerError, infra.ErrorKindInternal, "Internal Server Error")
	}
}

// hasPathPrefix reports whether p addresses base or a path UNDER it, with a
// segment boundary: "/v1/responsesXYZ" is NOT under "/v1/responses" (AUD-20).
// A bare strings.HasPrefix match let undeclared paths route to a prefix
// handler and be forwarded upstream as if the client had declared them.
func hasPathPrefix(p, base string) bool {
	if !strings.HasPrefix(p, base) {
		return false
	}
	if len(p) == len(base) {
		return true
	}
	// A base that already ends in "/" (e.g. "/proxy/") is a segment prefix by
	// construction; otherwise the next byte must open a new segment.
	if strings.HasSuffix(base, "/") {
		return true
	}
	return p[len(base)] == '/'
}

func (p *Proxy) resolveRoute(path string) routeHandler {
	type entry struct {
		prefix  bool
		pattern string
		handler func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request)
	}

	handlers := []entry{
		{false, "/healthz", p.chainHealthz},
		{false, "/statsz", p.chainStats},
		{false, "/metrics", p.chainMetrics},
		{true, "/debug/pprof", p.chainAuthPprof},
		{false, "/v1/models", p.chainModels},
		{false, "/v1/chat/completions", p.chainChat},
		{false, "/v1/messages", p.chainChat},
		{false, "/v1/messages/count_tokens", p.chainCountTokens},
		{false, "/v1/chat/completions/count_tokens", p.chainChatCountTokens},
		{false, "/v1/systemone", p.chainSystemOne},
		{false, "/v1/embeddings", p.chainEmbeddings},
		{true, "/v1/responses", p.chainResponses},
		{true, "/proxy/", p.chainProxy},
		{true, "/v1/files", p.chainFiles},
		{true, "/v1/batches", p.chainBatches},
		{true, "/v1/images/generations", p.chainImages},
		{true, "/v1/audio/transcriptions", p.chainAudioTranscriptions},
		{true, "/v1/audio/speech", p.chainAudioSpeech},
		{true, "/v1/moderations", p.chainModerations},
		{true, "/v1/rerank", p.chainRerank},
		{true, "/v1/a2a", p.chainA2A},
		{false, "/v1/pipeline/preview", p.chainPipelinePreview},
	}

	for _, e := range handlers {
		if e.prefix {
			if hasPathPrefix(path, e.pattern) {
				return e.handler
			}
		} else if e.pattern == path {
			return e.handler
		}
	}
	return nil
}

// chainEndpoint wraps a handler with optional method validation, authentication,
// and metrics observation. This eliminates repetition across all chain methods.
func (p *Proxy) chainEndpoint(method, path string, requireAuth bool, handler func(*gateway.NenyaGateway, http.ResponseWriter, *http.Request, *config.ApiKey)) func(*gateway.NenyaGateway, http.ResponseWriter, *http.Request) {
	return func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
		if method != "" && r.Method != method {
			writeStructuredError(w, http.StatusMethodNotAllowed, infra.ErrorKindInvalidRequest, "Method Not Allowed")
			return
		}
		var apiKey *config.ApiKey
		var ok bool
		if requireAuth {
			// f52630ed (round 2): authentication may transparently replace
			// r.Body with a budget-carrying decoded stream, and net/http
			// only closes the PRE-handler body it captured — every path
			// that never reads the replaced body (GET /v1/models, 429
			// denials, method early-returns, pprof) would leak the decoded
			// reservation permanently. Close whatever is installed when
			// this chain returns (releaseCloser's release is idempotent;
			// double-closing an untouched net/http body is safe).
			defer func() { _ = r.Body.Close() }()
			apiKey, ok = p.authenticateAndAuthorize(r, w)
			if !ok {
				return
			}
		}
		infra.ObserveHTTPFunc(gw.Metrics, func(w http.ResponseWriter, r *http.Request) {
			handler(gw, w, r, apiKey)
		})(w, r)
	}
}

func (p *Proxy) chainHealthz(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodGet, "/healthz", false, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleHealthz(w, r)
	})(gw, w, r)
}

func (p *Proxy) chainStats(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	unauth := telemetryUnauthenticated(gw)
	p.chainEndpoint(http.MethodGet, "/statsz", !unauth, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		// NENYA-144 format negotiation: ?format=json (the default, the
		// historical payload) or ?format=text for a deterministic flat
		// rendering for agent/CLI consumers. Auth rules are unchanged, and
		// pagination is N/A by design: the per-model series family is bounded
		// by the label guard, so the whole snapshot fits one response. The
		// negotiation sits inside the HTTP observer so 400s are counted too.
		infra.ObserveHTTP(gw.Metrics, func(w http.ResponseWriter) {
			switch r.URL.Query().Get("format") {
			case "", "json":
				p.handleStats(w, unauth)
			case "text":
				p.handleStatsText(w, unauth)
			default:
				writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest,
					"unsupported format: expected ?format=json or ?format=text")
			}
		})(w, r)
	})(gw, w, r)
}

func (p *Proxy) chainMetrics(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	unauth := telemetryUnauthenticated(gw)
	p.chainEndpoint(http.MethodGet, "/metrics", !unauth, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleMetrics(w, r)
	})(gw, w, r)
}

// telemetryUnauthenticated reports whether the operator restored the legacy
// no-auth telemetry behavior (server.telemetry_unauthenticated, NENYA-131).
// The flag is intended for loopback-only listeners; the default keeps
// /statsz and /metrics behind authentication (the read-only role suffices).
func telemetryUnauthenticated(gw *gateway.NenyaGateway) bool {
	return gw != nil && gw.Config.Server.TelemetryUnauthenticated
}

func (p *Proxy) chainAuthPprof(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint("", "/debug/pprof", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handlePprof(w, r)
	})(gw, w, r)
}

func (p *Proxy) chainModels(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodGet, "/v1/models", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		infra.ObserveHTTPFunc(gw.Metrics, p.handleModelsShim(gw))(w, r)
	})(gw, w, r)
}

func (p *Proxy) chainChat(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/chat/completions", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleChatCompletions(gw, w, r, apiKey)
	})(gw, w, r)
}

func (p *Proxy) chainCountTokens(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/messages/count_tokens", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		infra.ObserveHTTPFunc(gw.Metrics, p.handleCountTokens(gw))(w, r)
	})(gw, w, r)
}

func (p *Proxy) chainChatCountTokens(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/chat/completions/count_tokens", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		infra.ObserveHTTPFunc(gw.Metrics, p.handleCountTokens(gw))(w, r)
	})(gw, w, r)
}

// handleCountTokens serves POST /v1/messages/count_tokens and POST
// /v1/chat/completions/count_tokens (6e4343be): the gateway-consistent
// NENYA-157 composition — message text, tool/response_format declarations,
// image pixel-area tokens, 4-token framing — with the model's learned
// cl100k drift ratio applied (CalibratedRequestTokens, NENYA-135: the
// calibration loop records exactly this composed measure, so the ratio
// corrects it directly; unobserved models calibrate to raw) — instead of a
// provider round-trip. The body is counted as-received (shape-agnostic: the
// composition reads messages/tools/images from either wire shape).
func (p *Proxy) handleCountTokens(gw *gateway.NenyaGateway) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBodyCapped(w, r, gw.Config.Server.MaxBodyBytes)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeStructuredError(w, http.StatusRequestEntityTooLarge, infra.ErrorKindPayloadTooLarge, "count_tokens body too large")
			} else {
				// A non-size read error (client abort mid-body) is not an
				// oversize body — round-1 NIT-1.
				writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest, "count_tokens body could not be read")
			}
			return
		}
		var payload map[string]interface{}
		if err := json.Unmarshal(body, &payload); err != nil {
			gw.Logger.Warn("count_tokens: failed to parse JSON body", "err", err)
			writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest, "count_tokens body must be a JSON object")
			return
		}
		if payload == nil {
			// A JSON null decodes to a nil map without error — reject it
			// like any other non-object body (round-1 NIT-3).
			writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest, "count_tokens body must be a JSON object")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": gw.CalibratedRequestTokens(payload)})
	}
}

func (p *Proxy) chainEmbeddings(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/embeddings", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleEmbeddings(gw, w, r, apiKey)
	})(gw, w, r)
}

func (p *Proxy) chainSystemOne(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/systemone", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleSystemOne(gw, w, r, apiKey)
	})(gw, w, r)
}

func (p *Proxy) chainResponses(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint("", "/v1/responses", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handleResponses(gw, w, r, apiKey)
	})(gw, w, r)
}

func (p *Proxy) chainProxy(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint("", "/proxy/", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handlePassthrough(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainFiles(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint("", "/v1/files", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleFiles(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainBatches(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint("", "/v1/batches", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleBatches(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainImages(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/images/generations", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleImages(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainAudioTranscriptions(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/audio/transcriptions", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleAudioTranscriptions(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainAudioSpeech(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/audio/speech", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleAudioSpeech(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainModerations(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/moderations", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleModerations(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainRerank(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/rerank", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleRerank(gw, w, r, keyRef)
	})(gw, w, r)
}

func (p *Proxy) chainA2A(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/a2a", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		keyRef := ""
		if apiKey != nil {
			keyRef = apiKey.Name
		}
		p.handleA2A(gw, w, r, keyRef)
	})(gw, w, r)
}

// authenticateAndAuthorize validates the token and enforces RBAC permissions.
// Returns the matched ApiKey and a boolean indicating success.
func (p *Proxy) authenticateAndAuthorize(r *http.Request, w http.ResponseWriter) (*config.ApiKey, bool) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return nil, false
	}

	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		p.logAuthWarning(gw, "missing or malformed Authorization header", r)
		gw.Metrics.RecordAuthFailure("missing_header")
		writeStructuredError(w, http.StatusUnauthorized, infra.ErrorKindAuthFailed, "Unauthorized")
		return nil, false
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))

	apiKey, ok := p.resolveAuthenticatedKey(gw, clientToken)
	if !ok {
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed, "Forbidden")
		return nil, false
	}

	// Primary token has full access — skip RBAC (but NOT the transparent
	// request decode: every credential path decodes before any body read,
	// or the admin credential alone would ship compressed bodies to the
	// handlers and 400 on every gzip request — round 1).
	if apiKey == nil {
		primary := &config.ApiKey{Name: "primary", Roles: []string{"admin"}, Enabled: true}
		if !p.decodeInboundBody(gw, w, r, primary) {
			return nil, false
		}
		gw.Metrics.RecordAuthSuccess("client_token", "primary")
		return primary, true
	}

	if !apiKey.Enabled {
		gw.Metrics.IncAuthDenials(apiKey.Name, "disabled")
		p.logAuthDenial(gw, apiKey, "disabled key", r)
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed, "Forbidden")
		return nil, false
	}

	// Fail closed on an unparseable expiry (NENYA-196): load validation
	// rejects it, so reaching here means the key bypassed validation —
	// treat it as unusable rather than as never expiring.
	if reason, expired := expiredKeyReason(apiKey); expired {
		gw.Metrics.IncAuthDenials(apiKey.Name, reason)
		p.logAuthDenial(gw, apiKey, reason+" key", r)
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed, "Forbidden")
		return nil, false
	}

	// Enforce endpoint-level RBAC.
	if !auth.AuthorizeEndpoint(apiKey, r.Method, r.URL.Path) {
		gw.Metrics.IncAuthDenials(apiKey.Name, "endpoint")
		p.logAuthDenial(gw, apiKey, fmt.Sprintf("endpoint %s %s", r.Method, r.URL.Path), r)
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed, "Forbidden")
		return nil, false
	}

	// f52630ed: transparent request decompression AFTER authentication —
	// Bearer auth is header-based, so an unauthenticated gzip bomb 401s
	// without decompressing a single byte, and RBAC endpoint denials 403
	// before any decode work. Decode runs BEFORE the body-scoping read so
	// agent scoping and every downstream body cap bound the DECOMPRESSED
	// size; all authed body-reading endpoints (chat routes, /v1/embeddings,
	// /v1/responses, /proxy/*) decode here.
	if !p.decodeInboundBody(gw, w, r, apiKey) {
		return nil, false
	}

	// Agent-level authorization for the chat wire routes: both carry a
	// top-level "model" field, and resolveRoute maps them to the same
	// handler (see isChatRoute). /v1/responses is handled by its handler
	// (handleResponses) which reads the body for the model field and
	// performs RBAC checks there.
	if isChatRoute(r.URL.Path) && !p.enforceChatAgentScoping(gw, w, r, apiKey) {
		return nil, false
	}

	// Per-key request rate limit (NENYA-20): enforced after authz so
	// authorization denials take precedence over throttling.
	if apiKey.RatelimitMaxRPM > 0 && !gw.KeyUsage.AllowRequest(apiKey.Name, apiKey.RatelimitMaxRPM) {
		gw.Metrics.IncAuthDenials(apiKey.Name, "rate_limited")
		p.logAuthDenial(gw, apiKey, "key rpm limit exceeded", r)
		writeStructuredError(w, http.StatusTooManyRequests, infra.ErrorKindRateLimited, "API key rate limit exceeded")
		return nil, false
	}

	gw.Metrics.RecordAuthSuccess("api_key", apiKey.Name)
	return apiKey, true
}

// expiredKeyReason reports whether an API key's expiry has passed or is
// unparseable. Returns the denial reason and expired=true when the key
// must be refused; expired=false means no expiry or still valid.
func expiredKeyReason(apiKey *config.ApiKey) (string, bool) {
	if apiKey.ExpiresAt == "" {
		return "", false
	}
	expiresAt, err := time.Parse(time.RFC3339, apiKey.ExpiresAt)
	if err != nil {
		return "invalid_expiry", true
	}
	if time.Now().After(expiresAt) {
		return "expired", true
	}
	return "", false
}

// decodeInboundBody transparently decompresses a gzip/x-gzip request body
// after authentication (f52630ed); on failure it records the auth denial
// telemetry, writes the structured error, and returns false. Both
// credential paths — the primary token and API keys — decode before any
// body read, so no authed handler ever receives a still-compressed body.
func (p *Proxy) decodeInboundBody(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) bool {
	if herr := p.decodeRequestEnvelope(gw, r, gw.Config.Server.MaxBodyBytes); herr != nil {
		// Auth-denial telemetry: a failing decode after successful
		// authentication was previously invisible to auth metrics
		// (round 2) — only request_compression saw it.
		gw.Metrics.IncAuthDenials(apiKey.Name, decodeDenialReason(herr.Code))
		writeStructuredError(w, herr.Code, herr.Kind, herr.Message)
		return false
	}
	return true
}

// decodeDenialReason maps a decode rejection onto the closed auth-denial
// reason vocabulary (round 2). The decode-budget backpressure 503 is a
// decompression-budget refusal, not a rate limit — it records
// "decode_failed" (operator decision 2026-12-13, issue 1105c62b; renamed
// from the previously odd "rate_limited" mapping; the shipped Grafana
// panel groups denials by reason and picks the value up automatically).
func decodeDenialReason(code int) string {
	switch code {
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusServiceUnavailable:
		return "decode_failed"
	default:
		return "invalid_body"
	}
}

// enforceChatAgentScoping enforces per-key agent scoping on the chat wire
// routes. The body read fails closed: unreadable, oversized, or unparseable
// bodies are rejected (413/400), and a request that names no model is
// rejected (400) rather than allowed to skip scoping. Returns ok=false when
// the request is rejected; the response is written.
func (p *Proxy) enforceChatAgentScoping(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) bool {
	agentName, err := extractAgentName(r, w, gw.Config.Server.MaxBodyBytes)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			gw.Metrics.IncAuthDenials(apiKey.Name, "payload_too_large")
			p.logAuthDenial(gw, apiKey, "body exceeds max_body_bytes on chat route", r)
			writeStructuredError(w, http.StatusRequestEntityTooLarge, infra.ErrorKindPayloadTooLarge, "Payload Too Large")
			return false
		}
		gw.Metrics.IncAuthDenials(apiKey.Name, "invalid_body")
		p.logAuthDenial(gw, apiKey, "invalid body on chat route", r)
		writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest, "Invalid JSON payload")
		return false
	}
	// A chat request must name a model: without one, per-key agent scoping
	// cannot be evaluated, so the request is rejected here rather than
	// allowed to proceed unscoped (NENYA-196, fail closed). The message
	// matches the handler's own missing-model rejection; the denial reason is
	// distinct so malformed clients do not pollute the invalid_body alerting
	// signal.
	if agentName == "" {
		gw.Metrics.IncAuthDenials(apiKey.Name, "missing_model")
		p.logAuthDenial(gw, apiKey, "missing model on chat route", r)
		writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest, `Missing or empty "model" field in request body`)
		return false
	}
	if !auth.AuthorizeAgent(apiKey, agentName) {
		gw.Metrics.IncAuthDenials(apiKey.Name, "agent")
		p.logAuthDenial(gw, apiKey, "agent "+agentName, r)
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed, "Forbidden")
		return false
	}
	return true
}

// resolveAuthenticatedKey checks the Bearer token against configured credentials.
// Returns (*config.ApiKey, true) for a matched API key, (nil, true) for a
// matching primary token, or (nil, false) on failure.
func (p *Proxy) resolveAuthenticatedKey(gw *gateway.NenyaGateway, clientToken string) (*config.ApiKey, bool) {
	// Primary token check
	if gw.Secrets.ClientToken != "" {
		var tokenOK bool
		if gw.SecureMem != nil {
			tokenOK = gw.SecureMem.CompareToken(gw.ClientTokenRef, clientToken)
		} else {
			tokenOK = hmac.Equal([]byte(clientToken), []byte(gw.Secrets.ClientToken))
		}
		if tokenOK {
			return nil, true
		}
	}

	// Per-key check
	if gw.Secrets == nil {
		return nil, false
	}
	for _, key := range gw.Secrets.ApiKeys {
		if hmac.Equal([]byte(clientToken), []byte(key.Token)) {
			matched := key
			return &matched, true
		}
	}

	return nil, false
}

// isChatRoute reports whether path is one of the two chat wire routes served
// by chainChat. Both carry a top-level model field and share agent-level RBAC;
// resolveRoute and authenticateAndAuthorize must agree on this set.
func isChatRoute(path string) bool {
	return path == "/v1/chat/completions" || path == "/v1/messages"
}

// extractAgentName reads the model name from the request body for the chat
// wire routes. The body is fully buffered — bounded by maxBodyBytes (falling
// back to fallbackAuthBodyLimit when the server config carries no limit) —
// and restored for downstream handlers, so large payloads are not truncated
// by the auth pass. Returns the model name and a nil error for a parseable
// JSON body (possibly with an empty model). Returns *http.MaxBytesError when
// the body exceeds the limit, and a generic error for missing/unparseable
// bodies: callers must treat every error as a scoping failure and deny the
// request (fail closed) rather than skip agent scoping.
// readRequestBodyCapped reads the request body under the MaxBytesReader
// budget, preallocating from Content-Length (clamped to the cap, overflow-
// guarded) so a large declared body does not grow through io.ReadAll's
// 512-byte doubling (8c5722d1 item 2 — one allocation for the common
// declared-size case). Error semantics are identical to
// io.ReadAll(http.MaxBytesReader(...)): an oversize body surfaces
// *http.MaxBytesError, a client abort its read error.
func readRequestBodyCapped(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	capacity := int64(512)
	if cl := r.ContentLength; cl > 0 {
		capacity = cl
		if capacity > maxBytes {
			capacity = maxBytes
		}
	}
	// Overflow guard (§7): capacity+1 must never wrap.
	if capacity >= int64(1)<<62 {
		capacity = int64(1)<<62 - 1
	}
	buf := bytes.NewBuffer(make([]byte, 0, capacity+1))
	_, err := io.Copy(buf, http.MaxBytesReader(w, r.Body, maxBytes))
	return buf.Bytes(), err
}

func extractAgentName(r *http.Request, w http.ResponseWriter, maxBodyBytes int64) (string, error) {
	if r.Body == nil {
		return "", errors.New("request has no body")
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = fallbackAuthBodyLimit
	}
	body, err := readRequestBodyCapped(w, r, maxBodyBytes)
	// Close the prior body first: a decompressed stream carries the budget
	// reservation in its Close (f52630ed), and replacing it with a
	// NopCloser would leak the reservation for the request's lifetime.
	_ = r.Body.Close()
	// Restore whatever was read so downstream handlers can re-read the body.
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	var req struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &req) != nil {
		return "", errors.New("request body is not valid JSON")
	}
	return req.Model, nil
}

func (p *Proxy) logAuthWarning(gw *gateway.NenyaGateway, msg string, r *http.Request) {
	if gw.Logger == nil {
		return
	}
	gw.Logger.Warn(msg,
		"remote_addr", r.RemoteAddr,
		"method", r.Method,
		"path", r.URL.Path,
		"user_agent", r.Header.Get("User-Agent"),
	)
}

func (p *Proxy) logAuthDenial(gw *gateway.NenyaGateway, key *config.ApiKey, reason string, r *http.Request) {
	if gw.Logger == nil || key == nil {
		return
	}
	gw.Logger.Warn("auth denied",
		"key_name", key.Name,
		"reason", reason,
		"method", r.Method,
		"path", r.URL.Path,
		"remote_addr", r.RemoteAddr,
	)
}

// handleMetrics serves the Prometheus-compatible metrics endpoint.
func (p *Proxy) handleMetrics(w http.ResponseWriter, r *http.Request) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}
	infra.HandleMetrics(gw.Metrics, w, r)
}

// modelsEntry represents a single model in the /v1/models response.
type modelEntry struct {
	ID                string  `json:"id"`
	Object            string  `json:"object"`
	OwnedBy           string  `json:"owned_by"`
	ContextWindow     int     `json:"context_window,omitempty"`
	MaxTokens         int     `json:"max_tokens,omitempty"`
	SupportsVision    bool    `json:"supports_vision,omitempty"`
	SupportsTools     bool    `json:"supports_tool_calls,omitempty"`
	SupportsReasoning bool    `json:"supports_reasoning,omitempty"`
	InputCostPer1M    float64 `json:"input_cost_per_1m,omitempty"`
	OutputCostPer1M   float64 `json:"output_cost_per_1m,omitempty"`
	// Peak rates (time-of-day providers) and the discounted cache-read
	// input rate; omitted when zero (zero = no peak window / no cached
	// rate; agent pseudo-models expose the chain average).
	PeakInputCostPer1M   float64 `json:"peak_input_cost_per_1m,omitempty"`
	PeakOutputCostPer1M  float64 `json:"peak_output_cost_per_1m,omitempty"`
	CachedInputCostPer1M float64 `json:"cached_input_cost_per_1m,omitempty"`
	RoutingStrategy      string  `json:"routing_strategy,omitempty"`
	Description          string  `json:"description,omitempty"`
}

// buildAgentModelEntry creates a modelEntry for an agent pseudo-model,
// aggregating metadata (context window, capabilities, pricing) from the
// agent's model chain using the routing resolution helpers.
// Returns a default entry (zero metadata) if gw is nil.
func buildAgentModelEntry(agentName string, agent config.AgentConfig, gw *gateway.NenyaGateway) modelEntry {
	entry := modelEntry{
		ID:      agentName,
		Object:  "model",
		OwnedBy: "nenya",
	}
	if gw == nil {
		return entry
	}

	if maxCtx := routing.ResolveWindowMaxContext(agentName, gw.Config.Agents, gw.ModelCatalog); maxCtx > 0 {
		entry.ContextWindow = maxCtx
	}
	if maxOut := routing.ResolveWindowMaxOutput(agentName, gw.Config.Agents, gw.ModelCatalog); maxOut > 0 {
		entry.MaxTokens = maxOut
	}

	caps := routing.ResolveAgentCapabilities(agentName, gw.Config.Agents, gw.ModelCatalog)
	entry.SupportsVision = caps.SupportsVision
	entry.SupportsTools = caps.SupportsToolCalls
	entry.SupportsReasoning = caps.SupportsReasoning

	if pricing := routing.ResolveAgentPricing(agentName, gw.Config.Agents, gw.ModelCatalog); pricing.HasPricing {
		entry.InputCostPer1M = pricing.InputCostPer1M
		entry.OutputCostPer1M = pricing.OutputCostPer1M
		entry.PeakInputCostPer1M = pricing.PeakInputCostPer1M
		entry.PeakOutputCostPer1M = pricing.PeakOutputCostPer1M
		entry.CachedInputCostPer1M = pricing.CachedInputCostPer1M
	}

	if agent.Strategy != "" {
		entry.RoutingStrategy = agent.Strategy
	}
	if agent.Description != "" {
		entry.Description = agent.Description
	}
	return entry
}

// applyModelFields sets optional metadata fields on a modelEntry from the
// given discovery metadata and pricing, applying the same omitempty logic
// as the /v1/models response.
func applyModelFields(entry *modelEntry, maxCtx, maxOut int, meta *discovery.ModelMetadata, pricing *discovery.PricingEntry) {
	if maxCtx > 0 {
		entry.ContextWindow = maxCtx
	}
	if maxOut > 0 {
		entry.MaxTokens = maxOut
	}
	if meta != nil {
		entry.SupportsVision = meta.SupportsVision
		entry.SupportsTools = meta.SupportsToolCalls
		entry.SupportsReasoning = meta.SupportsReasoning
	}
	if pricing != nil && !pricing.IsZero() {
		entry.InputCostPer1M = pricing.InputCostPer1M
		entry.OutputCostPer1M = pricing.OutputCostPer1M
		entry.PeakInputCostPer1M = pricing.PeakInputCostPer1M
		entry.PeakOutputCostPer1M = pricing.PeakOutputCostPer1M
		entry.CachedInputCostPer1M = pricing.CachedInputCostPer1M
	}
}

// catalogModelEntries converts catalog models into /v1/models entries,
// skipping providers without credentials, non-chat models, and IDs already
// seen (from agent pseudo-models). seen is mutated to record emitted IDs.
func catalogModelEntries(gw *gateway.NenyaGateway, seen map[string]bool) []modelEntry {
	if gw.ModelCatalog == nil {
		return nil
	}
	var models []modelEntry
	for _, m := range gw.ModelCatalog.AllModels() {
		if !catalogModelEligible(gw, m, seen) {
			continue
		}
		seen[m.ID] = true
		entry := modelEntry{ID: m.ID, Object: "model", OwnedBy: m.OwnedBy}
		applyModelFields(&entry, m.MaxContext, m.MaxOutput, m.Metadata, m.Pricing)
		models = append(models, entry)
	}
	return models
}

// isNonChatModel reports whether a model ID is a chat model from the gateway's
// perspective: at least one provider that actually serves it treats it as a
// chat model. Providers with no catalog entry for the ID have no opinion and
// cannot veto the classification.
func isNonChatModel(gw *gateway.NenyaGateway, model string) bool {
	if gw.ModelCatalog == nil {
		return !config.AnyProviderServesAsChat(gw.Providers, model, nil)
	}
	var servable []config.ServedModel
	for _, m := range gw.ModelCatalog.LookupAll(model) {
		servable = append(servable, config.ServedModel{Provider: m.Provider, Model: m.ID})
	}
	return !config.AnyProviderServesAsChat(gw.Providers, model, servable)
}

// catalogModelEligible reports whether a catalog model should appear in
// /v1/models: its provider is configured, the model is a chat model, and it
// has not already been emitted.
func catalogModelEligible(gw *gateway.NenyaGateway, m discovery.DiscoveredModel, seen map[string]bool) bool {
	provider, ok := gw.Providers[m.Provider]
	if !ok {
		return false
	}
	if provider.APIKey == "" && provider.AuthStyle != config.AuthStyleNone {
		return false
	}
	if provider.IsNonChatModel(m.ID) {
		return false
	}
	if provider.IsModelHidden(m.ID) {
		// models_hidden (NENYA-200): routable, not listed.
		return false
	}
	return !seen[m.ID]
}

// handleModels returns the list of available models from all configured providers.
// handleModelsShim adapts the gateway-bound models handler to the single
// writer signature the observation wrapper expects.
func (p *Proxy) handleModelsShim(gw *gateway.NenyaGateway) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		p.handleModels(gw, w, r)
	}
}

// handleModels returns the model catalog in the client's dialect: the
// default OpenAI shape, or the Anthropic shape for `?dialect=anthropic`
// (NENYA-200) — the same visibility rules either way.
func (p *Proxy) handleModels(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}

	var models []modelEntry
	seen := make(map[string]bool)

	for agentName, agent := range gw.Config.Agents {
		if len(agent.Models) == 1 && isNonChatModel(gw, agent.Models[0].Model) {
			// A single-model agent that resolves to a non-chat model (e.g.
			// jev-1.13-free) is not a chat target; don't advertise it.
			continue
		}
		seen[agentName] = true
		models = append(models, buildAgentModelEntry(agentName, agent, gw))
	}

	models = append(models, catalogModelEntries(gw, seen)...)

	// AUD-18 (NENYA-239): deterministic listing order. Agents are a map and
	// the catalog iterates its own map, so the assembled order varied per
	// request — the Anthropic dialect's first_id/last_id flapped between
	// calls and clients diffing the listing saw phantom churn. IDs are
	// unique (the seen-set dedupes), so sorting by ID is total.
	slices.SortFunc(models, func(a, b modelEntry) int {
		return strings.Compare(a.ID, b.ID)
	})

	w.Header().Set("Content-Type", "application/json")
	if strings.EqualFold(r.URL.Query().Get("dialect"), "anthropic") {
		// Anthropic-shape listing (NENYA-200): the same visibility rules,
		// rendered the way Anthropic-native clients expect.
		resp := map[string]interface{}{
			"data":     anthropicModelEntries(models),
			"has_more": false,
			"first_id": nil,
			"last_id":  nil,
		}
		if len(models) > 0 {
			resp["first_id"] = models[0].ID
			resp["last_id"] = models[len(models)-1].ID
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			gw.Logger.Error("failed to encode models response", "err", err)
		}
		return
	}

	resp := map[string]interface{}{
		"object": "list",
		"data":   models,
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		gw.Logger.Error("failed to encode models response", "err", err)
	}
}

// anthropicModelEntries renders model entries in the Anthropic /v1/models
// shape (NENYA-200): {type: "model", id, display_name, created_at}.
func anthropicModelEntries(models []modelEntry) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]interface{}{
			"type":         "model",
			"id":           m.ID,
			"display_name": m.ID,
			"created_at":   anthropicModelsEpoch,
		})
	}
	return out
}

// anthropicModelsEpoch is the stable creation timestamp served for catalog
// entries: nenya does not track per-model creation time, and a fabricated
// per-model date would imply history that does not exist.
const anthropicModelsEpoch = "1970-01-01T00:00:00Z"

// mcpSection builds the /statsz "mcp" section: per-server readiness, tool
// count, version, the NENYA-183 unusable reasons, and the NENYA-152 discovery
// status (ok/discovering/failed + last error + since, plus the c255b375
// stale mark while an outage is served from the last-known catalog) so a
// dead or degraded server is visible without grepping logs.
func (p *Proxy) mcpSection(gw *gateway.NenyaGateway) map[string]interface{} {
	mcpServers := make(map[string]interface{})
	for name, client := range gw.MCPClients {
		serverInfo := client.ServerInfo()
		tools := client.ListTools()
		mcpServers[name] = map[string]interface{}{
			"ready":   client.Ready(),
			"tools":   len(tools),
			"version": serverInfo.Version,
		}
	}
	// NENYA-183: servers that are unusable for a credential reason never get a
	// client, so they would otherwise be invisible here while every request
	// that selects them fails closed.
	for name, reason := range gw.MCPUnavailableSnapshot() {
		entry, exists := mcpServers[name].(map[string]interface{})
		if !exists {
			// No client at all (a build-time refusal): report the server
			// explicitly, since it would otherwise be invisible while every
			// request that selects it fails closed.
			mcpServers[name] = map[string]interface{}{
				"ready":    false,
				"tools":    0,
				"version":  "",
				"unusable": reason,
			}
			continue
		}
		// A client exists (a runtime rejection on a live session): keep its
		// readiness/tool counts and attach the reason.
		entry["unusable"] = reason
	}
	// NENYA-152: the last discovery outcome per server. Defensive: a status
	// whose server has no client entry (e.g. a directly-seeded status) still
	// surfaces, in a uniform shape.
	for name, status := range gw.MCPServerStatusSnapshot() {
		entry, exists := mcpServers[name].(map[string]interface{})
		if !exists {
			entry = map[string]interface{}{"ready": false, "tools": 0, "version": ""}
			mcpServers[name] = entry
		}
		entry["status"] = status.Status
		if status.LastError != "" {
			entry["last_error"] = status.LastError
		}
		entry["status_since"] = status.Since.UTC().Format(time.RFC3339)
	}
	return mcpServers
}

// buildStatsSnapshot assembles the /statsz snapshot shared by every output
// format (NENYA-144): one builder, so the JSON and text forms can never drift
// about content.
func (p *Proxy) buildStatsSnapshot(gw *gateway.NenyaGateway, redactKeys bool) map[string]interface{} {
	stats := gw.Stats.Snapshot()
	stats["circuit_breakers"] = gw.AgentState.CBDetailedSnapshot()

	stats["mcp"] = p.mcpSection(gw)

	// Per-key/per-provider budget usage (NENYA-20), additive for backward
	// compatibility. Two shapes, mode-dependent (NENYA-131):
	//   authenticated:  {"keys": {<name>: {...}}, "providers": {...}}
	//   unauthenticated: {"providers": {...}, "keys_redacted": true}
	// Unauthenticated telemetry drops the keys section entirely: it is
	// keyed by human-readable key names.
	if gw.KeyUsage != nil {
		snapshot := gw.KeyUsage.Snapshot()
		if redactKeys {
			stats["key_usage"] = map[string]interface{}{
				"providers":     snapshot["providers"],
				"keys_redacted": true,
			}
		} else {
			stats["key_usage"] = snapshot
		}
	}

	if gw.HealthRegistry != nil {
		stats["provider_health"] = gw.HealthRegistry.Snapshot()
	}

	streamPool := stream.GetPoolStats()
	stats["stream_buffer_pool"] = map[string]interface{}{
		"hits":   streamPool["hits"],
		"misses": streamPool["misses"],
	}

	// NENYA-178: per-(model, provider) latency medians, including the
	// time-to-first-effective-output recorded on streaming paths (the clock the
	// slow-call breaker consumes once NENYA-153 lands). Omitted when nothing has
	// been observed, so scrapers do not see a permanently empty section.
	if latency := gw.LatencyTracker.Snapshot(); len(latency) > 0 {
		out := make(map[string]interface{}, len(latency))
		for key, ml := range latency {
			// Entries are keyed by "model:provider" and repeat the model and
			// provider inside the entry so consumers do not have to split on
			// ":" (a model id may itself contain ":").
			entry := map[string]interface{}{
				"model":    ml.Model,
				"provider": ml.Provider,
			}
			if ml.SampleSize > 0 {
				entry["median_ms"] = ml.MedianMs
				entry["sample_size"] = ml.SampleSize
			}
			if ml.TTFTSampleSize > 0 {
				// Seconds*1000 keeps sub-millisecond medians distinguishable
				// from the zero default.
				entry["median_ttft_ms"] = ml.MedianTTFT.Seconds() * 1000
				entry["ttft_sample_size"] = ml.TTFTSampleSize
			}
			if ml.TPOTSampleSize > 0 {
				// NENYA-492: decode-time-per-output-token, same
				// seconds*1000 rendering as the TTFT dimension.
				entry["median_tpot_ms"] = ml.MedianTPOT.Seconds() * 1000
				entry["tpot_sample_size"] = ml.TPOTSampleSize
			}
			out[key] = entry
		}
		stats["latency"] = out
	}

	p.addBillingStats(stats, gw)

	stats["cost_model"] = costModelStats(gw)

	// NENYA-135: per-model cl100k drift ratios learned from real usage.
	// Omitted when the loop is disabled or nothing is observed yet, so
	// scrapers do not see a permanently empty section.
	if calibration := gw.Calibration.Snapshot(); len(calibration) > 0 {
		stats["token_calibration"] = calibration
	}

	// NENYA-190: observed per-target cache warmth (hit ratio, last-hit age),
	// the data the reorder tie-break and cold-switch cost reasoning use.
	// Expanded per entry (model/provider embedded) like the latency section,
	// so the text form renders dotted paths instead of one JSON blob.
	if gw.CacheState != nil {
		if cacheState := gw.CacheState.Snapshot(); len(cacheState) > 0 {
			out := make(map[string]interface{}, len(cacheState))
			for key, entry := range cacheState {
				out[key] = map[string]interface{}{
					"model":                entry.Model,
					"provider":             entry.Provider,
					"hit_ratio":            entry.HitRatio,
					"input_tokens":         entry.InputTokens,
					"last_hit_age_seconds": entry.LastHitAgeSeconds,
					"warm":                 entry.Warm,
				}
			}
			stats["cache_state"] = out
		}
	}

	return stats
}

// handleStats serves the /statsz JSON form: the historical payload, the
// default of the NENYA-144 format negotiation.
func (p *Proxy) handleStats(w http.ResponseWriter, redactKeys bool) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	stats := p.buildStatsSnapshot(gw, redactKeys)
	if err := json.NewEncoder(w).Encode(stats); err != nil {
		gw.Logger.Error("failed to encode stats response", "err", err)
	}
}

// handleStatsText is handleStats for ?format=text (NENYA-144): the same
// snapshot (one shared builder with the JSON form, so the formats cannot
// drift) rendered as deterministic dotted-path lines
// ("models.gpt-4o.requests: 3"), sorted, for agent/CLI consumers that want
// grep-able output without a JSON parser.
func (p *Proxy) handleStatsText(w http.ResponseWriter, redactKeys bool) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	var sb strings.Builder
	renderStatsText(&sb, p.buildStatsSnapshot(gw, redactKeys))
	_, _ = sb.WriteString("\n")
	_, _ = w.Write([]byte(sb.String()))
}

// renderStatsText writes one "dotted.path: value" line per scalar leaf of the
// stats snapshot, lines sorted by their full dotted path so the output is
// deterministic. Non-map containers (arrays, mixed values) render as compact
// JSON — an encoding of the value, not a re-formatting of it, so text and
// JSON forms never disagree about content. Path segments and values are
// JSON-escaped, so a hostile label (a model id with an embedded newline, say)
// renders as ONE physical line and can never forge additional lines.
func renderStatsText(sb *strings.Builder, node interface{}) {
	var lines []string
	collectStatsLines(nil, node, &lines)
	sort.Strings(lines)
	for _, line := range lines {
		sb.WriteString(line)
		sb.WriteString("\n")
	}
}

// collectStatsLines gathers one "dotted.path: value" string per scalar leaf.
func collectStatsLines(path []string, node interface{}, lines *[]string) {
	m, ok := node.(map[string]interface{})
	if !ok {
		if path == nil {
			return
		}
		encoded, err := json.Marshal(node)
		if err != nil {
			encoded = []byte(`"<unencodable>"`)
		}
		*lines = append(*lines, strings.Join(path, ".")+": "+string(encoded))
		return
	}
	for k, v := range m {
		// util.AddCap: CodeQL flags len(path)+1 as an allocation size that
		// could overflow; the clamp keeps the standard guard in one place.
		child := make([]string, util.AddCap(len(path), 1))
		copy(child, path)
		child[len(path)] = statsPathSegment(k)
		collectStatsLines(child, v, lines)
	}
}

// statsKeyCharset is the plain-key grammar for dotted text paths (no quoting,
// no line-forging characters). Byte-identical to infra modelLabelCharset
// (internal/infra/labels.go) — keep the two grammars aligned.
const statsKeyCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-/:@+~"

// statsPlainKey reports whether a snapshot key can be used verbatim in a
// dotted text path.
func statsPlainKey(k string) bool {
	if k == "" {
		return false
	}
	return strings.IndexFunc(k, func(r rune) bool {
		return !strings.ContainsRune(statsKeyCharset, r)
	}) < 0
}

// statsPathSegment renders one path segment, JSON-escaping any segment that
// leaves the plain-key grammar (letters, digits, and ._-/:@+~ separators).
func statsPathSegment(k string) string {
	if statsPlainKey(k) {
		return k
	}
	encoded, err := json.Marshal(k)
	if err != nil {
		return "<unencodable>"
	}
	return string(encoded)
}

// costModelStats explains how a cost total was computed: each provider's peak
// windows and each catalog model's rate card (standard/peak/cached), so a
// peak-vs-off-peak difference in nenya_cost_micro_usd_total is traceable to a
// declared window and rate set.
func costModelStats(gw *gateway.NenyaGateway) map[string]interface{} {
	out := map[string]interface{}{
		"peak_windows": map[string]interface{}{},
		"models":       map[string]interface{}{},
	}
	// Each provider entry carries the windows plus the peak_routing policy
	// and whether the stats instant is inside a window (NENYA-467).
	// Providers that set a policy WITHOUT windows are listed too (empty
	// window list), so the policy surface is observable in both output
	// forms; providers with neither stay unlisted.
	windows, _ := out["peak_windows"].(map[string]interface{})
	now := time.Now().UTC()
	for name, p := range gw.Providers {
		if p == nil || (len(p.PeakWindows) == 0 && p.PeakRouting == "") {
			continue
		}
		ws := make([]map[string]interface{}, 0, len(p.PeakWindows))
		for _, w := range p.PeakWindows {
			ws = append(ws, map[string]interface{}{"start": w.Start, "end": w.End, "weekdays_only": w.WeekdaysOnly})
		}
		windows[name] = map[string]interface{}{
			"windows":      ws,
			"peak_routing": p.PeakRouting,
			"now_peak":     p.IsPeakAt(now),
		}
	}
	if gw.ModelCatalog == nil {
		return out
	}
	models, _ := out["models"].(map[string]interface{})
	for _, m := range gw.ModelCatalog.AllModels() {
		if m.Pricing == nil || m.Pricing.IsZero() {
			continue
		}
		models[m.ID] = map[string]interface{}{
			"input_cost_per_1m":        m.Pricing.InputCostPer1M,
			"output_cost_per_1m":       m.Pricing.OutputCostPer1M,
			"peak_input_cost_per_1m":   m.Pricing.PeakInputCostPer1M,
			"peak_output_cost_per_1m":  m.Pricing.PeakOutputCostPer1M,
			"cached_input_cost_per_1m": m.Pricing.CachedInputCostPer1M,
			"cache_write_cost_per_1m":  m.Pricing.CacheWriteCostPer1M,
			"currency":                 m.Pricing.Currency,
		}
	}
	return out
}

// handleHealthz provides health status including engine readiness.
func (p *Proxy) handleHealthz(w http.ResponseWriter, r *http.Request) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}
	engineOK := p.checkSecurityFilterEngineHealth(r.Context())

	resp := map[string]interface{}{
		"status": "ok",
		"engine": map[string]interface{}{
			"status": engineOK,
		},
	}

	status := http.StatusOK
	if !engineOK {
		status = http.StatusServiceUnavailable
		resp["status"] = "degraded"
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		gw.Logger.Error("failed to encode healthz response", "err", err)
	}
}

// checkSecurityFilterEngineHealth verifies that the security filter engine is operational.
func (p *Proxy) checkSecurityFilterEngineHealth(ctx context.Context) bool {
	gw := p.Gateway()
	if gw == nil {
		return false
	}
	ref := gw.Config.Bouncer.Engine

	if len(ref.ResolvedTargets) > 0 {
		for _, target := range ref.ResolvedTargets {
			if target.Provider.ApiFormat != "ollama" {
				return true
			}
			if p.checkOllamaProviderHealth(ctx, gw, target.Provider.URL) {
				return true
			}
		}
		return false
	}

	pr, ok := gw.Providers[ref.Provider]
	if !ok {
		gw.Logger.Warn("engine provider not found", "provider", ref.Provider)
		return false
	}
	if pr.ApiFormat != "ollama" {
		return true
	}
	return p.checkOllamaProviderHealth(ctx, gw, pr.URL)
}

// checkOllamaProviderHealth checks the health of an Ollama provider instance.
func (p *Proxy) checkOllamaProviderHealth(ctx context.Context, gw *gateway.NenyaGateway, providerURL string) bool {
	healthCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, config.OllamaHealthURL(providerURL), nil)
	if err != nil {
		return false
	}

	resp, err := util.DoWithRetryResp(healthCtx, 2, func() (*http.Response, error) {
		r, fetchErr := gw.OllamaClient.Do(req)
		if fetchErr != nil {
			if r != nil {
				_ = r.Body.Close()
			}
			return nil, fetchErr
		}
		if r.StatusCode >= 500 {
			_ = r.Body.Close()
			return nil, fmt.Errorf("upstream error: %d", r.StatusCode)
		}
		return r, nil
	})
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusOK
}

// handlePprof serves pprof profiles for performance analysis.
func (p *Proxy) handlePprof(w http.ResponseWriter, r *http.Request) {
	gw := p.Gateway()
	if gw == nil {
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal, "Gateway not initialized")
		return
	}

	if gw.Config.Debug.PprofEnabled == nil || !*gw.Config.Debug.PprofEnabled {
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindInvalidRequest, "pprof is disabled")
		return
	}

	// Isolated mux, not http.DefaultServeMux: the process-global mux also
	// serves anything registered by a transitive side-effect import, which
	// would silently widen this auth-gated debug surface. Only the
	// net/http/pprof handlers are registered here.
	pprofMux.ServeHTTP(w, r)
}

// pprofMux is the isolated mux behind handlePprof, registered exactly as
// net/http/pprof documents for non-default ServeMux usage (Index dispatches
// the named profiles for /debug/pprof/<name> paths).
var pprofMux = newPprofMux()

func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

func (p *Proxy) addBillingStats(stats map[string]interface{}, gw *gateway.NenyaGateway) {
	if gw.BillingTracker == nil {
		return
	}
	accounts := gw.BillingTracker.GetAllAccounts()
	billingInfo := make([]map[string]interface{}, 0, len(accounts))
	totalSpend := 0.0
	exhaustedCount := 0
	for _, acc := range accounts {
		spend := gw.BillingTracker.GetTotalSpend(acc.Provider, acc.AccountName)
		isExhausted := gw.BillingTracker.IsExhausted(acc.Provider, acc.AccountName)
		totalSpend += spend
		if isExhausted {
			exhaustedCount++
		}
		billingInfo = append(billingInfo, map[string]interface{}{
			"provider":     acc.Provider,
			"account":      acc.AccountName,
			"total_spend":  spend,
			"is_exhausted": isExhausted,
		})
	}
	stats["billing"] = map[string]interface{}{
		"accounts":        billingInfo,
		"total_spend_usd": totalSpend,
		"exhausted_count": exhaustedCount,
		"total_requests":  gw.BillingTracker.TotalRequests.Load(),
	}
}
