package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/textproto"
	"sort"
	"strings"
	"time"

	mcpproxy "github.com/nenya/internal/proxy/mcp"

	"github.com/nenya/config"
	"github.com/nenya/internal/adapter"
	"github.com/nenya/internal/billing"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/jsonschema"
	"github.com/nenya/internal/pipeline"
	providerpkg "github.com/nenya/internal/providers"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/tracing"
	"github.com/nenya/internal/util"
)

// httpError pairs an HTTP status code with a user-facing message and an
// optional structured error kind. When Kind is empty the renderer falls back
// to invalid_request.

// headerDroppedContent is the client-visible response header carrying the
// kinds of content a format translation could not represent (NENYA-176).
const headerDroppedContent = adapter.HeaderDroppedContent

// reportUnsendableContent surfaces content a format translation could not
// represent (NENYA-176): a Warn log with the kinds, a per-kind counter in the
// nenya_unsendable_content_total metrics family, and the client-visible
// X-Nenya-Dropped-Content response header (merged when several conversions of
// the same request report). Nil-safe on the report; nothing to report is a
// no-op.
func (p *Proxy) reportUnsendableContent(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, report *adapter.DropReport) {
	if report == nil || report.Empty() {
		return
	}
	kinds := report.Kinds()
	for _, kind := range kinds {
		gw.Metrics.RecordUnsendableContent(kind)
	}
	gw.Logger.Warn("unsendable content substituted or dropped in format translation",
		"kinds", strings.Join(kinds, ","), "path", r.URL.Path)
	prev := w.Header().Get(headerDroppedContent)
	if prev != "" {
		seen := make(map[string]struct{})
		var merged []string
		for _, k := range strings.Split(prev, ",") {
			if _, dup := seen[k]; !dup && k != "" {
				seen[k] = struct{}{}
				merged = append(merged, k)
			}
		}
		for _, k := range kinds {
			if _, dup := seen[k]; !dup {
				merged = append(merged, k)
			}
		}
		sort.Strings(merged)
		kinds = merged
	}
	w.Header().Set(headerDroppedContent, strings.Join(kinds, ","))
}

// parseRequestBody parses the request body and converts it to OpenAI format if needed.
// Returns the parsed payload, source format ("openai" or "anthropic"), and an error if parsing fails.
func (p *Proxy) parseRequestBody(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, bodyBytes []byte) (map[string]any, string, *httpError) {
	sourceFormat := "openai"
	// Hot-path peek (NENYA-35): scan for the native request landmarks
	// without unmarshaling the whole request into a map. "type" is a
	// RESPONSE field the Messages request schema does not define, so a
	// native body is also recognized by its top-level "system" (NENYA-171:
	// without the landmark such a body was treated as OpenAI and its system
	// prompt silently dropped). OpenAI-only fields rule the native shape
	// out.
	_, hasType := util.ExtractTopLevelField(bodyBytes, "type")
	_, hasSystem := util.ExtractTopLevelField(bodyBytes, "system")
	_, openAIOnly := util.ExtractTopLevelField(bodyBytes, "max_completion_tokens")
	if (hasType || hasSystem) && !openAIOnly {
		report := adapter.NewDropReport()
		converted, err := routing.TransformIncomingAnthropicRequestReported(r.Context(), bodyBytes, report)
		if err != nil {
			gw.Logger.Warn("failed to convert Anthropic request", "err", err)
			return nil, "", &httpError{Code: http.StatusBadRequest, Message: "Failed to convert Anthropic format request"}
		}
		p.reportUnsendableContent(gw, w, r, report)
		bodyBytes, sourceFormat = adoptConvertedBody(bodyBytes, converted, sourceFormat)
	}

	var payload map[string]any
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		gw.Logger.Warn("failed to parse JSON, returning Bad Request")
		return nil, "", &httpError{Code: http.StatusBadRequest, Message: "Invalid JSON payload"}
	}
	return payload, sourceFormat, nil
}

// adoptConvertedBody applies a successful native-shape conversion to the
// request body and attributes the client's wire format. Attribution keys on
// the CLIENT'S wire shape (the peek that entered the branch), not on whether
// the converter rewrote bytes: a native-shape body the converter returned
// unchanged is still an Anthropic conversation, and attributing it "openai"
// would shape the response for the wrong client dialect (AUD-24 / NENYA-257).
// The comparison is bytes.Equal, not string() conversions — bodyBytes is the
// full client payload and the string conversions allocated two full copies
// per Anthropic-format request (the large bodies this gateway exists to
// bound).
func adoptConvertedBody(bodyBytes, converted []byte, sourceFormat string) ([]byte, string) {
	if converted == nil {
		return bodyBytes, sourceFormat
	}
	if !bytes.Equal(converted, bodyBytes) {
		bodyBytes = converted
	}
	return bodyBytes, "anthropic"
}

// checkSchemaBudget rejects a request whose client-supplied schemas exceed the
// untrusted-schema input budget (NENYA-199): the tool declarations and the
// structured-output schema. It reads the fields from the RAW body, before any
// format conversion or schema sanitization — a native Anthropic body is
// otherwise converted (and its schemas sanitized down to the sanitizer's own
// caps) before a decoded-payload check could see it. Two consequences are
// accepted deliberately: the tools subtree is decoded once more than the
// payload decode (paid only when the field is present, and bounded by
// server.max_body_bytes), and a declaration the conversion would have dropped
// (response_format on a native Anthropic body, a tool whose schema sits
// outside the shapes the converter reads) is still budgeted, because the
// gateway must not walk unbounded untrusted input on any path. The guard runs
// before routing, so an adversarial declaration costs one bounded walk instead
// of a sanitize, a re-serialize and an upstream dispatch, and the client gets
// a clear invalid_request instead of a provider 400 or a gateway 500.
func checkSchemaBudget(gw *gateway.NenyaGateway, bodyBytes []byte) *httpError {
	if raw, ok := util.ExtractTopLevelField(bodyBytes, "tools"); ok {
		var tools []any
		// A tools field that is not a list is left to the decoder and the
		// provider error path; the budget only judges what it understands.
		if err := json.Unmarshal(raw, &tools); err == nil {
			if herr := schemaBudgetRejection(gw, jsonschema.CheckToolListBudget(tools)); herr != nil {
				return herr
			}
		}
	}
	if raw, ok := util.ExtractTopLevelField(bodyBytes, "response_format"); ok {
		var responseFormat map[string]any
		if err := json.Unmarshal(raw, &responseFormat); err == nil {
			if herr := schemaBudgetRejection(gw, jsonschema.CheckResponseFormatBudget(responseFormat)); herr != nil {
				return herr
			}
		}
	}
	return nil
}

// schemaBudgetRejection maps a budget error to the client-visible httpError: a
// budget violation is the client's payload (400 invalid_request), while any
// other error from the walk is unexpected and stays a server-side fault.
func schemaBudgetRejection(gw *gateway.NenyaGateway, err error) *httpError {
	if err == nil {
		return nil
	}
	var budget *jsonschema.BudgetError
	if !errors.As(err, &budget) {
		gw.Logger.Error("schema budget check failed unexpectedly", "err", err)
		return &httpError{
			Code:    http.StatusInternalServerError,
			Message: "Internal Server Error",
			Kind:    infra.ErrorKindInternal,
		}
	}
	gw.Metrics.RecordSchemaBudgetRejection(budget.Dimension)
	gw.Logger.Warn("rejected request: schema exceeds the input budget",
		"dimension", budget.Dimension, "limit", budget.Limit, "observed", budget.Observed)
	return &httpError{
		Code:    http.StatusBadRequest,
		Message: budget.Error(),
		Kind:    infra.ErrorKindInvalidRequest,
	}
}

// validateChatRequest reads and validates the incoming request body,
// returning a populated chatRequest or an httpError. The authenticated key
// supplies the request's key reference (logging) and session subject
// (NENYA-196 session binding).
func (p *Proxy) validateChatRequest(w http.ResponseWriter, r *http.Request, gw *gateway.NenyaGateway, apiKey *config.ApiKey) (*chatRequest, *httpError) {
	r.Body = http.MaxBytesReader(w, r.Body, gw.Config.Server.MaxBodyBytes)
	defer func() { _ = r.Body.Close() }()

	bodyBytes, herr := readRequestBody(r, gw, "failed to read request body")
	if herr != nil {
		return nil, herr
	}

	if r.Context().Err() != nil {
		// The client is gone; there is no response worth rendering.
		return nil, errClientClosed
	}

	if herr = checkSchemaBudget(gw, bodyBytes); herr != nil {
		return nil, herr
	}

	// NENYA-165: drop any client-supplied idempotency binding before dispatch
	// — the binding is derived from the body actually sent, never trusted
	// from the request.
	resetIdempotencyBinding(r)

	payload, sourceFormat, herr := p.parseRequestBody(gw, w, r, bodyBytes)
	if herr != nil {
		return nil, herr
	}

	modelName, ok := payload["model"].(string)
	if !ok || modelName == "" {
		gw.Logger.Warn("missing or empty model field in request body")
		return nil, &httpError{Code: http.StatusBadRequest, Message: `Missing or empty "model" field in request body`}
	}
	if len(modelName) > MaxModelNameLength {
		gw.Logger.Warn("model name exceeds maximum length", "length", len(modelName))
		return nil, &httpError{Code: http.StatusBadRequest, Message: "Model name too long"}
	}

	// Magic-byte validation (4b16e663): an inlined image whose bytes match
	// no known container is rejected deterministically at admission — the
	// provider would reject it anyway, and a 400 here names the fault.
	if herr = validateInlineImages(gw, payload); herr != nil {
		return nil, herr
	}

	req := &chatRequest{
		Payload:        payload,
		ModelName:      modelName,
		TokenCount:     gw.CountRequestTokens(payload),
		Stream:         false,
		KeyRef:         apiKeyName(apiKey),
		APIKey:         apiKey,
		SessionSubject: sessionSubjectScope(apiKey),
		SourceFormat:   sourceFormat,
	}
	if streamRaw, ok := payload["stream"]; ok {
		if s, ok := streamRaw.(bool); ok {
			req.Stream = s
		}
	}

	// NENYA-195: resolve BYOK intent before routing. A caller-funded request
	// must not write session affinity state (the pin records which SHARED
	// account served a session, and a BYOK request uses none).
	p.resolveBYOKIntent(gw, r, req)

	req.Targets, req.AgentName, req.Cooldown, req.MaxRetries, herr = p.resolveRouting(r.Context(), req, gw)
	if herr != nil {
		return nil, herr
	}

	// NENYA-183: an agent whose MCP server cannot be used for a credential
	// reason fails the request closed — before the cache lookup, so the same
	// request cannot be 503 on a miss and 200 on a cached hit.
	if herr = p.checkMCPAvailability(gw, req); herr != nil {
		return nil, herr
	}

	if herr = p.applyBYOKCredential(gw, r, req); herr != nil {
		return nil, herr
	}

	req.CacheKey, herr = p.resolveCache(w, r, gw, req)
	if herr != nil {
		return nil, herr
	}

	req.Messages, req.HasMCPTools, req.SoftLimit, req.HardLimit, req.WindowMaxCtx, req.Profile = p.resolvePipelineContext(r, gw, req)

	// Record the client-side (pre-pipeline) token estimate once per request
	// so Prometheus can derive whole-pipeline savings as client - input.
	gw.Metrics.RecordTokens("client", req.ModelName, req.AgentName, primaryTargetProvider(req.Targets), req.TokenCount)

	return req, nil
}

// resolveRouting determines the upstream targets, agent name, cooldown, and
// max retries for the given model.
func (p *Proxy) resolveRouting(ctx context.Context, req *chatRequest, gw *gateway.NenyaGateway) ([]routing.UpstreamTarget, string, time.Duration, int, *httpError) {
	agent, hasAgent := gw.Config.Agents[req.ModelName]
	if hasAgent {
		req.Agent = agent
		req.HasAgent = true
	}
	// Derive the session identity eagerly right after agent resolution so
	// every consumer (sticky pin, session-header synthesis) reads the same
	// memoized value derived from the resolved agent — no caller can derive
	// from an unresolved agent. The identity includes the NENYA-39 affinity
	// fork check over the leading turns.
	chatSessionIdentity(req, gw)
	if hasAgent {
		return p.resolveAgentRouting(ctx, req, gw, agent)
	}
	return p.resolveModelRouting(ctx, req, gw)
}

func (p *Proxy) resolveAgentRouting(ctx context.Context, req *chatRequest, gw *gateway.NenyaGateway, agent config.AgentConfig) ([]routing.UpstreamTarget, string, time.Duration, int, *httpError) {
	req.AgentName = req.ModelName
	cooldown := getAgentCooldown(agent)
	maxRetries := agent.MaxRetries

	strategy := getAgentStrategy(agent)

	// Resolve the sticky session pin before target build so the pinned
	// account can steer credential selection via the account preference. The
	// read is non-touching (Peek): failed builds must not extend pin TTL.
	// Session keys resolve for EVERY strategy (NENYA-29): non-sticky agents
	// use the pin for credential-only affinity (no reordering), keeping
	// upstream per-key prompt caches warm under multi-account rotation.
	sticky := resolveStickyPin(req, gw)

	built := gw.AgentState.BuildTargetList(ctx, routing.TargetBuildOpts{
		Logger:          gw.Logger,
		AgentName:       req.ModelName,
		Agent:           agent,
		TokenCount:      req.TokenCount,
		Providers:       gw.Providers,
		Catalog:         gw.ModelCatalog,
		AutoContextSkip: gw.Config.Governance.AutoContextSkip != nil && *gw.Config.Governance.AutoContextSkip,
		AccountSelector: gw,
		Preferred:       sticky.preference(),
	})
	targets := filterExhaustedTargets(built, gw.BillingTracker, gw.Providers, gw.Logger, req.BYOKRequested)
	if len(targets) == 0 {
		if len(built) > 0 {
			// Every built target was dropped (billing exhaustion or missing
			// credentials): a 503 distinguishes this from the context-fit
			// 413 that handleEmptyAgentTargets reports for build-time skips.
			// quota_exhausted deliberately overloads both causes — it tells
			// retry-aware clients to back off, which is correct for
			// exhaustion and harmless for the rarer credential
			// misconfiguration.
			gw.Logger.Warn("all built targets filtered",
				"agent", req.ModelName, "built", len(built))
			return nil, "", 0, 0, &httpError{
				Code:    http.StatusServiceUnavailable,
				Message: "All provider accounts are exhausted or unavailable",
				Kind:    infra.ErrorKindQuotaExhausted,
			}
		}
		return handleEmptyAgentTargets(req, gw, agent)
	}

	if gw.Config.Governance.AutoReorderByLatency != nil && *gw.Config.Governance.AutoReorderByLatency {
		targets = reorderTargetsByLatency(req, gw, targets)
	}

	// Peak-hour demotion (NENYA-466): after the latency reorder so the
	// sorter cannot undo the partition, before sticky routing so the
	// sticky router sees the final order and never promotes a demoted
	// target. BYOK requests stand down inside the helper.
	targets = applyPeakDemotion(targets, gw, time.Now(), req.BYOKRequested)

	targets = applyStickyRouting(req, gw, agent, targets, sticky, strategy == discovery.AgentStrategySticky)

	gw.Logger.Info("agent routing",
		"agent", req.ModelName, "strategy", strategy, "models_in_chain", len(targets))

	return targets, req.AgentName, cooldown, maxRetries, nil
}

// getAgentStrategy returns the agent's routing strategy, defaulting to
// round-robin when unset.
func getAgentStrategy(agent config.AgentConfig) string {
	if agent.Strategy == "" {
		return discovery.AgentStrategyRoundRobin
	}
	return agent.Strategy
}

// stickyPin holds the sticky session context resolved once before target
// build: the session key and the current pin snapshot (read via Peek, which
// does not refresh LastSeen — only a request that completes routing extends
// the pin, via the Lookup inside applyStickyRouting). Account-preference
// steering and reorder/promotion reuse this single observation.
type stickyPin struct {
	key   string
	state routing.SessionState
}

// preference returns the pinned account for preferred credential selection
// during target build, or nil when there is no account-bearing pin.
func (s *stickyPin) preference() *routing.AccountPreference {
	if s == nil || s.state.Account == "" {
		return nil
	}
	return &routing.AccountPreference{
		Provider:  s.state.Provider,
		Model:     s.state.Model,
		AccountID: s.state.Account,
	}
}

// resolveStickyPin resolves the sticky session context for a request: the
// session key and, when present, the currently pinned provider/model/account
// (read via Peek — no LastSeen refresh, no expiry side effects). Returns nil
// when sticky routing cannot apply (no session router, or no session key
// derivable from the request). Reads req.Agent, resolved in resolveRouting.
func resolveStickyPin(req *chatRequest, gw *gateway.NenyaGateway) *stickyPin {
	if gw.AgentState == nil || gw.AgentState.SessionRouter == nil {
		return nil
	}
	key, ok := chatSessionIdentity(req, gw)
	if !ok {
		return nil
	}
	pin, found := gw.AgentState.SessionRouter.Peek(key)
	if !found {
		return &stickyPin{key: key}
	}
	return &stickyPin{key: key, state: pin}
}

// sessionStickyKeysEnabled reports whether a provider opted out of
// session-sticky credential pinning (NENYA-29). Unset = enabled; an explicit
// false disables pinning and preference steering for that provider.
func sessionStickyKeysEnabled(gw *gateway.NenyaGateway, providerName string) bool {
	if pr, ok := gw.Providers[providerName]; ok && pr.SessionStickyKeys != nil {
		return *pr.SessionStickyKeys
	}
	return true
}

// applyStickyRouting pins the session to its previously selected provider,
// model, and account when the pin is still valid (active, present in the
// built target list). When reorder is true (sticky strategy) the pinned
// target is moved to the front of the list, leaving the remainder as the
// ordered failover tail. When reorder is false (fallback/round-robin
// strategies, NENYA-29) the list order is untouched — the pin is used purely
// for credential affinity: prefer the pinned account when the front target
// matches the pin, and record the front target's provider/model/account so
// the session's next request reuses the same upstream credential.
// Promotion paths, each recorded as a failover pin-change via
// SessionRouter.PromoteIfChanged:
//
//   - Pinned account drift: the pinned provider/model is active at the front
//     but serves a different, non-empty account — the pinned account was
//     cooling, exhausted, or model-locked during target build and the LRU
//     fallback selected a sibling account. The pin follows the sibling.
//   - Pinned provider/model lost: the pinned target is cooling, was filtered
//     out (billing exhaustion), or no longer exists — the pin is promoted to
//     the first active target (existing failover behavior), EXCEPT when the
//     agent opted into cache economics and the loss is a transient bench
//     (breaker-open Cooling target, or a model lock — NENYA-202 follow-up):
//     there the pin is HELD and the fallback serves the turn, so the session
//     returns to the warm target when the bench lifts. A held pin is bounded
//     by the idle TTL, exactly like any other pin.
//
// A pin that still matches the served provider/model and account is left
// untouched: no re-pin, no failover metric, no Since reset. Providers that
// opted out via session_sticky_keys=false never pin or promote.
func applyStickyRouting(req *chatRequest, gw *gateway.NenyaGateway, agent config.AgentConfig, targets []routing.UpstreamTarget, sticky *stickyPin, reorder bool) []routing.UpstreamTarget {
	if req.BYOKRequested {
		// Session affinity records which SHARED account served a session;
		// a caller-funded request neither reads nor writes that state
		// (NENYA-195). The built order is used as-is.
		return targets
	}
	if sticky == nil || gw.AgentState == nil || gw.AgentState.SessionRouter == nil {
		return targets
	}

	ttl := agentStickyTTL(agent)

	// Refresh LastSeen only now that routing succeeded (targets non-empty).
	pin, found := gw.AgentState.SessionRouter.Lookup(sticky.key)
	if !found {
		pinSessionTarget(gw, sticky.key, targets, ttl)
		return targets
	}

	i := indexOfActiveTarget(targets, pin.Provider, pin.Model)
	if reorder && i > 0 {
		targets = moveToFront(targets, i)
		i = 0
	}
	if i == 0 {
		promoteOnFrontDrift(gw, req, sticky.key, pin, targets, ttl)
		return targets
	}
	// NENYA-202 follow-up: an agent that opted into cache economics holds
	// its pin through a TRANSIENT bench (a breaker-open target listed
	// Cooling, or a model lock) instead of migrating it — the fallback
	// serves this turn, and the session snaps back to the warm target when
	// the bench lifts. The pre-spike behavior (unconditional promotion)
	// converted a 60s cooldown into a TTL-length migration off the warm
	// target: the detour turn re-ingests the whole prefix at first-turn
	// rates, and the migrated pin never returns. Exhaustion, credential
	// drops, and config removal are not transient and still promote; the
	// idle TTL bounds the hold.
	if pinHoldThroughBench(req, gw, agent, pin, targets) {
		gw.Logger.Debug("session pin held through a transient bench",
			"agent", req.ModelName, "provider", pin.Provider, "model", pin.Model)
		return targets
	}
	promoteToFirstActive(gw, req, sticky.key, pin, targets, ttl)
	return targets
}

// pinHoldThroughBench reports whether a lost pin should stay put rather than
// migrate to the fallback target. Gate: the agent opted into cache economics
// (cache_aware "force", or "auto" with a pinned provider that actually caches
// prefixes automatically — for a non-cache-capable provider there is no warm
// prefix to preserve, so the old migration is strictly better). The bench
// must be transient: a target the build flagged Cooling (breaker open), or
// one dropped by a model lock (the builder queries the same CoolKey).
// A peak-demoted pinned target is NOT a bench: demotion is ordering policy
// (NENYA-466), so the pin migrates and stays.
// Exhaustion-filtered and removed targets are absent without any bench state
// and still promote.
func pinHoldThroughBench(req *chatRequest, gw *gateway.NenyaGateway, agent config.AgentConfig, pin routing.SessionState, targets []routing.UpstreamTarget) bool {
	if gw.AgentState == nil || gw.AgentState.CB == nil {
		return false
	}
	switch agent.CacheAware {
	case config.CacheAwareForce:
		// Force: no provider-capability check.
	case config.CacheAwareAuto:
		if !providerpkg.SupportsAutomaticPrefixCache(pin.Provider) {
			return false
		}
	default:
		return false
	}
	for _, t := range targets {
		if t.Provider == pin.Provider && t.Model == pin.Model {
			if t.PeakDemoted {
				// Present but peak-demoted: an ORDERING policy, not a
				// transient bench (NENYA-466) — the pin follows the
				// lost-pin path (migrate to the fallback and stay).
				// Demotion keys on the provider policy, so every sibling
				// instance of the same provider demotes with it: no
				// sibling Cooling hold is reachable in this scan. The
				// only remaining hold is the model-lock check below.
				continue
			}
			// Present but benched: the build appends breaker-open targets
			// flagged Cooling after the active ones.
			return true
		}
	}
	// Model-locked targets are dropped from the list at build; the hold
	// queries the same key namespace through the shared constructor
	// (routing.CoolKeyFor — one build site for the agent:provider:model
	// key, canonical model component; NENYA-395 remediation: the
	// verbatim hand composition missed locks written under the
	// canonical spelling and migrated warm sessions).
	return gw.AgentState.CB.IsModelLocked(routing.CoolKeyFor(req.ModelName, pin.Provider, pin.Model))
}

// pinSessionTarget records the first active target as the session's pin when
// the target's provider participates in session-sticky keys (NENYA-29).
func pinSessionTarget(gw *gateway.NenyaGateway, key string, targets []routing.UpstreamTarget, ttl time.Duration) {
	pinTarget, ok := firstActiveTarget(targets)
	if !ok || !sessionStickyKeysEnabled(gw, pinTarget.Provider) {
		return
	}
	if pinTarget.BYOK {
		// Defense in depth: applyStickyRouting already returns before pinning
		// for a BYOK request (NENYA-195); a caller-funded request never
		// records a shared account as the session's serving credential.
		return
	}
	gw.AgentState.SessionRouter.Pin(key, pinTarget.Provider, pinTarget.Model, pinTarget.AccountName, ttl)
}

// promoteOnFrontDrift handles the front target matching the pinned
// provider/model: re-pin only when the serving account drifted from the pin —
// a sibling account was selected during build because the pinned account was
// unavailable. An empty front account (resolution failed entirely) must NOT
// wipe the pin's account: the session may return to the pinned account once
// it recovers. PromoteIfChanged also dedupes concurrent promotions of the
// same effective target under the router lock.
func promoteOnFrontDrift(gw *gateway.NenyaGateway, req *chatRequest, key string, pin routing.SessionState, targets []routing.UpstreamTarget, ttl time.Duration) {
	front := targets[0]
	if front.AccountName == "" || front.AccountName == pin.Account || !sessionStickyKeysEnabled(gw, front.Provider) {
		return
	}
	if gw.AgentState.SessionRouter.PromoteIfChanged(key, front.Provider, front.Model, front.AccountName, ttl) {
		gw.Logger.Debug("sticky pin promoted to sibling account",
			"agent", req.ModelName, "provider", front.Provider, "model", front.Model,
			"from_account", pin.Account, "to_account", front.AccountName)
	}
}

// promoteToFirstActive handles the pinned provider/model being lost (cooling,
// filtered out, peak-demoted, or removed): the pin is promoted to the first
// active target so the session's credential affinity follows wherever the
// traffic went.
func promoteToFirstActive(gw *gateway.NenyaGateway, req *chatRequest, key string, pin routing.SessionState, targets []routing.UpstreamTarget, ttl time.Duration) {
	pinTarget, ok := firstActiveTarget(targets)
	if !ok || !sessionStickyKeysEnabled(gw, pinTarget.Provider) {
		return
	}
	// A resolution-failed SAME-provider landing must not wipe the pin's
	// account: the session may return to the pinned account once
	// resolution recovers (the promoteOnFrontDrift rule, scoped to the
	// pin's provider — a cross-provider landing never used that account,
	// so migration there proceeds as before).
	if pinTarget.AccountName == "" && pinTarget.Provider == pin.Provider {
		return
	}
	if gw.AgentState.SessionRouter.PromoteIfChanged(key, pinTarget.Provider, pinTarget.Model, pinTarget.AccountName, ttl) {
		gw.Logger.Debug("sticky pin promoted to alternative active target",
			"agent", req.ModelName, "from", pin.Provider+"/"+pin.Model, "to", pinTarget.Provider+"/"+pinTarget.Model)
	}
}

// sessionKeyFromRequest derives a stable session identifier from the caller's
// subject scope (NENYA-196), the agent name, the resolved system prompt, and
// the first user message in the raw client payload.
func sessionKeyFromRequest(req *chatRequest, agent config.AgentConfig) (string, bool) {
	systemPrompt, err := config.LoadPromptFile(agent.SystemPromptFile, agent.SystemPrompt, "")
	if err != nil || systemPrompt == "" {
		systemPrompt = agent.SystemPrompt
	}
	firstUser, ok := firstUserMessage(req.Payload)
	if !ok {
		return "", false
	}
	return routing.SessionKeyForSubject(req.SessionSubject, req.ModelName, systemPrompt, firstUser), true
}

// chatSessionIdentity returns the memoized affinity-resolved session
// identity: the raw session key when the leading turns continue the
// remembered conversation, or a deterministic fork key when they collide
// with a different conversation sharing the same opener (NENYA-39). The
// logic moved beside ChatRequest (mcpproxy); the parent keeps this wrapper
// because the affinity resolution touches only parent-owned state.
func chatSessionIdentity(req *chatRequest, gw *gateway.NenyaGateway) (string, bool) {
	raw, ok := derivedSessionKey(req)
	if !ok {
		return raw, ok
	}
	if req.AffinityDone {
		return req.AffinityKey, true
	}
	req.AffinityKey = raw
	if gw != nil && gw.AgentState != nil && gw.AgentState.Affinity != nil {
		req.AffinityKey = gw.AgentState.Affinity.ResolveIdentity(raw, routing.BuildAffinityChain(req.Payload))
	}
	req.AffinityDone = true
	return req.AffinityKey, true
}

// derivedSessionKey returns the memoized stable session key for the
// request. It is computed eagerly in resolveRouting immediately after
// agent resolution (both sticky routing and the opencode-session header
// need the same value; the derivation performs prompt-file I/O and hashes
// the first user message, so it must not run twice per request). Later
// callers only read the memo.
func derivedSessionKey(req *chatRequest) (string, bool) {
	if req.SessionKeyDone {
		return req.SessionKey, req.SessionKeyOK
	}
	req.SessionKey, req.SessionKeyOK = sessionKeyFromRequest(req, req.Agent)
	req.SessionKeyDone = true
	return req.SessionKey, req.SessionKeyOK
}

const (
	// opencodeSessionHeader is the HTTP header carrying a stable
	// per-conversation session ID. OpenCode Zen/Go requires it on every chat
	// request for efficient routing and prompt caching.
	opencodeSessionHeader = "X-Opencode-Session"
	// opencodeSessionIDHeader is the NAMESPACED session identity OpenCode
	// v1.18.34+ sends (PR #52370). It names the same logical identity as
	// the legacy header and wins when both are present; both are emitted
	// (and forwarded) with one value so provider-side affinity cannot see
	// two identities for one conversation (NENYA-143).
	opencodeSessionIDHeader = "X-Opencode-Session-Id"
	// opencodeParentSessionHeader names the parent conversation for
	// sub-agent sessions (namespaced, v1.18.34+). It states a client-side
	// relationship and is never synthesized.
	opencodeParentSessionHeader = "X-Opencode-Parent-Session-Id"
	// legacy session-identity aliases, treated as one logical identity
	// behind the namespaced header.
	legacySessionIDHeader       = "X-Session-Id"
	legacySessionAffinityHeader = "X-Session-Affinity"
	// xaiConvIDHeader is xAI's per-conversation affinity spelling
	// (Gateway Hardening II, opencode #67397): xAI's server-side cache
	// affinity reads x-grok-conv-id, which the OpenCode canonical pair
	// never carried — dispatches to xAI dead-ended server-side affinity.
	// Emitted with the same one identity as the rest of the family and
	// recognized as a client identity source (rank 5): an xAI-protocol
	// client's conv-id IS its per-conversation cache identity. Clamped to
	// the documented 64-char bound (routing.TruncateAffinityKey).
	xaiConvIDHeader = "X-Grok-Conv-Id"
	// legacyParentSessionHeader is the legacy spelling of the parent
	// relationship.
	legacyParentSessionHeader = "X-Parent-Session-Id"
	// opencodeSessionIDLen is the number of hex characters retained from the
	// 64-char session-key digest when synthesizing a session ID. Guarded at
	// use: routing.SessionKey currently always returns 64 chars, but a
	// shorter future digest must degrade to "no header", not panic.
	opencodeSessionIDLen = 16
	// maxOpencodeSessionHeaderLen bounds the accepted client-supplied
	// session ID length.
	maxOpencodeSessionHeaderLen = 256
)

// validSessionHeaderValue reports whether s is a usable outbound HTTP
// header value: printable ASCII plus tab, non-empty, no whitespace-only
// values, and within the length bound. The http.Transport rejects other
// byte values at request-write time (mid-retry-loop, with the raw value in
// the error text); validating here lets Nenya replace an unusable client
// value with a synthesized one. obs-text bytes (0x80-0xFF, e.g. UTF-8
// session IDs) are intentionally rejected: Go's transport would forward
// them, but ASCII-only keeps the synthesized-or-forwarded behavior uniform
// across upstreams.
func validSessionHeaderValue(s string) bool {
	if s == "" || len(s) > maxOpencodeSessionHeaderLen {
		return false
	}
	visible := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b != '\t' && (b < 0x20 || b > 0x7E) {
			return false
		}
		if b != ' ' && b != '\t' {
			visible = true
		}
	}
	return visible
}

// sessionIdentityHeaderNames lists the client session-identity header
// names in precedence order (namespaced > legacy) — the whole set is one
// logical identity (NENYA-143). OpenCode sends one branch, not all: the
// Zen/Go branch carries the canonical name, other providers carry the
// legacy aliases.
var sessionIdentityHeaderNames = [...]string{
	opencodeSessionIDHeader,
	opencodeSessionHeader,
	legacySessionIDHeader,
	legacySessionAffinityHeader,
	xaiConvIDHeader,
}

// sessionParentHeaderNames lists the parent-relationship header names.
var sessionParentHeaderNames = [...]string{
	opencodeParentSessionHeader,
	legacyParentSessionHeader,
}

// clientSessionIdentity returns the client-supplied session identity: the
// first USABLE present header in precedence order (namespaced wins), so an
// unusable higher-precedence value falls through to a usable lower one
// instead of discarding the client's real conversation id. clientSupplied
// is false when no usable identity was present (the caller synthesizes).
func clientSessionIdentity(r *http.Request) (id string, clientSupplied bool) {
	return sessionIdentityFromHeaders(r.Header)
}

// sessionIdentityFromHeaders is clientSessionIdentity over an arbitrary
// header set (the dispatch path consults the same identity the chat routes
// synthesized, NENYA-158).
func sessionIdentityFromHeaders(h http.Header) (id string, clientSupplied bool) {
	for _, name := range sessionIdentityHeaderNames {
		if v := h.Get(name); v != "" && validSessionHeaderValue(v) {
			return v, true
		}
	}
	return "", false
}

// sessionIdentityOrEmpty returns the request's coherent session identity,
// or "" when none is usable (NENYA-158).
func sessionIdentityOrEmpty(r *http.Request) string {
	id, _ := clientSessionIdentity(r)
	return id
}

// sanitizeSessionHeaders drops unusable session-header values before the
// shared upstream allowlist copies them (NENYA-143): http.Transport
// rejects control bytes at request-write time (mid-retry-loop, 502 for
// the request), and every dispatch path shares buildUpstreamRequest's
// allowlist while the value sanitation used to run on the chat routes
// only.
func sanitizeSessionHeaders(h http.Header) {
	for _, name := range sessionIdentityHeaderNames {
		if v := h.Get(name); v != "" && !validSessionHeaderValue(v) {
			h.Del(name)
		}
	}
	for _, name := range sessionParentHeaderNames {
		if v := h.Get(name); v != "" && !validSessionHeaderValue(v) {
			h.Del(name)
		}
	}
}

// ensureOpencodeSessionHeader guarantees the chat request carries one
// coherent session identity across the canonical and namespaced header
// names before upstream dispatch (NENYA-143). The client's value is
// preserved verbatim when usable — the namespaced header wins when both
// are present, and both names are then emitted with that one value so
// provider-side affinity cannot see two identities. An absent or unusable
// client value is replaced with a stable identifier synthesized from the
// sticky-session key (agent name, system prompt, and first user message
// taken from the raw client payload), so the value stays constant across
// the turns of a conversation while remaining distinct per conversation.
// Requests without a derivable key are dispatched with the client header
// only when it is a valid header value; an unusable value is dropped so it
// cannot fail every round trip inside http.Transport. Parent-relationship
// headers are forwarded when usable and dropped otherwise (never
// synthesized: they state a client-side relationship). The headers are set
// on the inbound request so every downstream dispatch path (retry loop,
// stream continuation, MCP buffered loop) inherits them via
// buildUpstreamRequest's srcHeaders.
func ensureOpencodeSessionHeader(gw *gateway.NenyaGateway, r *http.Request, req *chatRequest) {
	id, clientSupplied := clientSessionIdentity(r)
	if !clientSupplied {
		// req.Agent was resolved once in resolveRouting; the identity (raw
		// key plus NENYA-39 affinity fork check) is memoized on the
		// request, so sticky and non-sticky agents each resolve at most
		// once per request.
		if key, ok := chatSessionIdentity(req, gw); ok && len(key) >= opencodeSessionIDLen {
			id = "nenya-" + key[:opencodeSessionIDLen]
		}
	}
	// Drop only values that are themselves unusable (a usable
	// lower-precedence value was adopted above, or is preserved when no
	// identity is available): an unusable value would fail every round
	// trip inside http.Transport.
	sanitizeSessionHeaders(r.Header)
	if id != "" {
		r.Header.Set(opencodeSessionHeader, id)
		r.Header.Set(opencodeSessionIDHeader, id)
		// Affinity families (Gateway Hardening II, opencode #67397): every
		// provider family reads its own spelling of the ONE identity —
		// generic upstreams see X-Session-Id, Vercel/Fireworks-class read
		// X-Session-Affinity, xAI reads X-Grok-Conv-Id. All three clamp to
		// the documented 64-char bound (rune-safe) so a provider reading
		// two spellings never sees two values for one identity; the
		// OpenCode canonical pair forwards verbatim. Synthesized identities
		// previously never reached the legacy/affinity spellings,
		// dead-ending server-side affinity for those providers.
		affinity := routing.TruncateAffinityKey(id)
		r.Header.Set(legacySessionIDHeader, affinity)
		r.Header.Set(legacySessionAffinityHeader, affinity)
		r.Header.Set(xaiConvIDHeader, affinity)
		if !clientSupplied && gw.Logger != nil && gw.Logger.Enabled(r.Context(), slog.LevelDebug) {
			gw.Logger.Debug("synthesized opencode session header", "session_id", id, "model", req.ModelName)
		}
	}
	// Parents state a client-side relationship: adopt a usable value onto
	// the namespaced name so it reaches upstream, drop unusable values,
	// never synthesize.
	parent := ""
	for _, h := range sessionParentHeaderNames {
		if v := r.Header.Get(h); v != "" && validSessionHeaderValue(v) {
			parent = v
			break
		}
	}
	if parent != "" {
		r.Header.Set(opencodeParentSessionHeader, parent)
	}
}

// agentStickyTTL returns the agent's configured sticky session idle TTL,
// falling back to the routing default when unset or non-positive.
func agentStickyTTL(agent config.AgentConfig) time.Duration {
	if agent.StickySessionTTLSeconds <= 0 {
		return routing.DefaultSessionTTL
	}
	// Load validation caps the configured value at 24h; clamp here too so a
	// non-validating construction path (test-built gateway, future loader)
	// cannot pin a session for an arbitrary duration (NENYA-196).
	seconds := agent.StickySessionTTLSeconds
	if seconds > config.MaxStickySessionTTLSeconds {
		seconds = config.MaxStickySessionTTLSeconds
	}
	return time.Duration(seconds) * time.Second
}

// firstUserMessage extracts the content of the first message with role
// "user" from the payload messages. Falls back to the first message's
// content if no user message is present yet.
func firstUserMessage(payload map[string]any) (string, bool) {
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		return "", false
	}
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "user" {
			if text := messageText(msg["content"]); text != "" {
				return text, true
			}
		}
	}
	if msg, ok := messages[0].(map[string]any); ok {
		if text := messageText(msg["content"]); text != "" {
			return text, true
		}
	}
	return "", false
}

// messageText renders message content as a plain string for session keying.
func messageText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, part := range c {
			if obj, ok := part.(map[string]any); ok {
				if text, ok := obj["text"].(string); ok {
					sb.WriteString(text)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}

// firstActiveTarget returns the first target not in cooling state, or the
// first target if none are flagged. PeakDemoted is deliberately NOT
// skipped here (unlike indexOfActiveTarget): an agent whose every target
// is peak-demoted — a sole peak provider — must stay pinnable, and the
// demoted head is the only choice. A "consistency" skip would strand
// new-session and migrated pins (NENYA-466).
func firstActiveTarget(targets []routing.UpstreamTarget) (routing.UpstreamTarget, bool) {
	for _, t := range targets {
		if !t.Cooling {
			return t, true
		}
	}
	if len(targets) > 0 {
		return targets[0], true
	}
	return routing.UpstreamTarget{}, false
}

// indexOfActiveTarget returns the index of the first ACTIVE (non-cooling,
// non-peak-demoted) target matching the given provider and model, or -1 if
// not found. Cooling pins are never promoted back to targets[0] to avoid
// re-firing a rate-limited provider mid-cooldown; peak-demoted targets are
// likewise never promoted — demotion is ordering policy and promotion
// would undo it (NENYA-466).
func indexOfActiveTarget(targets []routing.UpstreamTarget, provider, model string) int {
	for i, t := range targets {
		if t.Cooling || t.PeakDemoted {
			continue
		}
		if t.Provider == provider && t.Model == model {
			return i
		}
	}
	return -1
}

// moveToFront reorders the target slice placing the element at index i at
// the front, preserving relative order of the rest.
func moveToFront(targets []routing.UpstreamTarget, i int) []routing.UpstreamTarget {
	if i <= 0 || i >= len(targets) {
		return targets
	}
	t := targets[i]
	copy(targets[1:i+1], targets[:i])
	targets[0] = t
	return targets
}

func getAgentCooldown(agent config.AgentConfig) time.Duration {
	secs := agent.CooldownSeconds
	if secs == 0 {
		secs = routing.DefaultAgentCooldownSec
	}
	return time.Duration(secs) * time.Second
}

// earliestModelLockExpiry returns the earliest LIVE model-lock expiry
// across the agent's configured targets (NENYA-398): the bench horizon a
// rejection may surface as a machine-readable retry hint. Expired entries
// are gated here — GetModelLockUntil returns stored instants without a
// liveness check, and a stale horizon must never surface. Zero when
// nothing is locked — callers must not invent a horizon.
func earliestModelLockExpiry(gw *gateway.NenyaGateway, agentName string, agent config.AgentConfig) time.Time {
	var earliest time.Time
	for _, m := range agent.Models {
		until := gw.AgentState.CB.GetModelLockUntil(routing.CoolKeyFor(agentName, m.Provider, m.Model))
		if until.After(time.Now()) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return earliest
}

// benchExclusionError renders the all-models-excluded 413. Two causes land
// here: a bare context-fit exclusion (no model lock — no horizon, nothing
// invented) and a bench-driven exclusion (NENYA-398: the classifier's
// backoff ladder, extended with upstream-declared windows at bench time —
// the rejection carries the earliest live lock horizon so a transient bench
// is machine-distinguishable from a context-fit exclusion). Both horizon
// fields derive from ONE ceil-to-the-second instant so they can never
// contradict each other (retry_after_seconds counts to the same rounded
// instant, minimum 1). The 413 status/kind contract is unchanged.
func benchExclusionError(req *chatRequest, gw *gateway.NenyaGateway, agent config.AgentConfig) *httpError {
	hint := earliestModelLockExpiry(gw, req.ModelName, agent)
	if hint.IsZero() {
		gw.Logger.Warn("all models excluded by max_context",
			"agent", req.ModelName, "tokens", req.TokenCount)
		return &httpError{
			Code:    http.StatusRequestEntityTooLarge,
			Message: "Request too large for all configured models in this agent",
			Kind:    infra.ErrorKindPayloadTooLarge,
		}
	}
	// NENYA-398: the exclusion is bench-driven — do not blame context
	// size in the ops log.
	gw.Logger.Warn("all models excluded by model lock (bench)",
		"agent", req.ModelName, "tokens", req.TokenCount,
		"recover_at", hint.UTC().Format(time.RFC3339))
	hintCeil := hint.Truncate(time.Second)
	if hintCeil.Before(hint) {
		hintCeil = hintCeil.Add(time.Second)
	}
	return &httpError{
		Code:              http.StatusRequestEntityTooLarge,
		Message:           "Request too large for all configured models in this agent",
		Kind:              infra.ErrorKindPayloadTooLarge,
		RecoverAt:         hintCeil,
		RetryAfterSeconds: int(time.Until(hintCeil).Seconds()) + 1,
	}
}

func handleEmptyAgentTargets(req *chatRequest, gw *gateway.NenyaGateway, agent config.AgentConfig) ([]routing.UpstreamTarget, string, time.Duration, int, *httpError) {
	if len(agent.Models) > 0 {
		return nil, "", 0, 0, benchExclusionError(req, gw, agent)
	}
	gw.Logger.Error("agent has no models configured", "agent", req.ModelName)
	// NENYA-199: the client named an agent that cannot serve any request.
	// The condition is request-scoped and deterministic (unlike a deployment
	// gap, which stays 503/internal), so it is a 422 unsupported_combination
	// rather than a 500.
	return nil, "", 0, 0, &httpError{
		Code:    infra.ErrorKindUnsupported.HTTPStatus(),
		Message: "Agent has no models configured",
		Kind:    infra.ErrorKindUnsupported,
	}
}

func reorderTargetsByLatency(req *chatRequest, gw *gateway.NenyaGateway, targets []routing.UpstreamTarget) []routing.UpstreamTarget {
	switch gw.Config.Governance.RoutingStrategy {
	case "balanced":
		return routing.SortTargetsByBalanced(targets, gw.LatencyTracker, gw.CostTracker, gw.ModelCatalog, routing.SortOptions{
			LatencyWeight:     gw.Config.Governance.RoutingLatencyWeight,
			CostWeight:        gw.Config.Governance.RoutingCostWeight,
			BillingMode:       routing.BillingMode(gw.Config.Governance.CostMode),
			BillingEconomy:    gw.Config.Governance.BillingEconomyScale,
			BillingQuality:    gw.Config.Governance.BillingQualityScale,
			BillingModel:      collectProviderBillingModels(gw.Providers),
			BillingFreeOnly:   collectProviderFreeOnly(gw.Providers),
			BillingFreeModels: collectProviderFreeModels(gw.Providers),
			RequestCaps:       detectRequestCapabilities(req.Payload),
		})
	default:
		// NENYA-190: the warm-cache tie-break is config-gated, off by
		// default; latency remains the primary order. NENYA-202 follow-up:
		// gated on a request-size floor (a small prompt has nothing worth
		// re-ingesting) and its near-tie band is configurable.
		var warm func(model, provider string) bool
		if gw.Config.Governance.AutoReorderPreferWarmCache != nil && *gw.Config.Governance.AutoReorderPreferWarmCache &&
			req.TokenCount >= gw.Config.Governance.EffectiveWarmCacheMinTokens() {
			warm = gw.CacheState.Warm
		}
		band := gw.Config.Governance.EffectiveWarmCacheBandPct() / 100.0
		return routing.SortTargetsByLatencyWithWarmth(targets, gw.LatencyTracker, nil, warm, band)
	}
}

func collectProviderBillingModels(providers map[string]*config.Provider) map[string]string {
	result := make(map[string]string)
	for name, p := range providers {
		if p.Billing != nil && p.Billing.Model != "" {
			result[name] = string(p.Billing.Model)
		}
	}
	return result
}

func collectProviderFreeOnly(providers map[string]*config.Provider) map[string]bool {
	result := make(map[string]bool)
	for name, p := range providers {
		if p.Billing != nil && p.Billing.FreeOnly {
			result[name] = true
		}
	}
	return result
}

func collectProviderFreeModels(providers map[string]*config.Provider) map[string][]string {
	result := make(map[string][]string)
	for name, p := range providers {
		if p.Billing != nil && len(p.Billing.FreeModels) > 0 {
			result[name] = p.Billing.FreeModels
		}
	}
	return result
}

// filterExhaustedTargets drops targets whose serving account is
// billing-exhausted and, for providers that require credentials (any
// AuthStyle except config.AuthStyleNone), targets whose credential is empty.
// Two distinct empty-credential cases are covered: (1) the selector reported
// not-ok — the selector (GetProviderAPIKeyForModel) already includes the
// legacy static-key fallback, so forward-time resolution fails identically;
// (2) a pool account resolved ok but carries an empty credential — a
// misconfiguration whose drop avoids billing misattribution and broken pins.
// Forwarding either case would produce a guaranteed upstream 401 instead of
// failing over to the next target.
// tracker may be nil (skips exhaustion checks); logger must be non-nil.
func filterExhaustedTargets(targets []routing.UpstreamTarget, tracker *billing.BillingTracker, providers map[string]*config.Provider, logger *slog.Logger, byokRequested bool) []routing.UpstreamTarget {
	if len(targets) == 0 {
		return targets
	}
	filtered := make([]routing.UpstreamTarget, 0, len(targets))
	for _, t := range targets {
		if byokRequested && providerAllowsBYOK(providers, t.Provider) {
			// A caller-funded request is served with the caller's credential:
			// the shared account's exhaustion and the shared key's absence are
			// not evidence about it (NENYA-195). Keep the target for the BYOK
			// override to claim; a provider that did not opt in is still
			// filtered normally.
			filtered = append(filtered, t)
			continue
		}
		if tracker != nil && tracker.IsExhausted(t.Provider, t.AccountName) {
			logger.Debug("skipping exhausted billing account",
				"provider", t.Provider, "account", t.AccountName, "model", t.Model)
			continue
		}
		if t.Credential == "" && requiresCredentials(providers, t.Provider) {
			logger.Debug("skipping target without resolved credential",
				"provider", t.Provider, "model", t.Model)
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered
}

// providerAllowsBYOK reports whether a provider declared allow_byok, i.e.
// accepts a caller-supplied credential (NENYA-195).
func providerAllowsBYOK(providers map[string]*config.Provider, name string) bool {
	p, ok := providers[name]
	return ok && p.AllowBYOK
}

// requiresCredentials reports whether the named provider needs an explicit
// credential. Providers with AuthStyle config.AuthStyleNone legitimately run
// without one; unknown providers are given the benefit of the doubt.
func requiresCredentials(providers map[string]*config.Provider, name string) bool {
	p, ok := providers[name]
	if !ok {
		return false
	}
	return p.AuthStyle != config.AuthStyleNone
}

func (p *Proxy) resolveModelRouting(ctx context.Context, req *chatRequest, gw *gateway.NenyaGateway) ([]routing.UpstreamTarget, string, time.Duration, int, *httpError) {
	if isNonChatModel(gw, req.ModelName) {
		gw.Logger.Warn("model is not a chat model; refusing chat routing", "model", req.ModelName)
		return nil, "", 0, 0, &httpError{
			Code:    http.StatusBadRequest,
			Message: util.ErrNonChatModel,
			Kind:    infra.ErrorKindInvalidRequest,
		}
	}

	matches := routing.ResolveProviders(req.ModelName, gw.Providers, gw.ModelCatalog)
	if len(matches) == 0 {
		gw.Logger.Warn("no provider found for model", "model", req.ModelName)
		return nil, "", 0, 0, &httpError{
			Code:    http.StatusBadRequest,
			Message: util.ErrNoProvider,
			Kind:    infra.ErrorKindModelNotFound,
		}
	}

	targets := buildProviderTargets(ctx, matches, gw, gw)
	targets = filterExhaustedTargets(targets, gw.BillingTracker, gw.Providers, gw.Logger, req.BYOKRequested)
	// Peak-hour demotion (NENYA-466): this route has no latency reorder and
	// no sticky router, so demotion simply partitions the filtered list.
	targets = applyPeakDemotion(targets, gw, time.Now(), req.BYOKRequested)
	if len(targets) == 0 {
		gw.Logger.Error("no valid providers after filtering", "model", req.ModelName)
		return nil, "", 0, 0, &httpError{
			Code:    http.StatusServiceUnavailable,
			Message: "No valid providers available",
			Kind:    infra.ErrorKindQuotaExhausted,
		}
	}

	targetStrings := make([]string, len(targets))
	for i, t := range targets {
		targetStrings[i] = fmt.Sprintf("%s/%s", t.Provider, t.Model)
	}
	gw.Logger.Info("model routing", "model", req.ModelName, "providers", len(targets), "targets", targetStrings)
	return targets, "", 0, 0, nil
}

func buildProviderTargets(ctx context.Context, matches []routing.ProviderMatch, gw *gateway.NenyaGateway, accountSelector routing.AccountSelector) []routing.UpstreamTarget {
	targets := make([]routing.UpstreamTarget, 0, len(matches))
	for _, m := range matches {
		provider, ok := gw.Providers[m.Provider]
		if !ok {
			continue
		}
		url := routing.ProviderURL(m.Provider, "", m.Format, provider.FormatURLs, gw.Providers)
		t := routing.UpstreamTarget{
			URL:        url,
			Model:      m.Model,
			Format:     m.Format,
			Provider:   m.Provider,
			MaxContext: m.MaxContext,
			MaxOutput:  m.MaxOutput,
		}
		if accountSelector != nil {
			if cred, acctID, ok := accountSelector.SelectCredentialForModel(ctx, m.Provider, m.Model); ok {
				t.AccountName = acctID
				t.Credential = cred
			}
		}
		targets = append(targets, t)
	}
	return targets
}

// resolveCache checks the response cache and returns a cache key. If a cached
// response is found and served, it returns ("", httpError) to signal early return.
func (p *Proxy) resolveCache(w http.ResponseWriter, r *http.Request, gw *gateway.NenyaGateway, req *chatRequest) (string, *httpError) {
	if req.BYOK {
		// A caller-funded request is never stored or replayed from the shared
		// response cache (NENYA-195): the cache would serve it to (or charge
		// it against) the wrong party.
		return "", nil
	}
	if gw.ResponseCache == nil {
		return "", nil
	}

	authToken := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	// NENYA-154: the fingerprint mixes the caller's auth identity with the
	// effective content-policy identity (resolved agent, client wire format,
	// and the redaction/entropy/injection/spotlight/egress/canary knobs), so a
	// response cached under different guardrails can never be replayed — the
	// GoModel incident (#971) where a pre-redaction body was served on a cache
	// HIT. See resolveCachePolicyScope for the composition.
	//
	// The auth identity is the presented bearer credential (the value the auth
	// layer validated), matching the NENYA-189 namespace derivation; the key is
	// also the store key on force-refresh, so it is computed before the
	// lookup is skipped.
	scope := resolveCachePolicyScope(req.AgentName, req.Agent, req.SourceFormat, &gw.Config)
	if scope == "" {
		// The policy identity could not be serialized: skip the response cache
		// entirely rather than keying on a policy-free fingerprint.
		return "", nil
	}
	cacheKey := infra.FingerprintPayloadScoped(req.Payload, authToken, scope)
	if r.Header.Get(gw.Config.ResponseCache.ForceRefreshHeader) == "" {
		embedFunc := p.buildEmbedFunc(gw, r, req.Payload)
		model := req.ModelName
		if data, ok, cacheType := gw.ResponseCache.Lookup(r.Context(), cacheKey, model, req.Stream, embedFunc); ok {
			p.replayCachedResponse(gw, w, r, data, cacheType)
			return "", &httpError{Code: http.StatusNoContent, Message: "cache hit"}
		}
	}
	return cacheKey, nil
}

func (p *Proxy) buildEmbedFunc(gw *gateway.NenyaGateway, r *http.Request, payload map[string]any) func() ([]float32, error) {
	if !gw.Config.ResponseCache.EnableSemantic {
		return nil
	}

	return func() ([]float32, error) {
		messagesRaw, ok := payload["messages"]
		if !ok {
			return nil, nil
		}
		messages, ok := messagesRaw.([]any)
		if !ok || len(messages) == 0 {
			return nil, nil
		}

		userText := p.extractUserMessagesForEmbedding(gw, messages)
		if userText == "" {
			return nil, nil
		}

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		return gw.Embedder.Embed(ctx, userText)
	}
}

func (p *Proxy) extractUserMessagesForEmbedding(gw *gateway.NenyaGateway, messages []any) string {
	return embeddingUserText(messages, gw.Logger)
}

// resolvePipelineContext extracts messages, MCP tool state, limits, and client
// profile from the validated request, preparing the payload for the content
// filtering pipeline.
// Returns messages, MCP tools flag, soft/hard limits, window max context, and client profile.
// Proactive truncation thresholds:
//   - SoftLimit: triggers Ollama summarization. Defaults to 1/8 of MaxContext;
//     context.soft_limit_tokens overrides it when > 0, clamped to the hard
//     limit so the bouncer always engages before truncation.
//   - HardLimit: absolute truncation limit. Defaults to
//     util.DeriveInputTokenBudget(MaxContext, effectiveOutput), i.e.
//     min(MaxContext/4*3, MaxContext - output), where output is the request's
//     effective output room (the smaller of the client max_tokens and the
//     model's declared MaxOutput). Without the reservation a
//     1M-context/384K-output model would allow 750K input + 384K output,
//     overshooting the window. context.hard_limit_tokens overrides it.
//
// The limits are derived from the primary target (req.Targets[0]); the
// per-target TrimPayload guard for failover targets lives in
// routing.resolveTransformInputBudget.
//
// If MaxContext is unknown (<=0), truncation is disabled (limits=0) and the full payload
// is sent upstream. The upstream provider may return context_length_exceeded, which triggers
// automatic retry with summarization.
func (p *Proxy) resolvePipelineContext(r *http.Request, gw *gateway.NenyaGateway, req *chatRequest) ([]any, bool, int, int, int, pipeline.ClientProfile) {
	messagesRaw, ok := req.Payload["messages"]
	if !ok {
		return nil, false, 0, 0, 0, pipeline.ClientProfile{}
	}
	messages, ok := messagesRaw.([]any)
	if !ok || len(messages) == 0 {
		gw.Logger.Warn("messages field is not a non-empty array, skipping Ollama interception")
		return nil, false, 0, 0, 0, pipeline.ClientProfile{}
	}

	autoSearchCtx, autoSearchCancel := context.WithTimeout(r.Context(), mcpAutoSearchTimeout)
	p.injectAutoSearch(gw, autoSearchCtx, req.Payload, messages, req)
	autoSearchCancel()
	// NENYA-183: HasMCPTools follows what was actually injected, not what the
	// agent configures — a key whose grant covers no tool must not take the
	// buffered MCP tool loop (which withholds the response until the loop ends).
	injectedMCPTools := p.injectMCPTools(gw, req.Payload, req)

	softLimit, hardLimit := p.resolveTargetLimits(gw, req)

	windowMaxCtx := routing.ResolveWindowMaxContext(req.ModelName, gw.Config.Agents, gw.ModelCatalog)
	profile := pipeline.ClassifyClient(r.Header)
	if profile.IsIDE {
		gw.Logger.Debug("IDE client detected", "client", profile.ClientName)
	}

	return messages, injectedMCPTools, softLimit, hardLimit, windowMaxCtx, profile
}

// resolveTargetLimits derives the proactive soft (summarization trigger) and
// hard (truncation) token limits from the primary target. It returns 0,0 when
// there is no target or the context window is unknown, disabling proactive
// truncation. See resolvePipelineContext for the semantics.
func (p *Proxy) resolveTargetLimits(gw *gateway.NenyaGateway, req *chatRequest) (softLimit, hardLimit int) {
	if len(req.Targets) == 0 {
		return 0, 0
	}
	primaryTarget := req.Targets[0]
	if primaryTarget.MaxContext <= 0 {
		gw.Logger.Warn("MaxContext unknown for model, proactive truncation disabled — configure max_context to enable",
			"model", req.ModelName,
			"provider", primaryTarget.Provider)
		return 0, 0
	}
	effectiveOut := util.EffectiveOutputTokens(req.Payload, primaryTarget.MaxOutput)
	hardLimit = util.DeriveInputTokenBudget(primaryTarget.MaxContext, effectiveOut)
	if hl := gw.Config.Context.HardLimitTokens; hl > 0 {
		hardLimit = hl
	}
	softLimit = deriveSoftLimit(gw.Config.Context.SoftLimitTokens, primaryTarget.MaxContext, hardLimit)
	return softLimit, hardLimit
}

// deriveSoftLimit returns the summarization trigger token count for a model:
// the absolute context.soft_limit_tokens override when it is positive, clamped
// to the hard limit (and thus to maxContext), else maxContext/8. Clamping keeps
// soft <= hard so the bouncer always engages before the trim budget is reached.
// maxContext is known to be positive at the call site.
func deriveSoftLimit(softLimitTokens, maxContext, hardLimit int) int {
	if softLimitTokens <= 0 {
		return maxContext / 8
	}
	limit := maxContext
	if hardLimit > 0 && hardLimit < limit {
		limit = hardLimit
	}
	if softLimitTokens > limit {
		return limit
	}
	return softLimitTokens
}

// handleChatCompletions processes chat completion requests with optional content filtering and tool integration.
func (p *Proxy) handleChatCompletions(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
	gwStart := time.Now()
	// NENYA-140: OTel-lite request trace — continue an inbound W3C
	// traceparent when present, else root a fresh trace; echo the active
	// traceparent back so clients can correlate. The traced context flows
	// to every stage via r (WithContext). Disabled: fully inert (no
	// derivation, no spans, no header, no rand reads).
	// requestTrace, req and herr are read by the summary defer below: the
	// summary covers dispatch-bearing requests only (AUD-26 / NENYA-234) —
	// body-read failures and the cache-hit sentinel (nothing dispatched) do
	// not emit a misleading zero-stage summary.
	var requestTrace *tracing.RequestTrace
	var (
		req  *chatRequest
		herr *httpError
	)
	defer func() {
		if req != nil && herr == nil {
			requestTrace.Finish()
		}
	}()
	if !gw.Config.Governance.TracingEnabled() {
		r = r.WithContext(tracing.Disable(r.Context()))
	} else {
		traceName := strings.TrimPrefix(r.URL.Path, "/v1/")
		ctx, rt := tracing.StartRequest(r.Context(), gw.Logger, r.Header.Get("Traceparent"), traceName)
		r = r.WithContext(ctx)
		if tp := tracing.OutgoingTraceparent(r.Context()); tp != "" {
			w.Header().Set("Traceparent", tp)
		}
		requestTrace = rt
	}
	req, herr = p.validateChatRequest(w, r, gw, apiKey)
	if herr != nil {
		if herr.Code == http.StatusNoContent {
			// Cache-hit sentinel: nothing to render.
			return
		}
		renderBodyReadError(w, herr)
		return
	}

	ensureOpencodeSessionHeader(gw, r, req)

	pipelineOutcome, err := p.applyContentPipeline(gw, r.Context(), contentPipelineOpts{
		Payload:        req.Payload,
		TokenCount:     req.TokenCount,
		WindowMaxCtx:   req.WindowMaxCtx,
		Profile:        req.Profile,
		SoftLimit:      req.SoftLimit,
		HardLimit:      req.HardLimit,
		AgentName:      req.ModelName,
		Agent:          AgentPointer(req),
		TargetProvider: primaryTargetProvider(req.Targets),
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The client is gone (or the deadline burned): nothing to
			// dispatch, nothing to render.
			return
		}
		if writePipelineRejection(gw, w, err) {
			return
		}
		gw.Logger.Warn("content pipeline failed, proceeding with interceptor output", "err", err)
	}
	// NENYA-353: the tool-capability egress policy runs BEFORE the token
	// recount so a strip shrinks the payload the guards and token
	// accounting actually judge. Sensitive = the chain's redaction
	// signals fired on this request (secret patterns or entropy spans);
	// a strip also prunes the injected-MCP execution bookkeeping (the
	// loop's gate keys on those names — NENYA-162).
	if !p.applyToolEgressOutcome(gw, w, req, pipelineOutcome) {
		return
	}

	// NENYA-70: the interceptor chain/trim may have shrunk the payload after
	// the estimate was taken at request build. Pre-dispatch guards (TPM, cost)
	// and token accounting must judge the payload that is actually dispatched,
	// so refresh the count from the post-pipeline body.
	req.TokenCount = gw.CountRequestTokens(req.Payload)

	// Canary tripwire (Phase 060): inject AFTER the pipeline so the
	// marker never participates in redaction/compaction/token accounting
	// (it must not trigger the bouncer). The token threads to the
	// response-path watchers.
	canaryResult := pipeline.InjectCanary(gw.Config.Governance.Canary, gw.Logger, req.Payload)
	screen := egressScreenFor(gw)
	// Identity-in-prompt hygiene (aff26600): catalog the session
	// identity disclosed in prompt content once per request; the
	// response-path screens strip or log it and engine summaries never
	// carry it verbatim.
	identityMarkers := pipeline.CollectIdentityMarkers(gw.Config.Governance.IdentityScreen, req.Payload)
	identityAction := gw.Config.Governance.IdentityScreen.EffectiveAction()
	if canaryResult.Token != "" {
		gw.Logger.Debug("canary injected", "agent", req.AgentName)
	}

	gw.Metrics.RecordGatewayProcessing(r.Method, infra.NormalizeMetricPath(r.URL.Path), time.Since(gwStart))

	if req.HasMCPTools {
		// Identity output ceilings (issue 72939dae, round-1 MAJOR-1): the
		// MCP branch returns before the chat retry loop, so the clamp and
		// the daily output charge run here — the clamp lands on the shared
		// payload map (the loop re-marshals it per iteration) and the
		// charge is once per logical request with the loop's own NENYA-188
		// denial shape.
		if !admitMCPIdentityCeilings(gw, w, req, apiKey) {
			return
		}
		mcpproxy.ForwardToUpstreamWithMCP(p.mcpHost(), gw, w, r, forwardOptions{
			Targets:          req.Targets,
			Payload:          req.Payload,
			Stream:           req.Stream,
			Cooldown:         req.Cooldown,
			TokenCount:       req.TokenCount,
			AgentName:        req.AgentName,
			Agent:            req.Agent,
			MaxRetries:       req.MaxRetries,
			CacheKey:         req.CacheKey,
			KeyRef:           req.KeyRef,
			SourceFormat:     req.SourceFormat,
			APIKey:           apiKey,
			Canary:           canaryResult,
			IdentityMarkers:  identityMarkers,
			IdentityAction:   identityAction,
			Screen:           screen,
			EntropyRedacted:  pipelineOutcome.EntropyRedacted,
			WindowCompacted:  pipelineOutcome.WindowCompacted,
			InjectedMCPTools: req.InjectedMCPTools,
			StemRestoreMap:   pipelineOutcome.StemMapping,
			PreChainEstimate: pipelineOutcome.PreChainEstimate,
		})
		return
	}

	p.forwardToUpstream(gw, w, r, forwardOptions{
		Targets:          req.Targets,
		Payload:          req.Payload,
		Stream:           req.Stream,
		Cooldown:         req.Cooldown,
		TokenCount:       req.TokenCount,
		AgentName:        req.AgentName,
		Agent:            req.Agent,
		MaxRetries:       req.MaxRetries,
		CacheKey:         req.CacheKey,
		KeyRef:           req.KeyRef,
		SourceFormat:     req.SourceFormat,
		APIKey:           apiKey,
		Canary:           canaryResult,
		IdentityMarkers:  identityMarkers,
		IdentityAction:   identityAction,
		Screen:           screen,
		EntropyRedacted:  pipelineOutcome.EntropyRedacted,
		WindowCompacted:  pipelineOutcome.WindowCompacted,
		StemRestoreMap:   pipelineOutcome.StemMapping,
		PreChainEstimate: pipelineOutcome.PreChainEstimate,
	})
}

// replayCachedResponse serves a previously cached response. Every cached entry
// is an SSE stream (storeStreamCache is the only writer and always records
// stream=true), and the streaming path is selected by the upstream
// Content-Type rather than the client's `stream` flag — so the replay is
// always framed as SSE instead of trusting the request flag, which would
// serve SSE bytes under `Content-Type: application/json` for a client that
// omitted `stream: true` (NENYA-154 review).
func (p *Proxy) replayCachedResponse(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, data []byte, cacheType string) {
	var cacheStatus string
	switch cacheType {
	case "exact":
		cacheStatus = "HIT"
	case "semantic":
		cacheStatus = "SEMI-HIT"
	default:
		cacheStatus = "HIT"
	}

	gw.Logger.Info("response cache hit", "type", cacheType)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Nenya-Cache-Status", cacheStatus)
	w.WriteHeader(http.StatusOK)

	var dst io.Writer
	if fw, ok := newImmediateFlushWriter(w, resolveStreamStallTimeout(gw)); ok {
		dst = fw
	} else {
		dst = w
	}
	buf := getStreamBuffer()
	defer streamingBufPool.Put(buf)
	if _, err := copyStream(r.Context(), dst, bytes.NewReader(data), *buf); err != nil {
		gw.Logger.Error("failed to replay cached SSE stream", "err", err)
	}
}

// contentPipelineOpts groups the parameters for applyContentPipeline.
type contentPipelineOpts struct {
	Payload      map[string]interface{}
	TokenCount   int
	WindowMaxCtx int
	Profile      pipeline.ClientProfile
	SoftLimit    int
	HardLimit    int
	// AgentName is the canonical agent identity (top-level model field
	// as resolved by the proxy); Agent is the resolved config when it
	// names a configured agent (nil otherwise).
	AgentName string
	Agent     *config.AgentConfig
	// TargetProvider is the resolved primary target's provider name, used by
	// the cache_aware policy to detect automatic prefix caching.
	TargetProvider string
}

// AgentPointer returns the resolved agent config's address when
// ModelName named an agent, nil for direct model routes. It reads the
// shared resolution (HasAgent/Agent, set once in resolveRouting) instead
// of re-resolving — a re-resolution could diverge from every other
// consumer if the config reloads mid-request (AUD-83).
func AgentPointer(req *chatRequest) *config.AgentConfig {
	return req.AgentPointer()
}

// primaryTargetProvider returns the primary target's provider name, or "".
func primaryTargetProvider(targets []routing.UpstreamTarget) string {
	if len(targets) == 0 {
		return ""
	}
	return targets[0].Provider
}

// applyBufferedEgressPolicies runs the output-side defenses over a
// buffered response body: the ExfilGuard URL policy, the canary
// tripwire, and the advisory egress screen. Deterministic defenses may
// terminate the response with a structured error; the caller records the
// upstream usage before invoking this function (handleNonStreamingResponse,
// NENYA-167), so a terminated response still bills the tokens the upstream
// already consumed. Log/strip actions rewrite the body in place and let
// the response continue. The screen runs only when a deterministic
// signal fired (guard flagged, canary hit, or inbound entropy
// redaction): a screen-exfil verdict strengthens the outcome — to a
// structured block under strict action, a recorded detection otherwise
// — and never weakens a deterministic verdict.
func (p *Proxy) applyBufferedEgressPolicies(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, target routing.UpstreamTarget, agentName string, responseMap map[string]interface{}, egress bufferedEgressOpts) bool {
	guardFired := false
	// NENYA-351: the invisible-text guard runs FIRST — stripping hidden
	// characters normalizes the surfaces the exfil guard and canary scan
	// match against (detection-improving, never weakening).
	if gw.Config.Governance.EffectiveInvisibleTextEnabled() {
		guard := stream.NewInvisibleGuard(
			gw.Config.Governance.EffectiveInvisibleTextAction() == config.InvisibleActionStrip,
			gw.Config.Governance.EffectiveInvisibleTextSet() == config.InvisibleSetExtended,
			gw.Metrics)
		stripInvisibleTexts(guard, responseMap)
	}
	// NENYA-357: the buffered pseudonym restore — see
	// restoreResponseTexts for the ordering contract. The map merges the
	// gateway's derived declared terms with the request-scoped C050 stem
	// renderings (NENYA-360).
	if mapping := mergedRestoreMap(gw, egress.StemRestoreMap); len(mapping) > 0 {
		if n := restoreResponseTexts(responseMap, mapping); n > 0 {
			gw.Metrics.RecordPseudonymRestored(n)
		}
	}
	if guard := exfilGuardFor(gw, agentName); guard != nil {
		hits := inspectResponseTexts(guard, responseMap)
		guardFired = hits.fired
		if hits.blocked {
			// Upstream still consumed tokens on a blocked reply: they were
			// recorded by the caller's first extraction point
			// (handleNonStreamingResponse). Deterministic block stands; the
			// screen is not consulted.
			p.handleExfilBlock(gw, w, target.Model, hits.reason)
			return true
		}
	}
	// NENYA-366: the package-hallucination advisory (observe-only,
	// opt-in) over the buffered body.
	if gw.Config.Governance.EffectivePackageAdvisoryEnabled() {
		advisory := packageAdvisoryFor(gw, agentName)
		walkResponseText(responseMap, func(text string) string {
			advisory.ObserveText(text)
			return text // advisory: never mutates
		})
	}
	canaryHit, terminal := p.bufferedCanaryScan(gw, w, r, target, agentName, responseMap, egress.Canary)
	// Identity hygiene (aff26600): strip or count the cataloged markers
	// on every text surface; strip rewrites the surfaces in place (the
	// established NENYA-346 re-encode mechanics).
	p.bufferedIdentityScan(gw, responseMap, egress.IdentityMarkers, egress.IdentityAction, agentName, target.Model)
	if terminal {
		return true
	}
	return p.bufferedEgressScreen(gw, w, r, target, agentName, responseMap, egress.Screen,
		egress.EntropyRedacted || guardFired || canaryHit)
}

// bufferedCanaryScan scans the response for the canary token and
// applies canary policy. Returns hit (a deterministic egress-screen
// trigger even under log action) and terminal (the response was
// blocked and written).
func (p *Proxy) bufferedCanaryScan(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, target routing.UpstreamTarget, agentName string, responseMap map[string]interface{}, canary pipeline.CanarResult) (hit, terminal bool) {
	if canary.Token == "" {
		return false, false
	}
	hits := inspectCanaryTexts(responseMap, canary)
	if hits.ack {
		gw.Metrics.RecordCanaryAcknowledgment("buffered")
		gw.Logger.Info("model output narrates a gateway marker",
			"kind", "canary_ack", "channel", "buffered",
			"agent", agentName, "model", target.Model, "surface", hits.ackSurface)
	}
	if hits.markerEcho {
		gw.Metrics.RecordInjectionMarkerEcho("buffered")
		gw.Logger.Info("model output narrates a gateway marker",
			"kind", "sanitize_marker_echo", "channel", "buffered",
			"agent", agentName, "model", target.Model, "surface", hits.echoSurface)
	}
	// NENYA-458: a reasoning-only echo is a counted detection that
	// never blocks — metric + log with surface="reasoning", response
	// proceeds. A mixed response (actionable hit too) is recorded once
	// by the actionable branch below; the log line covers both.
	if hits.reasoningHit && !hits.hit {
		gw.Metrics.RecordExfilEvent("buffered")
		gw.Logger.Warn("canary detected in buffered output",
			"agent", agentName, "model", target.Model, "channel", "buffered",
			"match", hits.matchKind, "surface", "reasoning")
		return false, false
	}
	if !hits.hit {
		return false, false
	}
	gw.Metrics.RecordExfilEvent("buffered")
	gw.Logger.Warn("canary detected in buffered output",
		"agent", agentName, "model", target.Model, "channel", "buffered", "match", hits.matchKind)
	if canary.Action != config.CanaryActionBlock {
		return true, false
	}
	writeStructuredError(w, http.StatusForbidden, infra.ErrorKindExfilDetected,
		"response blocked: canary token detected in output")
	return true, true
}

// bufferedEgressScreen runs the advisory egress screen over the
// response when triggered. Returns true when the strict screen
// terminated the response with a structured block.
func (p *Proxy) bufferedEgressScreen(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, target routing.UpstreamTarget, agentName string, responseMap map[string]interface{}, screen *egressScreenRuntime, triggered bool) bool {
	if screen == nil || !triggered {
		return false
	}
	if !screen.ScreenOnce(r.Context(), agentName, collectResponseTexts(responseMap, screen.Judge.MaxBytes())) {
		return false
	}
	screen.RecordDetection(gw.Metrics)
	screen.LogScreenHit(gw.Logger, agentName, "buffered")
	if !screen.Strict {
		return false
	}
	writeStructuredError(w, http.StatusForbidden, infra.ErrorKindExfilDetected,
		"response blocked: egress screen detected data exfiltration")
	return true
}

// applyProviderHeaderFilters enforces providers.<name>.header_filters at
// dispatch (NENYA-201): for each configured header, every value (a header
// may repeat, and one value may be comma-joined) is checked against the
// filter — Allow first (only matching values survive), then Deny.
// Case-insensitive substring patterns, matching how versioned beta flags
// are spelled (a deny of "context-management" strips
// "context-management-2025-06-27" alone). A header with no surviving value
// is removed entirely; every stripped value is counted per provider and
// header.
func applyProviderHeaderFilters(gw *gateway.NenyaGateway, providerName string, h http.Header) {
	if gw == nil || providerName == "" || len(h) == 0 {
		return
	}
	p, ok := gw.Providers[providerName]
	if !ok || p == nil || len(p.HeaderFilters) == 0 {
		return
	}
	lowered := make(map[string]loweredFilter, len(p.HeaderFilters))
	for name, spec := range p.HeaderFilters {
		lowered[name] = lowerFilter(spec)
	}
	for name := range p.HeaderFilters {
		applyOneHeaderFilter(gw, providerName, h, lowered[name], textproto.CanonicalMIMEHeaderKey(name))
	}
}

// applyOneHeaderFilter enforces ONE lowered filter on its canonical header:
// matching pieces survive, stripped pieces are counted, and a header whose
// values were all stripped is removed entirely.
func applyOneHeaderFilter(gw *gateway.NenyaGateway, providerName string, h http.Header, filter loweredFilter, canonical string) {
	values := h.Values(canonical)
	if len(values) == 0 {
		return
	}
	kept := make([]string, 0, len(values))
	stripped := 0
	for _, v := range values {
		for _, piece := range strings.Split(v, ",") {
			piece = strings.TrimSpace(piece)
			if piece == "" {
				continue
			}
			if headerValueMatches(piece, filter) {
				kept = append(kept, piece)
			} else {
				stripped++
				gw.Metrics.RecordHeaderValueFiltered(providerName, canonical)
			}
		}
	}
	if stripped == 0 {
		return
	}
	// Rewrite rule: once any value is stripped the survivors are
	// re-serialized as trimmed ", "-joined values (a value that was
	// one comma-joined string becomes individual values); an
	// unstripped header keeps its original bytes.
	if len(kept) == 0 {
		h.Del(canonical)
	} else {
		h.Set(canonical, strings.Join(kept, ", "))
	}
}

// loweredFilter is a HeaderFilter with its patterns pre-lowercased, so the
// per-value match does not re-lower patterns on every request.
type loweredFilter struct {
	allow []string
	deny  []string
}

func lowerFilter(f config.HeaderFilter) loweredFilter {
	lower := func(patterns []string) []string {
		out := make([]string, len(patterns))
		for i, p := range patterns {
			out[i] = strings.ToLower(p)
		}
		return out
	}
	return loweredFilter{allow: lower(f.Allow), deny: lower(f.Deny)}
}

// headerValueMatches applies one lowered filter to one value: a non-empty
// Allow is an allowlist (the value must match a pattern), then Deny removes
// matches. When a value matches BOTH lists, deny wins. Patterns are
// case-insensitive substrings.
func headerValueMatches(value string, filter loweredFilter) bool {
	lower := strings.ToLower(value)
	if len(filter.allow) > 0 {
		matched := false
		for _, a := range filter.allow {
			if a != "" && strings.Contains(lower, a) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, d := range filter.deny {
		if d != "" && strings.Contains(lower, d) {
			return false
		}
	}
	return true
}

// anthropicFormatTarget reports whether a provider speaks the Anthropic
// wire format, so Anthropic-only request-option headers are only forwarded
// there (NENYA-171).
func anthropicFormatTarget(gw *gateway.NenyaGateway, providerName string) bool {
	if gw == nil || providerName == "" {
		return false
	}
	if p, ok := gw.Providers[providerName]; ok && p != nil {
		return p.ApiFormat == "anthropic"
	}
	return false
}

// applyAnthropicBetaHeader forwards a client Anthropic-Beta flag onto an
// Anthropic-format dispatch (NENYA-171) — extracted from
// buildUpstreamRequest (its second branch pushed the function over the
// complexity gate when the NENYA-363 verification hook landed).
func applyAnthropicBetaHeader(gw *gateway.NenyaGateway, providerName string, srcHeaders, dst http.Header) {
	if anthropicFormatTarget(gw, providerName) {
		if beta := srcHeaders.Get("Anthropic-Beta"); beta != "" {
			dst.Set("Anthropic-Beta", beta)
		}
	}
}

// buildUpstreamRequest assembles the upstream request. NENYA-363: the
// final body passes the dispatch verification pass first — the returned
// body is what actually went into the request (the redact action
// rewrites spans in place), so callers logging the body log the
// verified bytes, not the pre-verification ones. agentName feeds the
// audit-log identity on dispatch-surface entries ("" on utility paths
// that have no agent).
func (p *Proxy) buildUpstreamRequest(gw *gateway.NenyaGateway, ctx context.Context, method, url string, body []byte, providerName, modelName, agentName, preselectedCredential string, srcHeaders http.Header) (*http.Request, []byte, error) {
	body, verifyErr := p.verifyDispatchBody(gw, agentName, modelName, body)
	if verifyErr != nil {
		return nil, body, verifyErr
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewBuffer(body))
	if err != nil {
		return nil, body, fmt.Errorf("failed to create upstream request: %w", err)
	}
	if err := routing.InjectAPIKeyWithGatewayCtx(ctx, providerName, modelName, gw, req.Header, preselectedCredential); err != nil {
		return nil, body, fmt.Errorf("API key injection failed: %w", err)
	}
	// Anthropic beta flags (the extended-cache-TTL class among others) are
	// request options the upstream honors per flag: forward them only on
	// Anthropic-format dispatches (an OpenAI-compatible endpoint would not
	// know the header), so an explicit client cache option is not silently
	// downgraded (NENYA-171).
	applyAnthropicBetaHeader(gw, providerName, srcHeaders, req.Header)

	// Idempotency-Key forwarding (NENYA-165): only a provider that declares
	// the capability is handed the key, so a provider whose API has no
	// idempotency concept never receives an unexpected header. The key is
	// bound to this body, so a re-dispatch of a MODIFIED body (MCP iteration,
	// continuation, corrective retry) is re-keyed rather than handing the
	// provider a repeated key with a mismatched payload.
	injectIdempotencyKey(gw, providerName, srcHeaders, req.Header, body)

	// Every dispatch path shares this allowlist, so the session-header
	// sanitation runs here too (NENYA-143): an unusable value would make
	// http.Transport reject the request mid-retry-loop.
	sanitizeSessionHeaders(srcHeaders)
	// Forward only safe passthrough headers; never let client-supplied
	// headers leak internal routing tokens or override upstream auth.
	for _, h := range []string{
		"X-Request-Id", "X-Correlation-Id", "X-Trace-Id",
		"Traceparent", "Tracestate",
		// OpenCode Zen/Go requires a stable per-conversation session ID for
		// routing and prompt caching (see docs/CLIENT_OPENCODE.md). The
		// namespaced names (NENYA-143) and the parent relationship ride
		// along: ensureOpencodeSessionHeader put one coherent identity on
		// every name. The affinity families (Gateway Hardening II) — the
		// generic alias, Vercel/Fireworks spelling, and xAI's conv-id —
		// carry the same identity so server-side affinity engages on each
		// provider family.
		opencodeSessionHeader, opencodeSessionIDHeader,
		opencodeParentSessionHeader,
		legacySessionIDHeader, legacySessionAffinityHeader,
		xaiConvIDHeader,
	} {
		if v := srcHeaders.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	// NENYA-140: propagate the CURRENT trace context upstream (same trace,
	// this hop as parent) rather than the client's original header — the
	// gateway is a span on the trace, not a passthrough hop. When the
	// gateway rooted a FRESH trace (invalid/absent inbound traceparent),
	// the client's tracestate correlates with the discarded trace and is
	// dropped (W3C §4.2).
	if gw.Config.Governance.TracingEnabled() {
		if tp := tracing.OutgoingTraceparent(ctx); tp != "" {
			req.Header.Set("Traceparent", tp)
			if !tracing.ContinuedInbound(ctx) {
				req.Header.Del("Tracestate")
			}
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", gw.Config.Server.UserAgent)
	// Cache-affinity header convention (NENYA-158): a provider configured
	// with cache_affinity=header routes its prompt cache on the session id,
	// so the per-conversation identity rides the session header — the same
	// coherent identity the body convention injects into prompt_cache_key
	// (sessionIdentityFromHeaders already returned only usable values; the
	// prefix_cache gate matches the body channel). Both spellings are set —
	// "Session-Id" and the underscore form Codex traffic has been seen
	// using — as best-effort coverage of the convention.
	if gw.Config.PrefixCache.Enabled {
		if p, ok := gw.Providers[providerName]; ok && p != nil && p.CacheAffinity == "header" {
			if id, usable := sessionIdentityFromHeaders(srcHeaders); usable {
				req.Header.Set("Session-Id", id)
				req.Header.Set("Session_Id", id)
			}
		}
	}
	// Per-target header-value filtering (NENYA-201): runs last, on the
	// COMPLETE outbound set (client passthrough, session identity, beta
	// flags, tracing, and the injected auth), so a configured filter can
	// reach every header it names.
	applyProviderHeaderFilters(gw, providerName, req.Header)
	return req, body, nil
}

// handleNonStreamingResponse buffers the full upstream response and returns it as a complete JSON object.
// embeddedProviderFailure handles a provider error embedded in an HTTP-200
// body (Ollama-style error strings, OpenAI/Anthropic-style error objects):
// records the failure and reports a failover result instead of relaying the
// error as if it were a completion. A body carrying BOTH a populated error
// object and choices is treated as a failure envelope — the error wins.
// failed=false when the body carries no embedded error.
func (p *Proxy) embeddedProviderFailure(gw *gateway.NenyaGateway, target routing.UpstreamTarget, responseMap map[string]interface{}, cooldownDuration time.Duration) (streamResult, bool) {
	details, isErr := embeddedProviderError(responseMap)
	if !isErr {
		return streamResult{}, false
	}
	// Refusal taxonomy (f58d9c89): a plan/subscription/policy refusal
	// embedded in an HTTP-200 body is a credential/plan diagnosis — no
	// health charge; fail over without benching the target.
	if class := util.ClassifyRefusalText(details.Message); class != "" {
		gw.Metrics.RecordRefusalHealthSkip(target.Provider, target.Model, class)
		// Release the probe slot the dispatch consumed — skipping the
		// RecordFailure must not wedge a half-open circuit's probe budget
		// (round 2; an embedded refusal fires on EVERY dispatch).
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		gw.Logger.Warn("provider refusal embedded in HTTP-200 body, trying next target without charging health",
			"model", target.Model, "provider", target.Provider, "class", class)
		// The reason is carried (round 3) so the loop can fail over under
		// lenient sticky — the refusal is not a stream fault.
		return streamResult{Empty: true, FailoverReason: streamFailoverRefusal}, true
	}
	gw.AgentState.RecordFailure(target, cooldownDuration)
	gw.Logger.Warn("provider error embedded in HTTP-200 body, trying next target",
		"model", target.Model, "provider", target.Provider, "error_message", details.Message)
	return streamResult{Empty: true}, true
}

// countEmptyChoices records the NENYA-160 degradation signal when the buffered
// body carried no choices at all (an empty HTTP 200). Branch-free at the call
// site: handleNonStreamingResponse sits at the complexity lint's edge. Only
// OpenAI-format targets are counted: the upstream body here is the target's
// own wire shape, and an Anthropic Messages body (content/stop_reason, no
// "choices" key) is not empty — counting it would saturate the signal.
func countEmptyChoices(gw *gateway.NenyaGateway, target routing.UpstreamTarget, responseMap map[string]interface{}) {
	if target.Format == routing.FormatOpenAIResponses {
		// NENYA-337: the Responses body's empty signal is an output array
		// with no items (same always-on degradation signal, target's own
		// wire shape).
		if outputs, ok := responseMap["output"].([]interface{}); ok && len(outputs) > 0 {
			return
		}
		gw.Metrics.RecordEmptyResponse(target.Model, target.Provider, "buffered")
		return
	}
	if target.Format != "openai" {
		return
	}
	choices, ok := responseMap["choices"].([]interface{})
	if ok && len(choices) > 0 {
		return
	}
	gw.Metrics.RecordEmptyResponse(target.Model, target.Provider, "buffered")
}

// convertBufferedResponseForClient converts a buffered upstream response
// body into the client's wire shape: Responses targets go through the
// NENYA-337 converter first (composed with the Anthropic reverse converter
// for anthropic clients), and the pre-existing Anthropic translation branches
// follow. The DropReport of any applied conversion is surfaced via
// reportUnsendableContent (Warn + metric + the X-Nenya-Dropped-Content
// header). responseMap is returned unchanged when no conversion applies.
func (p *Proxy) convertBufferedResponseForClient(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, target routing.UpstreamTarget, sourceFormat string, responseMap map[string]interface{}) map[string]interface{} {
	if target.Format == routing.FormatOpenAIResponses && sourceFormat != routing.FormatOpenAIResponses {
		// NENYA-337: Responses body → chat completion; an anthropic client
		// composes the reverse converter (Responses → chat → Anthropic).
		report := adapter.NewDropReport()
		converted := adapter.GetResponsesAdapter().ConvertResponsesToOpenAIBodyReported(responseMap, report)
		if sourceFormat == "anthropic" {
			responseMap = adapter.GetAnthropicAdapter().ConvertOpenAIResponseToAnthropicBodyReported(converted, report)
		} else {
			responseMap = converted
		}
		p.reportUnsendableContent(gw, w, r, report)
		return responseMap
	}
	if sourceFormat == "anthropic" && target.Format != "anthropic" {
		a := adapter.GetAnthropicAdapter()
		report := adapter.NewDropReport()
		responseMap = a.ConvertOpenAIResponseToAnthropicBodyReported(responseMap, report)
		p.reportUnsendableContent(gw, w, r, report)
		return responseMap
	}
	if target.Format == "anthropic" && sourceFormat != "anthropic" {
		a := adapter.GetAnthropicAdapter()
		report := adapter.NewDropReport()
		// NENYA-489: with governance.thinking_roundtrip the conversion
		// carries signed thinking blocks on the thinking_blocks interop
		// field (the report then only records signatures that could NOT be
		// carried); the default path keeps the pre-roundtrip behavior.
		if gw.Config.Governance.ThinkingRoundtripEnabled() {
			responseMap = a.ConvertAnthropicToOpenAIBodyRoundtripped(responseMap, false, report)
		} else {
			responseMap = a.ConvertAnthropicToOpenAIBodyReported(responseMap, false, report)
		}
		p.reportUnsendableContent(gw, w, r, report)
	}
	return responseMap
}

func (p *Proxy) handleNonStreamingResponse(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, target routing.UpstreamTarget, agentName, sourceFormat string, action upstreamAction, cacheKey string, cooldownDuration time.Duration, egress bufferedEgressOpts) streamResult {
	defer action.Cancel()

	const maxNonStreamingResponseBytes = 10 * 1024 * 1024
	respBody, err := io.ReadAll(io.LimitReader(action.Resp.Body, maxNonStreamingResponseBytes))
	if err != nil {
		gw.Logger.Error("failed to read non-streaming response body", "err", err)
		_ = action.Resp.Body.Close()
		writeGatewayError(w, http.StatusBadGateway, ErrorTypeProvider, "Failed to read upstream response")
		// A body read error is a provider fault — unless the read failed
		// because the client went away (NENYA-42: connection-scoped, no state
		// writes). Either way the dispatch consumed a half-open probe slot, so
		// the cancel case releases it instead of charging a failure.
		if r.Context().Err() == nil {
			gw.AgentState.RecordFailure(target, cooldownDuration)
		} else {
			gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		}
		return streamResult{Terminal: true}
	}
	_ = action.Resp.Body.Close()
	// NENYA-153: the slow-call clock stops here, at the body read, so egress
	// screening, JSON encoding and the client write cannot inflate it.
	bodyReadAt := time.Now()

	if len(respBody) == 0 {
		gw.AgentState.RecordFailure(target, cooldownDuration)
		// NENYA-160: count it in the always-on degradation signal too.
		gw.Metrics.RecordEmptyResponse(target.Model, target.Provider, "buffered")
		gw.Logger.Warn("empty non-streaming response from upstream", "model", target.Model)
		return streamResult{Empty: true}
	}
	if len(respBody) >= maxNonStreamingResponseBytes {
		gw.Logger.Error("non-streaming response exceeded size limit", "model", target.Model)
		writeGatewayError(w, http.StatusBadGateway, ErrorTypeProvider, "Upstream response too large")
		// No breaker outcome for a size limit (not a provider fault), but the
		// dispatch consumed a half-open probe slot: release it.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		// Response already written: terminal, never fail over and append.
		return streamResult{Terminal: true}
	}

	var responseMap map[string]interface{}
	if err := json.Unmarshal(respBody, &responseMap); err != nil {
		// An unparseable 200 body is a failed upstream attempt like any
		// other: record it and fail over instead of terminating the request.
		gw.AgentState.RecordFailure(target, cooldownDuration)
		gw.Logger.Warn("failed to parse non-streaming JSON response, trying next target",
			"model", target.Model, "provider", target.Provider, "error_message", err.Error())
		return streamResult{Empty: true}
	}

	// A completion that terminated with a network-failure finish_reason is a
	// failed upstream attempt, not a successful response: record the failure
	// and let the retry loop try the next target instead of relaying it.
	if reason := terminalNetworkErrorReason(responseMap); reason != "" {
		gw.AgentState.RecordFailure(target, cooldownDuration)
		gw.Logger.Warn("non-streaming completion ended with network-error finish_reason, trying next target",
			"model", target.Model, "provider", target.Provider, "finish_reason", reason)
		return streamResult{Empty: true}
	}

	// Some providers return HTTP 200 with an error object in the body
	// (Ollama-style error strings, OpenAI/Anthropic-style error objects):
	// embeddedProviderFailure treats those as failed upstream attempts —
	// the error wins over a populated choices array.
	if result, failed := p.embeddedProviderFailure(gw, target, responseMap, cooldownDuration); failed {
		return result
	}

	// NENYA-337: a Responses body with status:"failed" is an upstream
	// failure inside a success envelope — same treatment as the branches
	// above: record the failure and let the retry loop try the next target
	// instead of converting it into a silent empty chat completion.
	if target.Format == routing.FormatOpenAIResponses {
		if status, _ := responseMap["status"].(string); status == "failed" {
			gw.AgentState.RecordFailure(target, cooldownDuration)
			gw.Logger.Warn("responses target reported a failed response, trying next target",
				"model", target.Model, "provider", target.Provider)
			return streamResult{Empty: true}
		}
	}

	// NENYA-160: an HTTP-200 body with no choices (and no embedded error,
	// handled above) is an empty response — count it as the degradation
	// signal without changing the forwarding behavior.
	countEmptyChoices(gw, target, responseMap)

	// NENYA-51: cache Gemini thought signatures from the OpenAI-format
	// response before any format conversion drops them. Covers the
	// non-stream path for OpenAI-format clients and the pre-conversion
	// window for Anthropic-source clients (handleNonStreamingResponse
	// bypasses the streaming transformer entirely). The view is scoped to
	// the caller's API-key identity (NENYA-189): upstream-issued tool-call
	// ids cached for one key must not be addressable by another key.
	cacheExtraContentFromResponse(egress.SigCache, responseMap)

	// NENYA-167: usage is committed at the first extraction point, before any
	// downstream step that can fail (format conversion, egress policies, the
	// client write). The upstream billed us for this reply, so a later failure
	// must not lose it. The map is still in the upstream's own wire shape here,
	// which is what recordNonStreamingUsage normalizes.
	//
	// Accepted gap (NENYA-193): the attempt-rejection branches above (an
	// unparseable 200 body, a network-error finish_reason, an embedded provider
	// error, a Responses status:"failed" body) return before this point, so a
	// dispatch that reported usage but is treated as a failed attempt records
	// nothing here — it is re-dispatched, and the retry's own dispatch is what
	// gets recorded.
	if usage, ok := stream.UsageMapFromChunk(responseMap); ok {
		recordNonStreamingUsage(r.Context(), gw, target, agentName, stream.ResponseModelOf(responseMap), usage)
	}

	responseMap = p.convertBufferedResponseForClient(gw, w, r, target, sourceFormat, responseMap)

	// ExfilGuard + canary tripwire (Phases 050/060): egress policies on
	// the buffered body before headers are committed. Both may terminate
	// the response with a structured error (terminal: no failover).
	if done := p.applyBufferedEgressPolicies(gw, w, r, target, agentName, responseMap, egress); done {
		// A policy block is not a provider failure: record no outcome, but
		// release the probe slot the dispatch consumed.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return streamResult{Terminal: true}
	}

	extractQuotaUnlessBYOK(gw, r.Context(), target, action.Resp.Header)

	routing.CopyHeaders(action.Resp.Header, w.Header())
	w.WriteHeader(action.Resp.StatusCode)
	if err := json.NewEncoder(w).Encode(responseMap); err != nil {
		// The client never received the body: no breaker outcome, and release
		// the probe slot the dispatch consumed (the streaming path treats a
		// client write failure the same way).
		gw.Logger.Debug("non-streaming response write failed", "err", err)
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return streamResult{}
	}

	// NENYA-153: the served call reports its breaker outcome — a slow one is
	// charged as a failure, a fast one as a success. The success is not
	// cosmetic: without it a half-open circuit would burn its probe slots on
	// buffered requests and never close, since for some callers every request
	// is buffered.
	recordBufferedOutcome(gw, target, agentName, action.DispatchAt, bodyReadAt, cooldownDuration)
	return streamResult{}
}
