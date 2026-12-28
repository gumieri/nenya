package infra

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nenya/internal/util"
	"github.com/nenya/internal/version"
)

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

type Metrics struct {
	startTime time.Time

	// modelGuard bounds caller-controlled model label values (NENYA-144);
	// built lazily so the zero value stays usable.
	modelGuard   *ModelLabelGuard
	modelGuardFn sync.Once
	// labelViolations counts collapsed model labels by kind
	// (nenya_model_label_violations_total).
	labelViolations sync.Map

	tokens sync.Map
	// exchange counts exchanged-credential operations by operation and
	// outcome (issue d2e00e40, review round 1 m5).
	exchange  sync.Map
	reqTotal  sync.Map
	errTotal  sync.Map
	httpTotal sync.Map
	httpDur   sync.Map

	redactions  atomic.Uint64
	compactions atomic.Uint64
	// pseudonymTermsPatched/Restored count the reversible pseudonymizer's
	// accounting (NENYA-357): declared-term substitutions on request text
	// and pseudonym restorations on response text.
	pseudonymTermsPatched atomic.Uint64
	pseudonymRestored     atomic.Uint64
	// cloakStems counts C050 identifier-stem cloak substitutions applied
	// to request text.
	cloakStems atomic.Uint64
	// cloakInflation histograms the per-request token delta the cloak
	// requests carry (dispatched estimate minus pre-chain estimate).
	cloakInflation sync.Map
	// tfidfRescues counts content blocks rescued by the advisory TF-IDF
	// rerank judgment (strengthen-only keeps).
	tfidfRescues atomic.Uint64
	// spotlightTiers counts history tool messages per resolved envelope
	// tier and source kind (risk-tiered mode only).
	spotlightTiers sync.Map
	// judgmentCascades counts System One low-confidence cascade events
	// (answer below escalate_below_confidence -> next chain target) by
	// judgment name.
	judgmentCascades sync.Map
	// costByWindow records per-model request cost in microUSD split by
	// pricing window (peak|offpeak) — the operator-side explainability for
	// time-of-day rate cards.
	costByWindow sync.Map
	// modelSubstitutions counts upstream responses whose reported model
	// differs from the routed model (NENYA-173).
	modelSubstitutions sync.Map
	// headerValuesFiltered counts header values stripped by per-provider
	// header_filters at dispatch (NENYA-201).
	headerValuesFiltered sync.Map
	// cachedInputTokens records cache-hit input tokens by model and
	// pricing window.
	cachedInputByWindow sync.Map
	// injectionDetections counts deterministic prompt-injection detections
	// by action (sanitize|reject) and pattern category.
	injectionDetections sync.Map
	// spotlighted counts untrusted-content markings applied by source
	// (tool-history, mcp:<server>, tool-description, memory:<server>).
	spotlighted sync.Map
	// injectionEscalations counts tier-2 injection classifier verdicts
	// (injection|benign|error).
	injectionEscalations sync.Map
	// injectionEscalationDur holds tier-2 classifier call durations by
	// verdict.
	injectionEscalationDur sync.Map
	// judgmentsTotal counts advisory typed-judgment outcomes by judgment
	// name, verdict, and engine provider.
	judgmentsTotal sync.Map
	// judgmentDur holds advisory judgment call durations by judgment name.
	judgmentDur sync.Map
	// summaryGateFallbacks counts summary-fidelity gate fallbacks by
	// action (log|strict|error: strict = summary replaced by truncation,
	// log/error = summary kept fail-open).
	summaryGateFallbacks sync.Map
	// summaryValidation counts engine-summary validation outcomes by site
	// and outcome (valid | valid_retry | invalid_retry | invalid_terminal;
	// 06d4cf8a).
	summaryValidation sync.Map
	// mcpStaleServes counts injections that served a stale MCP server's
	// last-known catalog (transport dead, catalog retained — c255b375).
	mcpStaleServes sync.Map
	// skillBlocksEnveloped counts skill-shaped instruction blocks enveloped
	// as untrusted by the skill interceptor (901e40cb).
	skillBlocksEnveloped sync.Map
	// requestCompression counts request-body decompression outcomes by
	// encoding (f52630ed).
	requestCompression sync.Map
	// mediaBudgetRecoveries counts provider media-limit rejections that
	// reached the recovery ladder, by agent/provider/model (4b16e663).
	mediaBudgetRecoveries sync.Map
	// invalidImagesRejected counts inlined images refused at admission by
	// magic-byte validation (4b16e663) — single closed series.
	invalidImagesRejected sync.Map
	// refusalHealthSkips counts upstream refusals diagnosed by the
	// health-charging taxonomy (f58d9c89) — cooldown/breaker NOT charged.
	refusalHealthSkips sync.Map
	// identityDisclosures counts identity-in-prompt hygiene detections by
	// configured action (aff26600).
	identityDisclosures sync.Map
	// exfilDetections counts egress-guard URL violations by reason and
	// configured action.
	exfilDetections sync.Map
	// toolEgressEvents counts tool-egress policy firings by action
	// (log|strip|block) — NENYA-353.
	toolEgressEvents sync.Map
	// toolEgressStripped counts networked tool declarations removed from
	// dispatches by the strip action.
	toolEgressStripped atomic.Uint64
	// invisibleTextEvents counts invisible-text guard firings by action
	// (log|strip) — NENYA-351.
	invisibleTextEvents sync.Map
	// invisibleTextChars counts invisible characters removed (strip) or
	// detected (log) in model output.
	invisibleTextChars atomic.Uint64
	// redactionAuditEvents counts redaction-audit outcomes (label map:
	// written|failed) — NENYA-362.
	redactionAuditEvents sync.Map
	// dispatchVerifyEvents counts dispatch-verification matches by
	// action (log|redact|block) — NENYA-363.
	dispatchVerifyEvents sync.Map
	// pipelinePreviewEvents counts pipeline preview outcomes
	// (ok|denied|error) — NENYA-364.
	pipelinePreviewEvents sync.Map
	// framePolicyEvents counts request-frame policy verdicts
	// (mode×result) — NENYA-365.
	framePolicyEvents sync.Map
	// packageAdvisoryEvents counts advised package sightings by
	// ecosystem — NENYA-366.
	packageAdvisoryEvents sync.Map
	// exfilEvents counts canary tripwire detections by egress channel.
	exfilEvents sync.Map
	// canaryAcknowledgments counts model-output acknowledgment cues
	// (vocabulary mention without the full token) by egress channel —
	// the heuristic noise signal for marker-wording tuning (NENYA-453).
	canaryAcknowledgments sync.Map
	// injectionMarkerEcho counts model outputs reproducing the gateway
	// injection-sanitization placeholder, by egress channel — the
	// narration signal feeding the attribution log (NENYA-460).
	injectionMarkerEcho sync.Map
	panics              atomic.Uint64
	windowApplied       sync.Map
	interceptions       sync.Map
	tokensSaved         sync.Map
	// decisions counts System One decision requests by model and provider.
	decisions sync.Map

	rlRejected         sync.Map
	peakRouting        sync.Map
	cooldowns          sync.Map
	accountCooldowns   sync.Map
	exhausted          sync.Map
	streamBlocked      sync.Map
	streamStalled      sync.Map
	emptyStreams       sync.Map
	streamContinuation sync.Map
	clientStalled      sync.Map
	streamEarlyErrors  sync.Map
	streamBootstrap    sync.Map
	bootstrapHold      sync.Map

	concurrencyWait     sync.Map
	concurrencyRejected sync.Map
	concurrencyLimited  sync.Map
	concurrencyInflight sync.Map
	// schemaBudgetRejections counts client-supplied schemas refused by the
	// untrusted-schema input budget, by exceeded dimension
	// (nenya_schema_budget_rejections_total).
	schemaBudgetRejections sync.Map

	// unsendableContent counts format translations that reported unsendable
	// content (blocks a target shape cannot represent), by kind
	// (nenya_unsendable_content_total).
	unsendableContent sync.Map

	// harnessEnvelopes counts client-harness scaffolding surfaces excluded
	// from the injection action/escalation, by kind
	// (nenya_harness_envelopes_total).
	harnessEnvelopes sync.Map

	// duplicateParams counts conflicting duplicate parameters resolved by the
	// request normalizer, by logical parameter
	// (nenya_duplicate_params_total).
	duplicateParams sync.Map

	// unknownRequestFields counts request fields no format path consumes, by
	// resolved format (nenya_unknown_request_fields_total).
	unknownRequestFields sync.Map

	// autoCacheBreakpoints counts opt-in automatic cache-anchoring outcomes,
	// including the stand-downs, by outcome
	// (nenya_auto_cache_breakpoints_total).
	autoCacheBreakpoints sync.Map

	// visionDrops counts image blocks dropped because the routed model or
	// format cannot carry them (nenya_vision_content_dropped_total,
	// NENYA-149), by site and reason.
	visionDrops sync.Map

	// emptyResponses counts HTTP-200 upstream responses that carried no
	// content (nenya_empty_responses_total, NENYA-160), by kind.
	emptyResponses sync.Map

	// mcpServerStatus counts MCP discovery outcomes per server (plus the
	// per-request stale mark, c255b375)
	// (nenya_mcp_server_status_total, NENYA-152).
	mcpServerStatus sync.Map

	// mcpToolDigestMismatches counts tool-definition digest mismatches
	// per server and action (nenya_mcp_tool_digest_mismatch_total,
	// NENYA-487).
	mcpToolDigestMismatches sync.Map

	// streamToolArgsOverflow counts pending tool-call argument buffer
	// bound breaches (dropped identities) on the stream reassembly path,
	// by bound (nenya_stream_tool_args_overflow_total, NENYA-498).
	streamToolArgsOverflow sync.Map

	// mcpToolSearch counts MCP relevance-based tool-selection outcomes by
	// outcome (nenya_mcp_tool_search_total, NENYA-162).
	mcpToolSearch sync.Map

	// reloadRejected counts configuration reloads refused before the swap,
	// by reason (nenya_reload_rejected_total, NENYA-166).
	reloadRejected sync.Map

	// reloadSkipped counts configuration reloads skipped because the freshly
	// loaded policy hashed identical to the serving one (8c5722d1 item 5).
	reloadSkipped sync.Map

	// byokRequests counts NARROWED BYOK requests by provider: recorded when
	// the caller's credential is applied to a target list (pre-dispatch, once
	// per distinct provider), so a later-skipped target still counts
	// (nenya_byok_requests_total, NENYA-195/208).
	byokRequests sync.Map

	// paramCoercions counts parameters rewritten to the target's declared
	// integer type, by parameter and client format
	// (nenya_param_coercions_total).
	paramCoercions sync.Map

	upstreamLatency    sync.Map
	ttft               sync.Map
	tpot               sync.Map
	slowCalls          sync.Map
	gatewayProcess     sync.Map
	ollamaBytes        atomic.Uint64
	drainUnpairedExits atomic.Uint64
	modelDiscovery     sync.Map
	// nonChatDropped counts models excluded from the chat catalog by the
	// non_chat_models classification (nenya_non_chat_models_dropped_total).
	nonChatDropped sync.Map
	retryTotal     sync.Map
	inflightReqs   sync.Map

	// Stream interruption metrics
	streamInterrupts      sync.Map
	toolAssemblyConflicts sync.Map

	// MCP metrics
	mcpToolCallsTotal       sync.Map
	mcpUnavailableTotal     sync.Map
	mcpCredentialRejections sync.Map
	mcpToolCallDuration     sync.Map
	mcpAutoSearchTotal      sync.Map
	mcpAutoSaveTotal        sync.Map
	mcpLoopIterations       sync.Map
	mcpLoopDuration         sync.Map
	mcpServerReady          sync.Map

	// Auth metrics
	authSuccess sync.Map
	authFailure sync.Map
	authDenials sync.Map
	// authMu guards the auth label maps against the redaction toggle:
	// record paths hold RLock across label-resolution + entry creation so
	// a concurrent SetAuthLabelRedaction wipe can never leave a real
	// key-name entry behind (NENYA-131 review).
	authMu sync.RWMutex
	// redactAuthLabels drops API key names from auth metric label values
	// (replaced by a constant "redacted") so an unauthenticated /metrics
	// scrape cannot enumerate key names (NENYA-131). Off by default.
	redactAuthLabels atomic.Bool

	// Backoff metrics
	backoffIncrements sync.Map

	// Cache metrics
	cacheHit  sync.Map
	cacheMiss sync.Map

	// Prefix-cache token accounting metrics
	cacheReadTokens     sync.Map
	cacheCreationTokens sync.Map
	cacheMissTokens     sync.Map

	// Embedding generation metrics
	embeddingDuration sync.Map
	embeddingErrors   sync.Map

	// Semantic cache metrics
	semanticCacheEntries atomic.Int64

	// Secure memory metrics
	secureMemInitFailures atomic.Uint64
	secureMemSealFailures atomic.Uint64

	overflowGuardTriggers sync.Map
	cbStateTransitions    sync.Map
	mcpActiveGoroutines   atomic.Int64

	// Context-limit and summarization retry metrics
	contextLimitErrors    sync.Map
	summarizationRetries  sync.Map
	summarizationDuration sync.Map

	// Parameter-compat metrics (NENYA-32)
	paramRejectStrips  sync.Map
	paramRejectRetries sync.Map
	vendorCarves       sync.Map

	// Error kind metrics
	errorKinds sync.Map

	// Circuit breaker failure/success metrics
	cbFailures  sync.Map
	cbSuccesses sync.Map

	// Interceptor metrics
	interceptorDuration sync.Map
	interceptorApplied  sync.Map
	interceptorErrors   sync.Map

	// Adapter conversion metrics
	adapterConversions sync.Map

	// Ollama enrichment metrics
	ollamaEnrichmentTotal    sync.Map
	ollamaEnrichmentDuration sync.Map

	// Multi-account provider selection metrics
	accountSelection sync.Map

	// Billing metrics
	billingSpend               sync.Map
	billingExhausted           sync.Map
	billingUtilization         sync.Map
	billingQuotaFetch          sync.Map
	billingQuotaFetchErrors    sync.Map
	billingCostLimitRejected   sync.Map
	billingBudgetLimitRejected sync.Map

	sessionPinChanges sync.Map

	RateLimits    func() map[string]*RateLimitSnapshot
	Cooldowns     func() (active int)
	CBStates      func() map[string]string
	SessionActive func() (active int)
}

type RateLimitSnapshot struct {
	RPM float64
	TPM float64
}

// HTTPDurationBuckets is the shared latency histogram bucket set (in
// seconds) used by all duration histograms in this package.
var HTTPDurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// TTFTDurationBuckets resolves the first-token range (NENYA-178): a first token
// arrives in tens to hundreds of milliseconds, well below the 50ms floor of
// HTTPDurationBuckets, so the shared set cannot show a fast target's improvement.
var TTFTDurationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// TPOTDurationBuckets resolves the decode-time-per-output-token range
// (NENYA-492): per-token decode is typically well under a second on healthy
// models; slow tails still need headroom. Quarter-millisecond buckets keep
// sub-millisecond TPOT distinguishable at the fast end (local/fast engines).
var TPOTDurationBuckets = []float64{0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type labeledEntry struct {
	labels map[string]string
	value  atomic.Uint64
}

type histogram struct {
	labels  map[string]string
	buckets []float64
	counts  []atomic.Uint64
	sumNS   atomic.Uint64
	count   atomic.Uint64
}

func NewMetrics() *Metrics {
	return &Metrics{
		startTime: time.Now(),
	}
}

// cloneLabels returns a deep copy of labels with freshly allocated keys and
// values. Metric label maps are retained for the process lifetime, and label
// values (model/agent/provider names) often originate from parsed request
// bodies whose backing arrays can alias large payload buffers; storing them
// verbatim pins those payloads in memory (buffer-pinning leak class,
// NENYA-198). All metric-label retention paths in this package — metric
// entries, histograms, and the usage/cost/latency/calibration maps — MUST
// route through this helper (or strings.Clone). Other caches in this package
// (response cache, embed index, thought-signature cache, concurrency slots)
// also retain caller-supplied key strings without cloning — never feed them
// raw request-buffer strings. Returns
// nil when labels is empty (matching the nil-labels histogram call sites).
func cloneLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[strings.Clone(k)] = strings.Clone(v)
	}
	return out
}

// getOrCreateEntry returns the counter entry for labels, creating it (with
// cloned labels) on first use. The happy path is a plain Load: the labelKey
// concatenation is unavoidable per record under the current design, but the
// cloneLabels copy is insert-only, so the hot path stops allocating label
// clones once metric cardinality has warmed.
func getOrCreateEntry(mmap *sync.Map, labels map[string]string) *labeledEntry {
	key := labelKey(labels)
	if v, ok := mmap.Load(key); ok {
		return v.(*labeledEntry)
	}
	v, _ := mmap.LoadOrStore(key, &labeledEntry{labels: cloneLabels(labels)})
	return v.(*labeledEntry)
}

// getOrCreateHist returns the histogram for labels, creating it (with cloned
// labels) on first use; see getOrCreateEntry for the fast-path rationale.
func getOrCreateHist(mmap *sync.Map, labels map[string]string, buckets []float64) *histogram {
	key := labelKey(labels)
	if v, ok := mmap.Load(key); ok {
		return v.(*histogram)
	}
	h := &histogram{labels: cloneLabels(labels), buckets: buckets, counts: make([]atomic.Uint64, len(buckets))}
	v, _ := mmap.LoadOrStore(key, h)
	return v.(*histogram)
}

func (h *histogram) Observe(seconds float64) {
	for i, bkt := range h.buckets {
		if seconds <= bkt {
			h.counts[i].Add(1)
		}
	}
	h.sumNS.Add(uint64(seconds * 1e9))
	h.count.Add(1)
}

// labelKey converts a map of labels to a comma-separated string
// sorted by key for consistent hashing.
// Example: map[string]string{"a":"1", "b":"2"} -> "a=1,b=2"
//
// The encoding is ambiguous: a value containing ",k=v" can collide with a
// different label set (e.g. {"a":"1,b=2"} and {"a":"1","b":"2"} produce the
// same key). This is kept safe by construction: label keys are code-owned,
// and a collision further requires a value long enough to embed a full
// ",k=v"-shaped pair, which the bounded values in this package — config- or
// resolution-validated model/agent/provider names, plus normalized URL paths
// — do not reach. Never use free-form strings as label keys.
func labelKey(labels map[string]string) string {
	pairs := make([]string, 0, len(labels))
	for k, v := range labels {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

// labelStr formats labels for Prometheus output with proper escaping.
// Example: map[string]string{"job":"api-server"} -> {job="api-server"}
// Special characters are escaped: \ -> \\, " -> \", newline -> \n
func labelStr(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(labels))
	for k, v := range labels {
		escaped := labelEscaper.Replace(v)
		pairs = append(pairs, k+"=\""+escaped+"\"")
	}
	sort.Strings(pairs)
	return "{" + strings.Join(pairs, ", ") + "}"
}

// RecordTokens adds count tokens to the per-direction/per-model counter.
// Non-positive counts are ignored (mirrors RecordTokensSaved). Label values
// are cloned before retention (NENYA-198). Nil-safe.
func (m *Metrics) RecordTokens(direction, model, agent, provider string, count int) {
	if m == nil || count <= 0 {
		return
	}
	e := getOrCreateEntry(&m.tokens, map[string]string{
		"direction": direction, "model": m.ModelLabel(model), "agent": agent, "provider": provider,
	})
	e.value.Add(uint64(count))
}

// RecordExchange counts exchanged-credential operations (issue d2e00e40,
// review round 1 m5): operation is closed {initial_exchange, refresh};
// outcome is closed {success, refused_source, exchange_failed,
// retryable_failure, request_scoped_drop}. Exchange faults are
// identity-level and never touch provider health/cooldown/breaker state.
// Metrics count ATTEMPTS, not effects (review round 2, MINOR-4): a
// detached dropEntry/retryRefresh no-op still records the attempt's
// outcome. Nil-safe.
func (m *Metrics) RecordExchange(operation, outcome string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.exchange, map[string]string{"operation": operation, "outcome": outcome})
	e.value.Add(1)
}

// ModelLabel maps a caller-controlled model string to a bounded label value
// (NENYA-144): plausible ids pass through (up to the distinct-series budget),
// everything else collapses to a sentinel so hostile model names cannot
// explode Prometheus label cardinality. Violations are counted in
// nenya_model_label_violations_total{kind}. Nil-safe.
func (m *Metrics) ModelLabel(model string) string {
	if model == "" {
		return UnknownModelLabel
	}
	if m == nil {
		return model
	}
	m.modelGuardFn.Do(func() { m.modelGuard = NewModelLabelGuard(DefaultMaxModelSeries) })
	out := m.modelGuard.Label(model)
	switch {
	case out.Invalid:
		e := getOrCreateEntry(&m.labelViolations, map[string]string{"kind": "invalid"})
		e.value.Add(1)
	case out.Overflow:
		e := getOrCreateEntry(&m.labelViolations, map[string]string{"kind": "overflow"})
		e.value.Add(1)
	}
	return out.Label
}

// RecordTokensSaved records n tokens removed from a request payload by a
// pipeline stage (e.g. "trim", "window", "bouncer"). Counts of zero or
// less are ignored. Nil-safe.
func (m *Metrics) RecordTokensSaved(source string, n int) {
	if m == nil || n <= 0 {
		return
	}
	e := getOrCreateEntry(&m.tokensSaved, map[string]string{"source": source})
	e.value.Add(uint64(n))
}

func (m *Metrics) RecordUpstreamRequest(model, agent, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.reqTotal, map[string]string{
		"model": m.ModelLabel(model), "agent": agent, "provider": provider,
	})
	e.value.Add(1)
}

// RecordDecision records a System One decision request (TypeSafe Jev) by model
// and provider. Nil-safe.
func (m *Metrics) RecordDecision(model, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.decisions, map[string]string{
		"model": m.ModelLabel(model), "provider": provider,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordUpstreamError(model, agent, provider string, statusCode int) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.errTotal, map[string]string{
		"model": m.ModelLabel(model), "agent": agent, "provider": provider, "code": strconv.Itoa(statusCode),
	})
	e.value.Add(1)
}

func (m *Metrics) RecordHTTPRequest(method, path string, status int, duration time.Duration) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.httpTotal, map[string]string{
		"method": method, "path": path, "status": strconv.Itoa(status),
	})
	e.value.Add(1)

	h := getOrCreateHist(&m.httpDur, map[string]string{"method": method, "path": path}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

// RecordInjectionDetection records n deterministic prompt-injection
// detections for the given action (sanitize|reject) and pattern category. Two
// pseudo-categories carry verdicts that are not a tier-1 action: "escalated"
// (a tier-2 full-benign clear) and "harness" (a client-harness scaffolding
// surface excluded from the action, NENYA-186); both pair with action
// "cleared". Nil-safe; non-positive n is ignored.
func (m *Metrics) RecordInjectionDetection(action, category string, n int) {
	if m == nil || n <= 0 {
		return
	}
	e := getOrCreateEntry(&m.injectionDetections, map[string]string{"action": action, "category": category})
	e.value.Add(uint64(n))
}

// writeHandlerPanics emits the recovered-panics counter.
func (m *Metrics) writeHandlerPanics(w io.Writer) {
	m.writeCounterAtomic(w, "nenya_panics_total",
		"Total recovered panics in the request handler.", m.panics.Load())
}

// writeInjectionMetrics emits the injection detection and tier-2
// escalation families.
func (m *Metrics) writeInjectionMetrics(w io.Writer) {
	m.writeCounterMap(w, "nenya_injection_detections_total",
		"Deterministic prompt-injection detections by action and pattern category (escalated and harness are pseudo-categories: tier-2 full-benign clears, and client-harness scaffolding excluded from the action).", &m.injectionDetections)
	m.writeInjectionEscalations(w)
}

// writeInjectionEscalations emits the tier-2 classifier counter and
// duration families.
func (m *Metrics) writeInjectionEscalations(w io.Writer) {
	m.writeCounterMap(w, "nenya_injection_escalations_total",
		"Tier-2 injection classifier outcomes: injection, benign, error, inconclusive (truncated-excerpt benign).", &m.injectionEscalations)
	m.writeHistogramMap(w, "nenya_injection_escalation_duration_seconds",
		"Tier-2 injection classifier call duration in seconds.", &m.injectionEscalationDur)
}

// RecordInjectionEscalation records a tier-2 classifier outcome
// (injection, benign, or error) and its call duration. Nil-safe.
func (m *Metrics) RecordInjectionEscalation(verdict string, d time.Duration) {
	if m == nil || verdict == "" {
		return
	}
	e := getOrCreateEntry(&m.injectionEscalations, map[string]string{"verdict": verdict})
	e.value.Add(1)
	h := getOrCreateHist(&m.injectionEscalationDur, map[string]string{"verdict": verdict}, HTTPDurationBuckets)
	h.Observe(d.Seconds())
}

// RecordJudgment records an advisory typed-judgment outcome and its
// call duration. verdict "error" marks an operational failure (the
// caller fell back to its deterministic decision). Nil-safe.
func (m *Metrics) RecordJudgment(judgment, verdict, engine string, d time.Duration) {
	if m == nil || judgment == "" {
		return
	}
	if verdict == "" {
		verdict = "error"
	}
	e := getOrCreateEntry(&m.judgmentsTotal, map[string]string{
		"judgment": judgment, "verdict": verdict, "engine": engine,
	})
	e.value.Add(1)
	h := getOrCreateHist(&m.judgmentDur, map[string]string{"judgment": judgment}, HTTPDurationBuckets)
	h.Observe(d.Seconds())
}

// writeJudgments emits the advisory typed-judgment counter, duration,
// and summary-gate fallback families.
func (m *Metrics) writeJudgments(w io.Writer) {
	m.writeCounterMap(w, "nenya_judgments_total",
		"Advisory typed-judgment outcomes by judgment, verdict, and engine provider (error = operational failure; the caller applied its deterministic verdict).", &m.judgmentsTotal)
	m.writeHistogramMap(w, "nenya_judgment_duration_seconds",
		"Advisory judgment engine-chain call duration in seconds.", &m.judgmentDur)
	m.writeCounterMap(w, "nenya_summary_gate_fallbacks_total",
		"Summary-fidelity gate fallbacks by action (strict = summary replaced by truncation; log/error = summary kept fail-open).", &m.summaryGateFallbacks)
	m.writeCounterMap(w, "nenya_summary_validation_total",
		"Engine-summary validation outcomes by site and outcome (valid | valid_retry | invalid_retry | invalid_terminal; invalid_terminal = the call site failed closed).", &m.summaryValidation)
	m.writeCounterMap(w, "nenya_mcp_stale_catalog_serves_total",
		"Injections that served a stale MCP server's last-known catalog (transport dead, catalog retained; the next tool call lazily reconnects).", &m.mcpStaleServes)
	m.writeCounterMap(w, "nenya_skill_blocks_enveloped_total",
		"Skill-shaped instruction blocks enveloped as untrusted data by the skill interceptor (901e40cb).", &m.skillBlocksEnveloped)
	m.writeCounterMap(w, "nenya_request_compression_total",
		"Request-body decompression outcomes by encoding and outcome (decoded | bomb_rejected | budget_rejected | corrupt | unsupported; f52630ed).", &m.requestCompression)
	m.writeCounterMap(w, "nenya_media_budget_recoveries_total",
		"Provider media-limit rejections that reached the recovery ladder, by agent/provider/model (4b16e663).", &m.mediaBudgetRecoveries)
	m.writeCounterMap(w, "nenya_invalid_images_total",
		"Inlined images refused at admission by magic-byte validation (4b16e663).", &m.invalidImagesRejected)
	m.writeCounterMap(w, "nenya_refusal_health_skips_total",
		"Upstream refusals diagnosed by the health-charging taxonomy — cooldown/breaker NOT charged (f58d9c89).", &m.refusalHealthSkips)
	m.writeCounterMap(w, "nenya_identity_disclosures_total",
		"Session-identity disclosures detected on output surfaces or engine summaries, by action (log | strip | summary) (aff26600).", &m.identityDisclosures)
}

// RecordSummaryGateFallback records a summary-fidelity gate outcome
// that did not accept the summary as-is: strict (replaced by
// truncation), log (kept with warning), or error (operational
// failure, kept). Nil-safe.
func (m *Metrics) RecordSummaryGateFallback(action string) {
	if m == nil || action == "" {
		return
	}
	e := getOrCreateEntry(&m.summaryGateFallbacks, map[string]string{"action": action})
	e.value.Add(1)
}

// RecordSummaryValidation records one engine-summary validation outcome
// (06d4cf8a): valid (first attempt accepted), valid_retry (accepted after a
// failed attempt), invalid_retry (a failed attempt that will be retried), or
// invalid_terminal (all attempts invalid — the call site fails closed).
// Site is the closed set bouncer | window | context_limit. Nil-safe.
func (m *Metrics) RecordSummaryValidation(site, outcome string) {
	if m == nil || site == "" || outcome == "" {
		return
	}
	e := getOrCreateEntry(&m.summaryValidation, map[string]string{"site": site, "outcome": outcome})
	e.value.Add(1)
}

// writeRedactions emits the Tier-0 redaction counter.
func (m *Metrics) writeRedactions(w io.Writer) {
	m.writeCounterAtomic(w, "nenya_pipeline_redactions_total",
		"Total secret redactions applied by the Tier-0 filter.", m.redactions.Load())
}

// RecordPseudonymTermsPatched records n declared-term substitutions the
// pseudonym interceptor applied to request text (NENYA-357). Nil-safe;
// non-positive n is ignored.
func (m *Metrics) RecordPseudonymTermsPatched(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.pseudonymTermsPatched.Add(uint64(n))
}

// RecordPseudonymRestored records n pseudonym restorations applied to
// response text (NENYA-357). Nil-safe; non-positive n is ignored.
func (m *Metrics) RecordPseudonymRestored(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.pseudonymRestored.Add(uint64(n))
}

// CloakTokenInflationBuckets bound the observed per-request token delta
// the C050 cloak introduced (dispatched estimate minus pre-chain
// estimate, NENYA-157's two measures). The negative tail is real: on
// requests where trim/window saved more than the cloak inflated, the
// net delta lands below zero — the histogram reports the whole-chain
// delta honestly rather than the cloak's isolated share.
var CloakTokenInflationBuckets = []float64{-2000, -1000, -500, -200, -50, 0, 50, 100, 200, 500, 1000, 2500, 5000, 10000}

// RecordCloakStems records n identifier-stem cloak substitutions applied
// to request text (NENYA-360). Nil-safe; non-positive n is ignored.
func (m *Metrics) RecordCloakStems(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.cloakStems.Add(uint64(n))
}

// ObserveCloakTokenInflation observes the per-request token delta between
// the dispatched estimate and the pre-chain estimate on requests where
// stems were cloaked (NENYA-360; the estimates are NENYA-157's composed
// measure). Labels mirror the TTFT histogram. Nil-safe.
func (m *Metrics) ObserveCloakTokenInflation(agent, model, provider string, deltaTokens int) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.cloakInflation, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	}, CloakTokenInflationBuckets)
	h.Observe(float64(deltaTokens))
}

// writePseudonym emits the pseudonymizer counter family (NENYA-357) and
// the C050 cloak series (NENYA-360).
func (m *Metrics) writePseudonym(w io.Writer) {
	m.writeCounterAtomic(w, "nenya_pseudonym_terms_patched_total",
		"Declared-term substitutions applied to request text by the pseudonymizer.", m.pseudonymTermsPatched.Load())
	m.writeCounterAtomic(w, "nenya_pseudonym_restored_total",
		"Pseudonyms restored to declared terms on response text.", m.pseudonymRestored.Load())
	m.writeCounterAtomic(w, "nenya_cloak_stems_total",
		"Identifier-stem cloak substitutions applied to Go code surfaces (NENYA-360).", m.cloakStems.Load())
	m.writeHistogramMap(w, "nenya_cloak_token_inflation",
		"Per-request token delta (dispatched minus pre-chain estimate) on requests where Go identifier stems were cloaked (NENYA-360).", &m.cloakInflation)
}

// writeExfilEvents emits the canary tripwire counter.
func (m *Metrics) writeExfilEvents(w io.Writer) {
	m.writeCounterMap(w, "nenya_exfil_events_total",
		"Canary tripwire detections by egress channel.", &m.exfilEvents)
}

// writeCanaryAcknowledgments emits the acknowledgment noise counter.
func (m *Metrics) writeCanaryAcknowledgments(w io.Writer) {
	m.writeCounterMap(w, "nenya_canary_acknowledgments_total",
		"Model-output acknowledgment cues (canary-vocabulary mention without the full token) while the canary is armed, by egress channel. Heuristic noise signal for marker-wording tuning - informational only, never an action (NENYA-453).", &m.canaryAcknowledgments)
}

// writeInjectionMarkerEchoes emits the sanitize-marker narration counter.
func (m *Metrics) writeInjectionMarkerEchoes(w io.Writer) {
	m.writeCounterMap(w, "nenya_injection_marker_echo_total",
		"Model outputs reproducing the gateway injection-sanitization placeholder, by egress channel. Narration signal feeding the attribution log - informational only, never an action (NENYA-460).", &m.injectionMarkerEcho)
}

// writeCanaryCounters emits the canary tripwire counter pair: detections
// (the sensitivity signal) and acknowledgments (the noise signal).
func (m *Metrics) writeCanaryCounters(w io.Writer) {
	m.writeExfilEvents(w)
	m.writeCanaryAcknowledgments(w)
}

// RecordExfilEvent records a canary tripwire detection on the given
// egress channel (stream, tool_args, buffered). Nil-safe.
func (m *Metrics) RecordExfilEvent(channel string) {
	if m == nil || channel == "" {
		return
	}
	e := getOrCreateEntry(&m.exfilEvents, map[string]string{"channel": channel})
	e.value.Add(1)
}

// RecordCanaryAcknowledgment records one model-output acknowledgment
// cue (canary-vocabulary mention without the full token) on the given
// egress channel. Callers latch per request; the counter is a heuristic
// noise signal for marker-wording tuning — informational only, never an
// action (NENYA-453). Nil-safe.
func (m *Metrics) RecordCanaryAcknowledgment(channel string) {
	if m == nil || channel == "" {
		return
	}
	e := getOrCreateEntry(&m.canaryAcknowledgments, map[string]string{"channel": channel})
	e.value.Add(1)
}

// RecordInjectionMarkerEcho records one model-output reproduction of
// the gateway injection-sanitization placeholder on the given egress
// channel. Callers latch per watcher/request; the counter is a
// narration signal feeding the attribution log — informational only,
// never an action (NENYA-460). Nil-safe; an empty channel is ignored.
func (m *Metrics) RecordInjectionMarkerEcho(channel string) {
	if m == nil || channel == "" {
		return
	}
	e := getOrCreateEntry(&m.injectionMarkerEcho, map[string]string{"channel": channel})
	e.value.Add(1)
}

// writeExfilDetections emits the egress-guard violation counter.
func (m *Metrics) writeExfilDetections(w io.Writer) {
	m.writeCounterMap(w, "nenya_exfil_detections_total",
		"Egress violations by reason (deterministic URL-policy reasons or llm_screen) and applied action.", &m.exfilDetections)
}

// RecordToolEgressEvent records one tool-egress policy firing with its
// action (log|strip|block) — NENYA-353. Nil-safe.
func (m *Metrics) RecordToolEgressEvent(action string) {
	if m == nil || action == "" {
		return
	}
	e := getOrCreateEntry(&m.toolEgressEvents, map[string]string{"action": action})
	e.value.Add(1)
}

// RecordToolEgressStripped records n networked tool declarations removed
// from a dispatch by the strip action — NENYA-353. Nil-safe.
func (m *Metrics) RecordToolEgressStripped(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.toolEgressStripped.Add(uint64(n))
}

// RecordInvisibleText records one invisible-text guard firing (an event
// counter by action) plus the number of characters it removed —
// NENYA-351. Nil-safe.
func (m *Metrics) RecordInvisibleText(action string, chars int) {
	if m == nil || action == "" || chars <= 0 {
		return
	}
	e := getOrCreateEntry(&m.invisibleTextEvents, map[string]string{"action": action})
	e.value.Add(1)
	m.invisibleTextChars.Add(uint64(chars))
}

// writeInvisibleText emits the invisible-text guard counters.
func (m *Metrics) writeInvisibleText(w io.Writer) {
	m.writeCounterMap(w, "nenya_invisible_text_total",
		"Invisible-text guard firings by action (log|strip).", &m.invisibleTextEvents)
	m.writeCounterAtomic(w, "nenya_invisible_text_chars_total",
		"Invisible characters removed (strip) or detected (log) in model output.", m.invisibleTextChars.Load())
}

// RecordRedactionAudit records one redaction-audit outcome — written or
// failed (NENYA-362). Nil-safe.
func (m *Metrics) RecordRedactionAudit(outcome string) {
	if m == nil || outcome == "" {
		return
	}
	e := getOrCreateEntry(&m.redactionAuditEvents, map[string]string{"outcome": outcome})
	e.value.Add(1)
}

// RecordDispatchVerify records one dispatch-verification match by
// action (log|redact|block) — NENYA-363. Nil-safe.
func (m *Metrics) RecordDispatchVerify(action string) {
	if m == nil || action == "" {
		return
	}
	e := getOrCreateEntry(&m.dispatchVerifyEvents, map[string]string{"action": action})
	e.value.Add(1)
}

// RecordPipelinePreview records one pipeline-preview outcome
// (ok|denied|error) — NENYA-364. Nil-safe.
func (m *Metrics) RecordPipelinePreview(outcome string) {
	if m == nil || outcome == "" {
		return
	}
	e := getOrCreateEntry(&m.pipelinePreviewEvents, map[string]string{"outcome": outcome})
	e.value.Add(1)
}

// writePrivacyWaveCounters emits the privacy-wave counter families
// (NENYA-351/362/363/364/365/366) — extracted so WritePrometheus stays
// under the statement gate.
func (m *Metrics) writePrivacyWaveCounters(w io.Writer) {
	m.writeCounterMap(w, "nenya_redaction_audit_entries_total",
		"Redaction audit entries by outcome (written|failed).", &m.redactionAuditEvents)
	m.writeCounterMap(w, "nenya_dispatch_verify_total",
		"Dispatch verification verdicts by action (log|redact|block) — one per verification pass with at least one match.", &m.dispatchVerifyEvents)
	m.writeCounterMap(w, "nenya_pipeline_preview_total",
		"Pipeline preview outcomes (ok|denied|error).", &m.pipelinePreviewEvents)
	m.writeCounterMap(w, "nenya_request_frame_policy_total",
		"Request-frame policy actions (strip|block) — audit mode changes nothing.", &m.framePolicyEvents)
	m.writeCounterMap(w, "nenya_package_advisory_total",
		"Advised package-install sightings by ecosystem (hallucination-risk surface).", &m.packageAdvisoryEvents)
}

// RecordFramePolicy records one request-frame policy verdict — the
// mode and the action taken (strip|block) — NENYA-365. Nil-safe.
func (m *Metrics) RecordFramePolicy(action string) {
	if m == nil || action == "" {
		return
	}
	e := getOrCreateEntry(&m.framePolicyEvents, map[string]string{"action": action})
	e.value.Add(1)
}

// RecordPackageAdvisory records one advised package sighting by
// ecosystem — NENYA-366. Nil-safe.
func (m *Metrics) RecordPackageAdvisory(ecosystem string) {
	if m == nil || ecosystem == "" {
		return
	}
	e := getOrCreateEntry(&m.packageAdvisoryEvents, map[string]string{"ecosystem": ecosystem})
	e.value.Add(1)
}

// writeToolEgress emits the tool-egress policy counters.
func (m *Metrics) writeToolEgress(w io.Writer) {
	m.writeCounterMap(w, "nenya_tool_egress_events_total",
		"Tool-capability egress policy firings by applied action (log|strip|block).", &m.toolEgressEvents)
	m.writeCounterAtomic(w, "nenya_tool_egress_tools_stripped_total",
		"Networked tool declarations removed from dispatches by the strip action.", m.toolEgressStripped.Load())
}

// RecordExfilDetection records an egress violation with its reason —
// the deterministic URL-policy reasons (scheme, ip_literal, private_ip,
// host_not_allowed, query_length, query_entropy) or llm_screen (the
// advisory egress screen) — and the applied action
// (log|strip|block). Nil-safe.
func (m *Metrics) RecordExfilDetection(reason, action string) {
	if m == nil || reason == "" {
		return
	}
	e := getOrCreateEntry(&m.exfilDetections, map[string]string{"reason": reason, "action": action})
	e.value.Add(1)
}

// writeSpotlighted emits the spotlighted counter family.
func (m *Metrics) writeSpotlighted(w io.Writer) {
	m.writeCounterMap(w, "nenya_spotlighted_total",
		"Untrusted-content markings applied by source.", &m.spotlighted)
}

// dropKindsAllowlist is the closed set of kinds RecordUnsendableContent
// labels with; anything else (client-chosen block types) collapses to
// "other" so the metric's label space stays bounded.
// NENYA-337 additions: the openai-responses converters' request-side
// parameter kinds (the Warn log carries every kind verbatim; provider-native
// content shapes beyond these still collapse to "other" by design).
var dropKindsAllowlist = map[string]struct{}{
	"text": {}, "image": {}, "document": {}, "web_search_tool_result": {},
	"thinking": {}, "thinking_signature": {}, "redacted_thinking": {},
	"tool_use": {}, "tool_result": {}, "system": {}, "unknown": {},
	"other": {},
	// Server-side tool-search degradation (Gateway Hardening II, GoModel
	// #1209/#1214): fixed gateway-emitted kinds — the markers surface the
	// action as text, the report records the shape translation.
	"server_tool_use": {}, "tool_search_tool_result": {},
	"tool_search_tool_definition": {},
	// openai-responses request-side drops (NENYA-337).
	"stop": {}, "logprobs": {}, "top_logprobs": {}, "logit_bias": {},
	"presence_penalty": {}, "frequency_penalty": {}, "n": {},
	"stream_options": {}, "seed": {}, "user": {},
	"response_format": {}, "tool_choice": {},
	// openai-responses content-shape drops (both directions).
	"content_part_text": {}, "content_part_refusal": {},
	"tool_name": {}, "tool_call_id": {}, "tool_call_arguments": {},
	"messages": {}, "assistant_content": {}, "message_content": {},
	"image_url": {}, "reasoning_signature": {}, "reasoning_history": {},
	"reasoning_summary":  {},
	"function_arguments": {},
	// Gateway-internal literal kinds (closed set, not provider-native):
	// generic malformed-entry labels the responses/adapter converters emit.
	"tool_call": {}, "content": {}, "content_part": {}, "tool": {},
	"message": {}, "output_item": {},
	// Empty-name tool declarations dropped by the reverse converter
	// (NENYA-501) — a fixed gateway-emitted kind, never wire data.
	"empty_name_tool_declaration": {},
}

// RecordUnsendableContent records that a format translation reported
// unsendable content of the given kind (the counter counts REQUESTS/
// translations, not blocks: kinds are deduped per translation by
// DropReport). Kinds outside the closed allowlist collapse
// to "other": the label value derives from client/upstream wire data, so it
// must not mint unbounded metric series. Nil-safe.
func (m *Metrics) RecordUnsendableContent(kind string) {
	if m == nil || kind == "" {
		return
	}
	if _, known := dropKindsAllowlist[kind]; !known {
		kind = "other"
	}
	e := getOrCreateEntry(&m.unsendableContent, map[string]string{"kind": kind})
	e.value.Add(1)
}

// RecordHarnessEnvelope records one client-harness scaffolding surface
// excluded from the injection action and escalation (NENYA-186). Kinds are a
// closed set; anything else collapses to "other". Nil-safe.
func (m *Metrics) RecordHarnessEnvelope(kind string) {
	if m == nil || kind == "" {
		return
	}
	switch kind {
	case "system_reminder", "env", "command", "gateway_marker":
	default:
		kind = "other"
	}
	e := getOrCreateEntry(&m.harnessEnvelopes, map[string]string{"kind": kind})
	e.value.Add(1)
}

// RecordDuplicateParam records one conflicting duplicate parameter resolved by
// the request normalizer (NENYA-186). Labels are a closed set; anything else
// collapses to "other". Nil-safe.
func (m *Metrics) RecordDuplicateParam(param string) {
	if m == nil || param == "" {
		return
	}
	switch param {
	case "max_tokens", "stop":
	default:
		param = "other"
	}
	e := getOrCreateEntry(&m.duplicateParams, map[string]string{"param": param})
	e.value.Add(1)
}

// RecordUnknownRequestField records that a request carried a top-level field
// no format path consumes (NENYA-186). The label is the resolved format, a
// closed set — the field NAME is not a label (it is client-chosen), it goes to
// the structured log instead. Nil-safe.
func (m *Metrics) RecordUnknownRequestField(format string) {
	if m == nil || format == "" {
		return
	}
	switch format {
	case "openai", "anthropic", "gemini", "systemone", "openai-responses":
	default:
		format = "other"
	}
	e := getOrCreateEntry(&m.unknownRequestFields, map[string]string{"format": format})
	e.value.Add(1)
}

// RecordAutoCacheBreakpoint records one opt-in automatic cache-anchoring
// outcome (NENYA-185): "injected" or one of the stand-down reasons
// (skipped_client_marks, skipped_one_shot, skipped_windowed, skipped_trimmed,
// skipped_disabled, skipped_automatic_mode, skipped_scan_truncated) or
// "already_anchored" when the explicit prefix-cache defaults had already
// anchored the request. Counted per
// dispatch, like the other transform-stage counters. Closed label set;
// anything else collapses to "other".
// Nil-safe.
func (m *Metrics) RecordAutoCacheBreakpoint(outcome string) {
	if m == nil || outcome == "" {
		return
	}
	switch outcome {
	case "injected", "already_anchored", "skipped_client_marks", "skipped_one_shot",
		"skipped_windowed", "skipped_trimmed", "skipped_disabled", "skipped_automatic_mode",
		"skipped_scan_truncated":
	default:
		outcome = "other"
	}
	e := getOrCreateEntry(&m.autoCacheBreakpoints, map[string]string{"outcome": outcome})
	e.value.Add(1)
}

// RecordVisionContentDropped records one image block dropped because the
// routed model or wire format cannot carry it (NENYA-149). Closed label sets:
// site is "request" or "tool_result"; reason is one of model_no_vision,
// format_media, format_remote_url, format_shape, malformed_image, size_limit,
// or no_target_context (an unrecognized value collapses to "other"). Nil-safe.
func (m *Metrics) RecordVisionContentDropped(site, reason string) {
	if m == nil {
		return
	}
	switch site {
	case "request", "tool_result":
	default:
		site = "other"
	}
	switch reason {
	case "model_no_vision", "format_media", "format_remote_url", "format_shape", "malformed_image", "size_limit", "no_target_context":
	default:
		reason = "other"
	}
	e := getOrCreateEntry(&m.visionDrops, map[string]string{"site": site, "reason": reason})
	e.value.Add(1)
}

// RecordEmptyResponse records one HTTP-200 upstream response that carried no
// content (NENYA-160): the early-warning signal for provider degradation,
// visible before breakers trip. kind is "stream" (an SSE body with no events)
// or "buffered" (a JSON body with no choices); anything else collapses to
// "other". The model label is bounded by the cardinality guard. Nil-safe.
func (m *Metrics) RecordEmptyResponse(model, provider, kind string) {
	if m == nil {
		return
	}
	switch kind {
	case "stream", "buffered":
	default:
		kind = "other"
	}
	e := getOrCreateEntry(&m.emptyResponses, map[string]string{
		"model": m.ModelLabel(model), "provider": provider, "kind": kind,
	})
	e.value.Add(1)
}

// RecordMCPServerStatus records one MCP discovery outcome for a server
// (NENYA-152): ok, discovering, or failed — plus two c255b375 marks:
// stale (the per-request mark that an outage is being served from the
// last-known catalog) and failed at request cadence (a runtime hard-drop
// of a provably removed endpoint, recorded by the injection site where no
// discovery pass sees it). The server label comes from the operator's own
// configuration. Nil-safe.
func (m *Metrics) RecordMCPServerStatus(server, status string) {
	if m == nil || server == "" {
		return
	}
	switch status {
	case "ok", "discovering", "failed", "stale", "needs_auth":
	default:
		status = "other"
	}
	e := getOrCreateEntry(&m.mcpServerStatus, map[string]string{"server": server, "status": status})
	e.value.Add(1)
}

// RecordMCPToolSearch records one MCP relevance-based tool-selection outcome
// (NENYA-162): "selected", "selected_full_catalog", or a refused
// hallucinated call ("noninjected_call_refused"), plus "selected_stable"
// when the NENYA-396 TTL-preservation layer retained tools the fresh
// selection alone would not have injected. Closed label set; anything else collapses to
// "other". Nil-safe.
func (m *Metrics) RecordMCPToolSearch(outcome string) {
	if m == nil || outcome == "" {
		return
	}
	switch outcome {
	case "selected", "selected_full_catalog", "noninjected_call_refused", "selected_stable":
	default:
		outcome = "other"
	}
	e := getOrCreateEntry(&m.mcpToolSearch, map[string]string{"outcome": outcome})
	e.value.Add(1)
}

// RecordReloadRejected records a configuration reload refused before the
// gateway was touched (NENYA-166). Closed reason set; anything else collapses
// to "other". Nil-safe.
func (m *Metrics) RecordReloadRejected(reason string) {
	if m == nil || reason == "" {
		return
	}
	switch reason {
	case "provider_continuity", "load_error", "validation":
	default:
		reason = "other"
	}
	e := getOrCreateEntry(&m.reloadRejected, map[string]string{"reason": reason})
	e.value.Add(1)
}

// RecordReloadSkipped records a configuration reload skipped because the
// freshly loaded policy hashed identical to the serving gateway's (8c5722d1
// item 5) — no rebuild, no swap. Nil-safe.
func (m *Metrics) RecordReloadSkipped(reason string) {
	if m == nil || reason == "" {
		return
	}
	if reason != "unchanged" {
		reason = "other"
	}
	e := getOrCreateEntry(&m.reloadSkipped, map[string]string{"reason": reason})
	e.value.Add(1)
}

// RecordBYOK records that a request was served with a caller-supplied
// upstream credential for the named provider (NENYA-195). The credential
// value is never recorded — only that one was used. Nil-safe.
func (m *Metrics) RecordBYOK(provider string) {
	if m == nil || provider == "" {
		return
	}
	e := getOrCreateEntry(&m.byokRequests, map[string]string{"provider": provider})
	e.value.Add(1)
}

// RecordParamCoercion records that a parameter was rewritten to the target's
// declared integer type, keyed on the (client format, parameter) pair
// (NENYA-179). Both labels are closed sets; anything else collapses to
// "other". Nil-safe.
func (m *Metrics) RecordParamCoercion(param, clientFormat string) {
	if m == nil || param == "" {
		return
	}
	switch param {
	case "max_tokens", "max_completion_tokens":
	default:
		param = "other"
	}
	switch clientFormat {
	case "openai", "anthropic":
	default:
		clientFormat = "other"
	}
	e := getOrCreateEntry(&m.paramCoercions, map[string]string{"param": param, "client_format": clientFormat})
	e.value.Add(1)
}

// RecordSpotlighted records an untrusted-content marking applied for the
// given source label (tool-history, mcp:<server>, tool-description,
// memory:<server>). Nil-safe.
func (m *Metrics) RecordSpotlighted(source string) {
	if m == nil || source == "" {
		return
	}
	e := getOrCreateEntry(&m.spotlighted, map[string]string{"source": source})
	e.value.Add(1)
}

// RecordRedaction records n secret substitutions applied by the Tier-0
// redaction filter. Nil-safe; non-positive n is ignored (the delta
// counting used by callers can produce zero or negative deltas).
func (m *Metrics) RecordRedaction(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.redactions.Add(uint64(n))
}
func (m *Metrics) RecordCompaction() {
	if m == nil {
		return
	}
	m.compactions.Add(1)
}

// RecordTfidfRescues records n content blocks rescued by the advisory
// TF-IDF rerank judgment. Nil-safe.
func (m *Metrics) RecordTfidfRescues(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.tfidfRescues.Add(uint64(n))
}

// RecordSpotlightTier records one history tool message's resolved
// envelope tier (low|high) and source kind (local|web) in risk-tiered
// mode. Nil-safe.
func (m *Metrics) RecordSpotlightTier(tier, source string) {
	if m == nil || tier == "" || source == "" {
		return
	}
	e := getOrCreateEntry(&m.spotlightTiers, map[string]string{"tier": tier, "source": source})
	e.value.Add(1)
}

// RecordJudgmentCascade records a System One low-confidence cascade
// (typed answer below escalate_below_confidence -> next chain target)
// for a judgment. Nil-safe.
func (m *Metrics) RecordJudgmentCascade(name string) {
	if m == nil || name == "" {
		return
	}
	e := getOrCreateEntry(&m.judgmentCascades, map[string]string{"judgment": name})
	e.value.Add(1)
}

// RecordCostWindow records one request's cost in micro-USD under the pricing
// window it was billed at (peak|offpeak). The cost is rounded
// half-away-from-zero with a 1 micro-USD floor for positive costs that round
// to zero; NaN, Inf, out-of-range magnitudes, and negative deltas
// (cumulative cost series are monotonic) are skipped. Nil-safe.
func (m *Metrics) RecordCostWindow(model, window string, costUSD float64) {
	if m == nil || model == "" || window == "" {
		return
	}
	micro, ok := util.SafeMicroUSD(costUSD)
	if !ok || micro < 0 {
		return
	}
	if micro == 0 {
		micro = 1
	}
	e := getOrCreateEntry(&m.costByWindow, map[string]string{"model": m.ModelLabel(model), "window": window})
	e.value.Add(uint64(micro))
}

// RecordHeaderValueFiltered counts one header value stripped from an
// upstream dispatch by the provider's configured header_filters
// (NENYA-201). Nil-safe.
func (m *Metrics) RecordHeaderValueFiltered(provider, header string) {
	if m == nil || provider == "" || header == "" {
		return
	}
	e := getOrCreateEntry(&m.headerValuesFiltered, map[string]string{"provider": provider, "header": header})
	e.value.Add(1)
}

// RecordModelSubstitution counts an upstream response whose reported model
// differs from the requested/routed model (NENYA-173): aggregators
// substitute silently, which corrupts per-model rate cards, budgets, and
// calibration if unrecorded. The caller bounds the served label to
// catalog-known models plus the literal "unknown" (the raw upstream string
// never becomes a series). Nil-safe.
func (m *Metrics) RecordModelSubstitution(requested, served string) {
	if m == nil || requested == "" || served == "" || requested == served {
		return
	}
	e := getOrCreateEntry(&m.modelSubstitutions, map[string]string{"requested": m.ModelLabel(requested), "served": m.ModelLabel(served)})
	e.value.Add(1)
}

// RecordCachedInputTokens records cache-hit input tokens under the pricing
// window in effect. Nil-safe.
func (m *Metrics) RecordCachedInputTokens(model, window string, tokens int) {
	if m == nil || model == "" || window == "" || tokens <= 0 {
		return
	}
	e := getOrCreateEntry(&m.cachedInputByWindow, map[string]string{"model": m.ModelLabel(model), "window": window})
	e.value.Add(uint64(tokens))
}

func (m *Metrics) RecordPanic() {
	if m == nil {
		return
	}
	m.panics.Add(1)
}

func (m *Metrics) RecordWindow(mode string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.windowApplied, map[string]string{"mode": mode})
	e.value.Add(1)
}

func (m *Metrics) RecordInterception(reason string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.interceptions, map[string]string{"reason": reason})
	e.value.Add(1)
}

func (m *Metrics) RecordRateLimitRejected(host string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.rlRejected, map[string]string{"host": host})
	e.value.Add(1)
}

// RecordPeakRouting counts a dispatch-time peak-routing guard outcome
// (NENYA-467): action "skipped" marks an off-mode target skipped because
// the request instant fell inside its provider's peak window.
func (m *Metrics) RecordPeakRouting(provider, action string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.peakRouting, map[string]string{"provider": provider, "action": action})
	e.value.Add(1)
}

// writeGuardCounters emits the pre-dispatch guard counters: the rate
// limiter and the peak-routing guard (NENYA-467).
func (m *Metrics) writeGuardCounters(w io.Writer) {
	m.writeCounterMap(w, "nenya_ratelimit_rejected_total",
		"Total requests rejected by rate limiter.", &m.rlRejected)
	m.writeCounterMap(w, "nenya_peak_routing_total",
		"Dispatch-time skips by the peak-routing guard (NENYA-467).", &m.peakRouting)
}

// RecordConcurrencyWait observes the time a request spent waiting for a
// per-model concurrency slot.
func (m *Metrics) RecordConcurrencyWait(provider, model string, d time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.concurrencyWait, map[string]string{
		"provider": provider, "model": model,
	}, HTTPDurationBuckets)
	h.Observe(d.Seconds())
}

// RecordSchemaBudgetRejection counts a client-supplied schema refused by the
// untrusted-schema input budget (NENYA-199). The dimension label is the
// exceeded budget ("nodes", "payload_nodes", "depth", "bytes") — a fixed set,
// never client text.
func (m *Metrics) RecordSchemaBudgetRejection(dimension string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.schemaBudgetRejections, map[string]string{"dimension": dimension})
	e.value.Add(1)
}

// RecordConcurrencyRejected counts requests whose client context was
// canceled while waiting for a concurrency slot.
func (m *Metrics) RecordConcurrencyRejected(provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.concurrencyRejected, map[string]string{
		"provider": provider, "model": model,
	})
	e.value.Add(1)
}

// RecordConcurrencyLimited counts upstream concurrency-limit rejections
// observed despite admission control (e.g. ZAI error 1302).
func (m *Metrics) RecordConcurrencyLimited(provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.concurrencyLimited, map[string]string{
		"provider": provider, "model": model,
	})
	e.value.Add(1)
}

// IncConcurrencyInflight increments the concurrency-slot occupancy gauge for
// a provider+model pair.
func (m *Metrics) IncConcurrencyInflight(provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.concurrencyInflight, map[string]string{
		"provider": provider, "model": model,
	})
	e.value.Add(1)
}

// DecConcurrencyInflight decrements the concurrency-slot occupancy gauge.
// Never goes below zero.
func (m *Metrics) DecConcurrencyInflight(provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.concurrencyInflight, map[string]string{
		"provider": provider, "model": model,
	})
	for {
		old := e.value.Load()
		if old == 0 {
			return
		}
		if e.value.CompareAndSwap(old, old-1) {
			return
		}
	}
}

func (m *Metrics) RecordCooldown(agent, provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cooldowns, map[string]string{
		"agent": agent, "provider": provider, "model": model,
	})
	e.value.Add(1)
}

// RecordAccountCooldown counts a plan/account-level cooldown charge
// (NENYA-490) in the DEDICATED nenya_account_cooldowns_total family
// (review r1: the shared cooldowns map would export an agent-labeled
// series with a permanently empty agent label, and the documented family
// name would not exist — alerts wired to the docs would silently fire
// nothing). axis is "account" (the resolved credential's identity hash) or
// "plan" (the operator-declared billing plan group). Nil-safe.
func (m *Metrics) RecordAccountCooldown(provider, axis string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.accountCooldowns, map[string]string{
		"provider": provider, "axis": axis,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordExhausted(agent string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.exhausted, map[string]string{"agent": agent})
	e.value.Add(1)
}

func (m *Metrics) RecordStreamBlock(model, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamBlocked, map[string]string{
		"model": model, "provider": provider,
	})
	e.value.Add(1)
}

// IncMCPUnavailable counts requests refused because an MCP server is unusable
// for a credential reason (missing declared header or a refused credential),
// by server (NENYA-183).
func (m *Metrics) IncMCPUnavailable(server string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.mcpUnavailableTotal, map[string]string{"server": server})
	e.value.Add(1)
}

// IncMCPCredentialRejection counts runtime credential rejections by server
// (a 401/403 on a dispatched tool call), which take the server out of service
// for a cooldown (NENYA-183).
func (m *Metrics) IncMCPCredentialRejection(server string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.mcpCredentialRejections, map[string]string{"server": server})
	e.value.Add(1)
}

// RecordClientStalled increments the counter for streaming clients that
// stopped reading (NENYA-155): a per-write deadline fired on the response
// path. Never charged to provider health. The model label goes through the
// same cardinality guard as every model-labeled counter (AUD-66 /
// NENYA-289): a hostile id collapses instead of creating unbounded series.
func (m *Metrics) RecordClientStalled(model, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.clientStalled, map[string]string{
		"model": m.ModelLabel(model), "provider": provider,
	})
	e.value.Add(1)
}

// RecordStreamStall increments the stream stall counter for the given model/provider.
// The model label goes through the same cardinality guard (AUD-66 / NENYA-289).
func (m *Metrics) RecordStreamStall(model, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamStalled, map[string]string{
		"model": m.ModelLabel(model), "provider": provider,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordStreamInterrupt(model, provider, reason string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamInterrupts, map[string]string{
		"model": model, "provider": provider, "reason": reason,
	})
	e.value.Add(1)
}

// RecordToolAssemblyConflict counts detected tool-call gluing conflicts
// (1864b13b, operator decision: fail-closed): a protocol-violating upstream
// streamed distinct tool identities under one index.
func (m *Metrics) RecordToolAssemblyConflict(site string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.toolAssemblyConflicts, map[string]string{"site": site})
	e.value.Add(1)
}

// RecordStreamToolArgsOverflow increments the counter for pending tool-call
// argument buffer bound breaches on the stream reassembly path (NENYA-498).
// bound values: "per_entry" (one identity's buffered args over the per-call
// cap), "total" (the stream-total budget), "entries" (a saturated entry
// table).
func (m *Metrics) RecordStreamToolArgsOverflow(bound string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamToolArgsOverflow, map[string]string{"bound": bound})
	e.value.Add(1)
}

func (m *Metrics) RecordEmptyStream(model, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.emptyStreams, map[string]string{
		"model": model, "provider": provider,
	})
	e.value.Add(1)
}

// RecordEarlyStreamError increments the counter for error events detected at
// the head of an upstream SSE stream before any content was delivered.
// outcome values: "failover", "forwarded_last_target" (first-event probe),
// "bootstrap_failover", "bootstrap_forwarded" (bootstrap buffer),
// "refusal_failover", "refusal_forwarded" (policy refusal, NENYA-191), and
// "responses_head_failover", "responses_head_refusal",
// "passthrough_head_failover", "passthrough_head_refusal" (the /v1/responses
// and /proxy/* pre-commit head await, Gateway Hardening II e0b02d44).
func (m *Metrics) RecordEarlyStreamError(model, provider, outcome string) {
	if m == nil {
		return
	}
	// NENYA-144 (head-await round 2): the label runs the model guard — the
	// /v1/responses model string is client-controlled, and a mixed raw/
	// canonical label space for the same model would split the series.
	model = m.ModelLabel(model)
	e := getOrCreateEntry(&m.streamEarlyErrors, map[string]string{
		"model": model, "provider": provider, "outcome": outcome,
	})
	e.value.Add(1)
}

// RecordStreamBootstrap increments the stream bootstrap buffering counter
// (NENYA-45). outcome values: "flushed" (real output ended the buffer),
// "overflow" (budget exhausted, degraded to unbuffered), "rejected_failover"
// (in-stream rejection failed over pre-commit), "rejected_forwarded"
// (rejection on the last target, forwarded as a committed stream),
// "refusal_failover" (policy refusal failed over pre-commit, uncharged),
// "refusal_forwarded" (policy refusal on the last target, forwarded —
// NENYA-191).
func (m *Metrics) RecordStreamBootstrap(model, provider, outcome string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamBootstrap, map[string]string{
		"model": model, "provider": provider, "outcome": outcome,
	})
	e.value.Add(1)
}

// RecordBootstrapHold observes how long a streaming request held its
// bootstrap buffer before a decision (flush, overflow, or rejection).
func (m *Metrics) RecordBootstrapHold(model, provider string, d time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.bootstrapHold, map[string]string{
		"model": model, "provider": provider,
	}, HTTPDurationBuckets)
	h.Observe(d.Seconds())
}

// RecordStreamContinuation increments the stream continuation counter for the
// given model/provider and outcome reason. reason values: "recovered",
// "gave_up_tool_call", "gave_up_exhausted", "gave_up_redispatch".
func (m *Metrics) RecordStreamContinuation(model, provider, reason string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.streamContinuation, map[string]string{
		"model": model, "provider": provider, "reason": reason,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordMCPToolCall(server, tool, agent string, duration time.Duration, callErr error) {
	if m == nil {
		return
	}
	status := "success"
	if callErr != nil {
		status = "error"
	}
	e := getOrCreateEntry(&m.mcpToolCallsTotal, map[string]string{
		"server": server, "tool": tool, "agent": agent, "status": status,
	})
	e.value.Add(1)

	h := getOrCreateHist(&m.mcpToolCallDuration, map[string]string{
		"server": server, "tool": tool,
	}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) RecordMCPAutoSearch(server, agent string, hit bool, searchErr error) {
	if m == nil {
		return
	}
	status := "miss"
	if searchErr != nil {
		status = "error"
	} else if hit {
		status = "hit"
	}
	e := getOrCreateEntry(&m.mcpAutoSearchTotal, map[string]string{
		"server": server, "agent": agent, "status": status,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordMCPAutoSave(server, agent string, saveErr error) {
	if m == nil {
		return
	}
	status := "success"
	if saveErr != nil {
		status = "error"
	}
	e := getOrCreateEntry(&m.mcpAutoSaveTotal, map[string]string{
		"server": server, "agent": agent, "status": status,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordMCPLoopIteration(agent string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.mcpLoopIterations, map[string]string{"agent": agent})
	e.value.Add(1)
}

func (m *Metrics) RecordMCPLoopDuration(agent string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.mcpLoopDuration, map[string]string{"agent": agent}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) SetMCPServerReady(server string, ready bool) {
	if m == nil {
		return
	}
	val := uint64(0)
	if ready {
		val = 1
	}
	e := getOrCreateEntry(&m.mcpServerReady, map[string]string{"server": server})
	e.value.Store(val)
}

// RedactedAuthLabel is the constant key_name label value used when auth
// label redaction is enabled (SetAuthLabelRedaction): individual keys are
// deliberately not distinguishable in that mode.
const RedactedAuthLabel = "redacted"

// SetAuthLabelRedaction toggles key-name redaction on auth metrics
// (nenya_auth_success_total, nenya_auth_denials_total). Enabled together
// with server.telemetry_unauthenticated so an unauthenticated /metrics
// scrape cannot enumerate API key names. Toggling wipes the auth counters
// under the same lock the record paths hold: entries created under the
// previous mode would otherwise keep exposing real key names until process
// restart.
func (m *Metrics) SetAuthLabelRedaction(redact bool) {
	if m == nil {
		return
	}
	m.authMu.Lock()
	defer m.authMu.Unlock()
	if !m.redactAuthLabels.CompareAndSwap(!redact, redact) {
		return
	}
	for _, counters := range []*sync.Map{&m.authSuccess, &m.authDenials} {
		counters.Range(func(key, _ any) bool {
			counters.Delete(key)
			return true
		})
	}
}

func (m *Metrics) authLabel(keyName string) string {
	if m.redactAuthLabels.Load() {
		return RedactedAuthLabel
	}
	return keyName
}

func (m *Metrics) RecordAuthSuccess(authType, keyName string) {
	if m == nil {
		return
	}
	m.authMu.RLock()
	defer m.authMu.RUnlock()
	e := getOrCreateEntry(&m.authSuccess, map[string]string{
		"type": authType, "key_name": m.authLabel(keyName),
	})
	e.value.Add(1)
}

func (m *Metrics) RecordAuthFailure(authType string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.authFailure, map[string]string{
		"type": authType,
	})
	e.value.Add(1)
}

func (m *Metrics) IncAuthDenials(keyName, reason string) {
	if m == nil {
		return
	}
	m.authMu.RLock()
	defer m.authMu.RUnlock()
	e := getOrCreateEntry(&m.authDenials, map[string]string{
		"key_name": m.authLabel(keyName), "reason": reason,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordBackoffIncrement(agent, provider, model string, level int) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.backoffIncrements, map[string]string{
		"agent": agent, "provider": provider, "model": model, "level": strconv.Itoa(level),
	})
	e.value.Add(1)
}

func (m *Metrics) RecordSecureMemInitFailure() {
	if m == nil {
		return
	}
	m.secureMemInitFailures.Add(1)
}

func (m *Metrics) RecordSecureMemSealFailure() {
	if m == nil {
		return
	}
	m.secureMemSealFailures.Add(1)
}

func (m *Metrics) RecordCacheHit(cacheType string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheHit, map[string]string{"type": cacheType})
	e.value.Add(1)
}

func (m *Metrics) RecordExactCacheHit(model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheHit, map[string]string{
		"type":  "exact",
		"model": model,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordSemanticCacheHit(model string, similarity float64) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheHit, map[string]string{
		"type":       "semantic",
		"model":      model,
		"similarity": fmt.Sprintf("%.3f", similarity),
	})
	e.value.Add(1)
}

func (m *Metrics) RecordCacheMiss(cacheType, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheMiss, map[string]string{
		"type":  cacheType,
		"model": model,
	})
	e.value.Add(1)
}

// RecordCacheReadTokens records prompt cache read tokens (served from the
// upstream prefix cache) for the given model, agent, and provider.
func (m *Metrics) RecordCacheReadTokens(model, agent, provider string, tokens int) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheReadTokens, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	e.value.Add(uint64(tokens))
}

// RecordCacheCreationTokens records prompt cache creation tokens (newly
// written to the upstream prefix cache) for the given model, agent, provider.
func (m *Metrics) RecordCacheCreationTokens(model, agent, provider string, tokens int) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheCreationTokens, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	e.value.Add(uint64(tokens))
}

// RecordCacheMissTokens records prompt cache miss tokens (uncached input)
// for the given model, agent, and provider.
func (m *Metrics) RecordCacheMissTokens(model, agent, provider string, tokens int) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cacheMissTokens, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	e.value.Add(uint64(tokens))
}

func (m *Metrics) RecordEmbeddingDuration(duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.embeddingDuration, nil, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) RecordEmbeddingError(provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.embeddingErrors, map[string]string{"provider": provider})
	e.value.Add(1)
}

func (m *Metrics) SetSemanticCacheEntries(count int64) {
	if m == nil {
		return
	}
	m.semanticCacheEntries.Store(count)
}

// RecordSessionPinChange increments the session pin-change counter for the
// given reason (new, failover, expired, evicted).
func (m *Metrics) RecordSessionPinChange(reason string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.sessionPinChanges, map[string]string{"reason": reason})
	e.value.Add(1)
}

func (m *Metrics) RecordOverflowGuardTrigger(location string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.overflowGuardTriggers, map[string]string{"location": location})
	e.value.Add(1)
}

func (m *Metrics) RecordCBStateTransition(key string, from, to string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cbStateTransitions, map[string]string{
		"key":  key,
		"from": from,
		"to":   to,
	})
	e.value.Add(1)
}

func (m *Metrics) IncMCPActiveGoroutines() {
	if m == nil {
		return
	}
	m.mcpActiveGoroutines.Add(1)
}

func (m *Metrics) DecMCPActiveGoroutines() {
	if m == nil {
		return
	}
	m.mcpActiveGoroutines.Add(-1)
}

// RecordContextLimitError increments the context-limit error counter for the given agent/provider/model.
func (m *Metrics) RecordContextLimitError(agent, provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.contextLimitErrors, map[string]string{
		"agent":    agent,
		"provider": provider,
		"model":    model,
	})
	e.value.Add(1)
}

// RecordSummarizationRetry increments the summarization retry counter for the given agent/provider/model.
func (m *Metrics) RecordSummarizationRetry(agent, provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.summarizationRetries, map[string]string{
		"agent":    agent,
		"provider": provider,
		"model":    model,
	})
	e.value.Add(1)
}

// RecordParamRejectStrip increments the counter for parameters dropped by
// the param-compat sanitizer or the reject-retry safety net (NENYA-32).
// Labels: agent/provider/model plus the parameter name and whether the
// strip came from the proactive table ("table") or the reactive retry
// ("retry").
func (m *Metrics) RecordParamRejectStrip(agent, provider, model, param, source string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.paramRejectStrips, map[string]string{
		"agent":    agent,
		"provider": provider,
		"model":    model,
		"param":    param,
		"source":   source,
	})
	e.value.Add(1)
}

// RecordParamRejectRetry increments the counter for strip-and-retry
// attempts after an upstream parameter rejection (NENYA-32).
func (m *Metrics) RecordParamRejectRetry(agent, provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.paramRejectRetries, map[string]string{
		"agent":    agent,
		"provider": provider,
		"model":    model,
	})
	e.value.Add(1)
}

// RecordVendorCarve records a vendor-bound continuation carve (NENYA-482):
// encrypted reasoning content or thought signatures removed from a payload
// re-dispatched to a target that cannot use them. Nil-safe.
func (m *Metrics) RecordVendorCarve(provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.vendorCarves, map[string]string{
		"provider": provider,
		"model":    model,
	})
	e.value.Add(1)
}

// RecordSkillBlocksEnveloped records skill-shaped instruction blocks
// enveloped as untrusted data by the skill interceptor (901e40cb).
// Nil-safe; non-positive n is ignored.
func (m *Metrics) RecordSkillBlocksEnveloped(n int) {
	if m == nil || n <= 0 {
		return
	}
	e := getOrCreateEntry(&m.skillBlocksEnveloped, map[string]string{})
	e.value.Add(uint64(n))
}

// RecordMediaBudgetRecovery records one provider media-limit rejection
// that the recovery ladder answered with a corrective CUT (4b16e663) —
// declines (knob off, ladder exhausted, nothing inlined) are NOT recorded.
// Nil-safe. Label note: `agent` is request-influenced (the model field,
// length-bounded) without the NENYA-144 ModelLabelGuard — inherited
// exposure, consistent with the sibling retry recorders.
func (m *Metrics) RecordMediaBudgetRecovery(agent, provider, model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.mediaBudgetRecoveries, map[string]string{
		"agent":    agent,
		"provider": provider,
		"model":    model,
	})
	e.value.Add(1)
}

// RecordInvalidImageRejected records one inlined image refused at admission
// by magic-byte validation (4b16e663): a declared container whose bytes
// match no known signature. Single closed series — no client-controlled
// labels. Nil-safe.
func (m *Metrics) RecordInvalidImageRejected() {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.invalidImagesRejected, map[string]string{})
	e.value.Add(1)
}

// RecordRefusalHealthSkip records one upstream refusal diagnosed by the
// health-charging taxonomy (f58d9c89): cooldown and circuit breaker were
// NOT charged for it. `class` is a closed taxonomy label (subscription_
// denied | policy_refusal | credential_failure | usage_capped); `model`
// runs the NENYA-144 label guard like every model-labeled recorder — it
// may be discovery/client-derived for pattern-matched agents, so hostile
// ids collapse to the guard labels. Nil-safe.
func (m *Metrics) RecordRefusalHealthSkip(provider, model, class string) {
	if m == nil {
		return
	}
	model = m.ModelLabel(model)
	e := getOrCreateEntry(&m.refusalHealthSkips, map[string]string{
		"provider": provider, "model": model, "class": class,
	})
	e.value.Add(1)
}

// RecordIdentityDisclosure records one identity-in-prompt hygiene
// detection (aff26600): a session-identity string disclosed in prompt
// content was seen on an output surface or carried by an engine summary.
// `action` is the closed set log | strip | summary (the label reflects
// the EFFECTIVE action — strip is live on streams, 4f045b72). Nil-safe.
func (m *Metrics) RecordIdentityDisclosure(action string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.identityDisclosures, map[string]string{
		"action": action,
	})
	e.value.Add(1)
}

// RecordRequestCompression records one request-body decompression outcome
// (f52630ed): decoded (transparent decompression), bomb_rejected (the
// ratio/hard-cap guard), budget_rejected (503 backpressure), corrupt
// (invalid gzip), or unsupported (an encoding without a decoder — unknown
// encodings collapse to the closed _unsupported_ label, never the raw
// client-controlled value). Nil-safe.
func (m *Metrics) RecordRequestCompression(encoding, outcome string) {
	if m == nil || encoding == "" || outcome == "" {
		return
	}
	e := getOrCreateEntry(&m.requestCompression, map[string]string{"encoding": encoding, "outcome": outcome})
	e.value.Add(1)
}

// RecordMCPStaleCatalogServe records one injection that served a stale
// (transport-dead but catalog-retained) MCP server's last-known tools
// (c255b375). Nil-safe.
func (m *Metrics) RecordMCPStaleCatalogServe(server string) {
	if m == nil || server == "" {
		return
	}
	e := getOrCreateEntry(&m.mcpStaleServes, map[string]string{"server": server})
	e.value.Add(1)
}

// RecordToolDigestMismatch records one MCP tool-definition digest
// mismatch (NENYA-487) per server and action — "drop" (the drifted tool
// removed) or "drop_all" (the server's whole set refused). The server
// label comes from the operator's own configuration. Nil-safe.
func (m *Metrics) RecordToolDigestMismatch(server, action string) {
	if m == nil || server == "" {
		return
	}
	switch action {
	case "drop", "drop_all":
	default:
		action = "other"
	}
	e := getOrCreateEntry(&m.mcpToolDigestMismatches, map[string]string{"server": server, "action": action})
	e.value.Add(1)
}

// RecordSummarizationDuration records the duration of a summarization call.
func (m *Metrics) RecordSummarizationDuration(agent, provider, model string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.summarizationDuration, map[string]string{
		"agent": agent, "provider": provider, "model": model,
	}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

// RecordErrorKind increments the error kind counter for the given kind and provider.
func (m *Metrics) RecordErrorKind(kind, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.errorKinds, map[string]string{
		"kind": kind, "provider": provider,
	})
	e.value.Add(1)
}

// RecordCBFailure increments the circuit breaker failure counter for the given key.
func (m *Metrics) RecordCBFailure(key string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cbFailures, map[string]string{"key": key})
	e.value.Add(1)
}

// RecordCBSuccess increments the circuit breaker success counter for the given key.
func (m *Metrics) RecordCBSuccess(key string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.cbSuccesses, map[string]string{"key": key})
	e.value.Add(1)
}

// RecordInterceptorDuration records the execution duration of an interceptor.
func (m *Metrics) RecordInterceptorDuration(name string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.interceptorDuration, map[string]string{"name": name}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

// RecordInterceptorApplied increments the interceptor applied counter for the given name.
func (m *Metrics) RecordInterceptorApplied(name string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.interceptorApplied, map[string]string{"name": name})
	e.value.Add(1)
}

// RecordInterceptorError increments the interceptor error counter for the given name.
func (m *Metrics) RecordInterceptorError(name string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.interceptorErrors, map[string]string{"name": name})
	e.value.Add(1)
}

// RecordAdapterConversion increments the adapter conversion counter for the given adapter and status.
func (m *Metrics) RecordAdapterConversion(adapter, status string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.adapterConversions, map[string]string{
		"adapter": adapter, "status": status,
	})
	e.value.Add(1)
}

// RecordOllamaEnrichment increments the Ollama enrichment counter for the given status.
func (m *Metrics) RecordOllamaEnrichment(status string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.ollamaEnrichmentTotal, map[string]string{"status": status})
	e.value.Add(1)
}

// RecordOllamaEnrichmentDuration records the duration of an Ollama enrichment cycle.
func (m *Metrics) RecordOllamaEnrichmentDuration(duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.ollamaEnrichmentDuration, nil, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

// RecordAccountSelection increments the account selection counter for the given provider and status.
func (m *Metrics) RecordAccountSelection(provider, status string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.accountSelection, map[string]string{
		"provider": provider, "status": status,
	})
	e.value.Add(1)
}

// AccountSelectionCount returns the current value of the account selection
// counter for the given provider and status. Intended for tests and
// diagnostics; returns 0 when the series was never recorded.
func (m *Metrics) AccountSelectionCount(provider, status string) uint64 {
	if m == nil {
		return 0
	}
	key := labelKey(map[string]string{"provider": provider, "status": status})
	if v, ok := m.accountSelection.Load(key); ok {
		return v.(*labeledEntry).value.Load()
	}
	return 0
}

func (m *Metrics) RecordBillingSpend(provider, account string, spendCents int64) {
	// Cumulative spend series are monotonic; non-positive deltas are skipped
	// rather than wrapping the uint64 counter.
	if m == nil || spendCents <= 0 {
		return
	}
	e := getOrCreateEntry(&m.billingSpend, map[string]string{
		"provider": provider, "account": account,
	})
	e.value.Add(uint64(spendCents))
}

func (m *Metrics) RecordBillingExhausted(provider, account string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingExhausted, map[string]string{
		"provider": provider, "account": account,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordBillingUtilization(provider string, ratio float64) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingUtilization, map[string]string{
		"provider": provider,
	})
	val := uint64(max(0, min(100, int(ratio*100))))
	e.value.Store(val)
}

func (m *Metrics) RecordQuotaFetch(provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingQuotaFetch, map[string]string{
		"provider": provider,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordQuotaFetchError(provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingQuotaFetchErrors, map[string]string{
		"provider": provider,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordCostLimitRejected(model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingCostLimitRejected, map[string]string{
		"model": model,
	})
	e.value.Add(1)
}

func (m *Metrics) RecordBudgetLimitRejected(model string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.billingBudgetLimitRejected, map[string]string{
		"model": model,
	})
	e.value.Add(1)
}

// RecordSlowCall counts a call that exceeded the agent's slow-call threshold
// (NENYA-153) and was therefore charged to the circuit breaker as a failure even
// though the client was served. The threshold is per-agent, so the agent is a
// label alongside the model and provider.
func (m *Metrics) RecordSlowCall(model, agent, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.slowCalls, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	e.value.Add(1)
}

// RecordTTFT observes the time to the first effective output frame for a
// streaming target (NENYA-178). Reasoning-only frames are excluded unless the
// operator opts in, so a slow-thinking model does not look slow-to-first-token.
// The labels mirror nenya_upstream_request_duration_seconds.
func (m *Metrics) RecordTTFT(model, agent, provider string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.ttft, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	}, TTFTDurationBuckets)
	h.Observe(duration.Seconds())
}

// RecordTPOT records one decode-time-per-output-token observation
// (NENYA-492): (stream end − first effective output) / (completion − 1),
// recorded once per COMPLETED streaming attempt that reported usage.
func (m *Metrics) RecordTPOT(model, agent, provider string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.tpot, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	}, TPOTDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) RecordUpstreamLatency(model, agent, provider string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.upstreamLatency, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) RecordGatewayProcessing(method, path string, duration time.Duration) {
	if m == nil {
		return
	}
	h := getOrCreateHist(&m.gatewayProcess, map[string]string{
		"method": method, "path": path,
	}, HTTPDurationBuckets)
	h.Observe(duration.Seconds())
}

func (m *Metrics) RecordOllamaSummarizedBytes(n int) {
	if m == nil {
		return
	}
	m.ollamaBytes.Add(uint64(n))
}

// RecordModelDiscovery counts a model discovery fetch attempt, classified by
// outcome: "success" (catalog fetched, even when empty), "auth_failure"
// (401/403 — the endpoint rejected the credential, surfaced via a
// StatusCode() carrier such as discovery.StatusError), or "error"
// (everything else). A failed discovery is not charged as an empty catalog:
// the operator must be able to tell a rotated-out key apart from a provider
// that genuinely lists no models.
func (m *Metrics) RecordModelDiscovery(provider string, err error) {
	if m == nil {
		return
	}
	status := "success"
	if err != nil {
		status = "error"
		var sc interface{ StatusCode() int }
		if errors.As(err, &sc) {
			switch sc.StatusCode() {
			case http.StatusUnauthorized, http.StatusForbidden:
				status = "auth_failure"
			}
		}
	}
	e := getOrCreateEntry(&m.modelDiscovery, map[string]string{
		"provider": provider, "status": status,
	})
	e.value.Add(1)
}

// RecordDrainUnpairedExits counts unpaired gateway exit attempts: a release
// closure invoked twice for one admission (NENYA-333). Structural pairing
// makes these impossible through the public API — any nonzero value signals
// internal misuse and must be investigated.
func (m *Metrics) RecordDrainUnpairedExits() {
	if m == nil {
		return
	}
	m.drainUnpairedExits.Add(1)
}

// RecordNonChatModelsDropped counts n models excluded from the chat catalog
// because a provider's non_chat_models classified them as decision-only
// (NENYA-180). The provider label identifies where the classification fired, so
// an operator can see the built-in default working — and see it missing when a
// decision-only model still reaches the chat catalog. The value counts
// classification events across discovery runs (it is cumulative, like every
// other counter), not distinct model IDs.
func (m *Metrics) RecordNonChatModelsDropped(provider string, n int) {
	if m == nil || n <= 0 {
		return
	}
	e := getOrCreateEntry(&m.nonChatDropped, map[string]string{"provider": provider})
	e.value.Add(uint64(n))
}

func (m *Metrics) RecordRetry(operation, provider string, err error) {
	if m == nil {
		return
	}
	status := "success"
	if err != nil {
		status = "error"
	}
	e := getOrCreateEntry(&m.retryTotal, map[string]string{
		"operation": operation, "provider": provider, "status": status,
	})
	e.value.Add(1)
}

func (m *Metrics) IncInFlight(model, agent, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.inflightReqs, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	e.value.Add(1)
}

func (m *Metrics) DecInFlight(model, agent, provider string) {
	if m == nil {
		return
	}
	e := getOrCreateEntry(&m.inflightReqs, map[string]string{
		"model": model, "agent": agent, "provider": provider,
	})
	for {
		old := e.value.Load()
		if old == 0 {
			return
		}
		if e.value.CompareAndSwap(old, old-1) {
			return
		}
	}
}

// writePipelineMetrics emits the content-pipeline and System One decision
// counters (compaction, window, token savings, interceptions, decisions).
func (m *Metrics) writePipelineMetrics(w io.Writer) {
	m.writeCounterAtomic(w, "nenya_pipeline_compaction_applied_total",
		"Total text compaction passes applied.", m.compactions.Load())
	m.writeCounterAtomic(w, "nenya_tfidf_rescues_total",
		"Content blocks rescued into the keep set by the advisory TF-IDF rerank judgment (assembly may still elide near-budget blocks).", m.tfidfRescues.Load())
	m.writeCounterMap(w, "nenya_spotlight_tiers_total",
		"History tool messages per resolved envelope tier and source kind (risk-tiered spotlight mode).", &m.spotlightTiers)
	m.writeCounterMap(w, "nenya_judgment_cascades_total",
		"System One low-confidence cascade events by judgment name.", &m.judgmentCascades)
	m.writeCounterMap(w, "nenya_cost_micro_usd_total",
		"Per-model request cost in microUSD by pricing window (peak|offpeak).", &m.costByWindow)
	m.writeCounterMap(w, "nenya_model_substitutions_total",
		"Upstream responses whose reported model differs from the routed model (silent substitution).", &m.modelSubstitutions)
	m.writeCounterMap(w, "nenya_header_values_filtered_total",
		"Header values stripped at dispatch by per-provider header_filters, by provider and header.", &m.headerValuesFiltered)
	m.writeCounterMap(w, "nenya_cached_input_tokens_total",
		"Cache-hit input tokens by model and pricing window.", &m.cachedInputByWindow)
	m.writeCounterMap(w, "nenya_pipeline_window_applied_total",
		"Total window compaction passes applied.", &m.windowApplied)
	m.writeCounterMap(w, "nenya_schema_budget_rejections_total",
		"Total client-supplied schemas refused by the untrusted-schema input budget (NENYA-199).", &m.schemaBudgetRejections)
	m.writeCounterMap(w, "nenya_unsendable_content_total",
		"Format translations that reported unsendable content (target shape cannot represent it), by kind (NENYA-176).", &m.unsendableContent)
	m.writeCounterMap(w, "nenya_harness_envelopes_total",
		"Client-harness scaffolding surfaces excluded from the injection action and escalation, by kind (NENYA-186).", &m.harnessEnvelopes)
	m.writeCounterMap(w, "nenya_duplicate_params_total",
		"Conflicting duplicate parameters resolved by the request normalizer, by logical parameter (NENYA-186).", &m.duplicateParams)
	m.writeCounterMap(w, "nenya_unknown_request_fields_total",
		"Request fields no format path consumes, by resolved format (NENYA-186).", &m.unknownRequestFields)
	m.writeCounterMap(w, "nenya_empty_responses_total",
		"Upstream HTTP-200 responses that carried no content, by kind (NENYA-160).", &m.emptyResponses)
	m.writeCounterMap(w, "nenya_mcp_server_status_total",
		"MCP discovery outcomes per server (NENYA-152: ok/discovering/failed at startup/SIGHUP cadence) plus the per-request stale mark (c255b375: an outage served from the last-known catalog).", &m.mcpServerStatus)
	m.writeCounterMap(w, "nenya_mcp_tool_digest_mismatch_total",
		"MCP tool-definition digest mismatches per server and action (NENYA-487: drop = the drifted tool removed; drop_all = the server's whole set refused).", &m.mcpToolDigestMismatches)
	m.writeCounterMap(w, "nenya_stream_tool_args_overflow_total",
		"Pending tool-call argument buffer bound breaches (identities dropped wholesale on the stream reassembly path), by bound: per_entry | total | entries (NENYA-498).", &m.streamToolArgsOverflow)
	m.writeCounterMap(w, "nenya_model_label_violations_total",
		"Caller-controlled model labels collapsed to sentinels by the cardinality guard (NENYA-144).", &m.labelViolations)
	m.writeCounterMap(w, "nenya_vision_content_dropped_total",
		"Image blocks dropped because the routed model or format cannot carry them (NENYA-149).", &m.visionDrops)
	m.writeCounterMap(w, "nenya_mcp_tool_search_total",
		"MCP relevance-based tool-selection outcomes (NENYA-162).", &m.mcpToolSearch)
	m.writeCounterMap(w, "nenya_reload_rejected_total",
		"Configuration reloads refused before the swap, by reason (NENYA-166).", &m.reloadRejected)
	m.writeCounterMap(w, "nenya_reload_skipped_total",
		"Configuration reloads skipped as policy-identical to the serving gateway (8c5722d1).", &m.reloadSkipped)
	m.writeCounterMap(w, "nenya_byok_requests_total",
		"Narrowed BYOK requests by provider: counted when the caller's credential is applied to a target list (pre-dispatch, once per distinct provider), so a later-skipped target still counts (NENYA-195/208).", &m.byokRequests)
	m.writeCounterMap(w, "nenya_auto_cache_breakpoints_total",
		"Opt-in automatic prompt-cache anchoring outcomes, including stand-downs (NENYA-185).", &m.autoCacheBreakpoints)
	m.writeCounterMap(w, "nenya_param_coercions_total",
		"Parameters rewritten to the target's declared integer type, by parameter and client format (NENYA-179).", &m.paramCoercions)
	m.writeCounterMap(w, "nenya_pipeline_tokens_saved_total",
		"Tokens removed from request payloads by pipeline stage (trim, window, bouncer).", &m.tokensSaved)
	m.writeCounterMap(w, "nenya_pipeline_interceptions_total",
		"Total Ollama interceptions by trigger reason.", &m.interceptions)
	m.writeCounterMap(w, "nenya_decisions_total",
		"Total System One decision requests by model and provider.", &m.decisions)
}

// writeBillingCounters emits the billing and budget-limit counters.
func (m *Metrics) writeBillingCounters(w io.Writer) {
	m.writeCounterMap(w, "nenya_billing_spend_cents_total", "Total spend by provider and account in cents. Cumulative since process start; ResetSpend does not rewind this series.", &m.billingSpend)
	m.writeCounterMap(w, "nenya_billing_exhausted", "Total times billing accounts were marked exhausted.", &m.billingExhausted)
	m.writeGaugeMap(w, "nenya_billing_utilization_ratio",
		"Billing utilization ratio (0-100) by provider.", &m.billingUtilization)
	m.writeCounterMap(w, "nenya_billing_quota_fetch_total",
		"Total quota fetch requests by provider.", &m.billingQuotaFetch)
	m.writeCounterMap(w, "nenya_billing_quota_fetch_errors_total",
		"Total quota fetch errors by provider.", &m.billingQuotaFetchErrors)
	m.writeCounterMap(w, "nenya_billing_cost_limit_rejected_total",
		"Total requests rejected due to max_cost_per_request.", &m.billingCostLimitRejected)
	m.writeCounterMap(w, "nenya_billing_budget_limit_rejected_total",
		"Total requests rejected due to agent budget_limit_usd.", &m.billingBudgetLimitRejected)
}

func (m *Metrics) WritePrometheus(w io.Writer) {
	if m == nil {
		return
	}

	m.writeBillingCounters(w)
	m.writeSessionMetrics(w)

	m.writeBuildMetrics(w)
	m.writeCounterMap(w, "nenya_tokens_estimated_total",
		"Estimated token usage by direction, model, agent, and provider.", &m.tokens)
	m.writeCounterMap(w, "nenya_exchange_total",
		"Exchanged-credential operations by operation and outcome (issue d2e00e40).", &m.exchange)
	m.writeCounterMap(w, "nenya_upstream_requests_total",
		"Total upstream provider requests.", &m.reqTotal)
	m.writeCounterMap(w, "nenya_upstream_errors_total",
		"Total upstream provider errors by status code.", &m.errTotal)
	m.writeCounterMap(w, "nenya_http_requests_total",
		"Total HTTP requests by method, path, and status.", &m.httpTotal)

	m.writeHandlerPanics(w)
	m.writeRedactions(w)
	m.writePseudonym(w)
	m.writeInjectionMetrics(w)
	m.writeJudgments(w)
	m.writeSpotlighted(w)
	m.writeExfilDetections(w)
	m.writeToolEgress(w)
	m.writeInvisibleText(w)
	m.writePrivacyWaveCounters(w)
	m.writeCanaryCounters(w)
	m.writeInjectionMarkerEchoes(w)
	m.writePipelineMetrics(w)
	m.writeGuardCounters(w)
	m.writeCounterMap(w, "nenya_concurrency_rejected_total",
		"Total requests canceled while waiting for a concurrency slot.", &m.concurrencyRejected)
	m.writeCounterMap(w, "nenya_concurrency_limited_total",
		"Total upstream concurrency-limit rejections observed despite admission control.", &m.concurrencyLimited)
	m.writeCounterMap(w, "nenya_agent_cooldowns_total",
		"Total agent model cooldowns activated.", &m.cooldowns)
	m.writeCounterMap(w, "nenya_account_cooldowns_total",
		"Total plan/account-level cooldown charges (NENYA-490): a shared-quota fault stands the whole account — and, when mapped, its plan group — down across requests.", &m.accountCooldowns)
	m.writeCounterMap(w, "nenya_agent_targets_exhausted_total",
		"Total times all agent targets were exhausted.", &m.exhausted)
	m.writeCounterMap(w, "nenya_stream_blocked_total",
		"Total upstream streams killed by execution policy.", &m.streamBlocked)
	m.writeCounterMap(w, "nenya_client_stalled_total",
		"Total streaming clients evicted by the per-write stall deadline (stopped reading; NENYA-155).", &m.clientStalled)
	m.writeCounterMap(w, "nenya_stream_stalled_total",
		"Total upstream streams killed by idle timeout.", &m.streamStalled)
	m.writeCounterMap(w, "nenya_stream_interrupts_total",
		"Total upstream streams interrupted by timeout or network error.", &m.streamInterrupts)
	m.writeCounterMap(w, "nenya_tool_assembly_conflicts_total",
		"Total upstream tool-call gluing conflicts detected (distinct identities under one index).", &m.toolAssemblyConflicts)
	m.writeCounterMap(w, "nenya_empty_stream_total",
		"Total upstream streams that returned empty body.", &m.emptyStreams)
	m.writeCounterMap(w, "nenya_stream_continuations_total",
		"Total upstream stream continuations by outcome reason.", &m.streamContinuation)
	m.writeCounterMap(w, "nenya_stream_early_errors_total",
		"Total upstream error events at the head of an SSE stream by outcome.", &m.streamEarlyErrors)
	m.writeCounterMap(w, "nenya_stream_bootstrap_total",
		"Stream bootstrap buffering outcomes (flushed, overflow, rejected_failover, rejected_forwarded).", &m.streamBootstrap)
	m.writeHistogramMap(w, "nenya_stream_bootstrap_hold_seconds",
		"Time streaming requests held their bootstrap buffer before a decision.", &m.bootstrapHold)
	m.writeCounterMap(w, "nenya_backoff_increments_total",
		"Total backoff level increments by model.", &m.backoffIncrements)

	m.writeHistogramMap(w, "nenya_upstream_request_duration_seconds",
		"Upstream provider request duration in seconds.", &m.upstreamLatency)
	m.writeCounterMap(w, "nenya_slow_calls_total",
		"Total calls counted as circuit-breaker failures for exceeding the slow-call threshold (NENYA-153).", &m.slowCalls)
	m.writeHistogramMap(w, "nenya_ttft_seconds",
		"Time to the first effective output frame on streaming requests (NENYA-178).", &m.ttft)
	m.writeHistogramMap(w, "nenya_tpot_seconds",
		"Decode time per output token on completed streaming attempts (NENYA-492).", &m.tpot)
	m.writeHistogramMap(w, "nenya_concurrency_wait_seconds",
		"Time requests spent waiting for a per-model concurrency slot.", &m.concurrencyWait)
	m.writeGaugeMap(w, "nenya_concurrency_inflight",
		"Currently held concurrency slots per provider and model.", &m.concurrencyInflight)
	m.writeHistogramMap(w, "nenya_gateway_processing_duration_seconds",
		"Gateway processing time (before upstream) in seconds.", &m.gatewayProcess)
	m.writeInfraCounters(w)

	m.writeHistogramMap(w, "nenya_http_request_duration_seconds",
		"HTTP request duration in seconds.", &m.httpDur)

	m.writeServiceMetrics(w)

	// Prefix-cache token totals: these measure upstream prompt/prefix cache
	// token accounting (read/creation/miss), distinct from the response-cache
	// event counters above (exact/semantic cache hits and misses).
	m.writeCounterMap(w, "nenya_cache_read_tokens_total",
		"Prompt cache read tokens (served from upstream prefix cache) by model, agent, and provider.", &m.cacheReadTokens)
	m.writeCounterMap(w, "nenya_cache_creation_tokens_total",
		"Prompt cache creation tokens (newly written to upstream prefix cache) by model, agent, and provider.", &m.cacheCreationTokens)
	m.writeCounterMap(w, "nenya_cache_miss_tokens_total",
		"Prompt cache miss tokens (uncached input) by model, agent, and provider.", &m.cacheMissTokens)
	m.writeHistogramMap(w, "nenya_embedding_duration_seconds",
		"Embedding generation duration in seconds.", &m.embeddingDuration)
	m.writeCounterMap(w, "nenya_embedding_errors_total",
		"Total embedding generation errors.", &m.embeddingErrors)
	m.writeSemanticCacheGauge(w)
	m.writeCounterMap(w, "nenya_overflow_guard_triggers_total",
		"Total overflow guard triggers by location.", &m.overflowGuardTriggers)
	m.writeCounterMap(w, "nenya_cb_state_transitions_total",
		"Total circuit breaker state transitions.", &m.cbStateTransitions)
	m.writeCounterMap(w, "nenya_context_limit_errors_total",
		"Total context-length exceeded errors from upstream providers.", &m.contextLimitErrors)
	m.writeCounterMap(w, "nenya_summarization_retries_total",
		"Total retry attempts with summarized payload after context-limit errors.", &m.summarizationRetries)
	m.writeHistogramMap(w, "nenya_summarization_duration_seconds",
		"Summarization call duration in seconds.", &m.summarizationDuration)
	m.writeCounterMap(w, "nenya_param_reject_strips_total",
		"Parameters dropped by param-compat rules or the reject-retry safety net.", &m.paramRejectStrips)
	m.writeCounterMap(w, "nenya_param_reject_retries_total",
		"Strip-and-retry attempts after upstream parameter rejections.", &m.paramRejectRetries)
	m.writeCounterMap(w, "nenya_vendor_carves_total",
		"Vendor-bound continuation carves (encrypted reasoning content, thought signatures) on re-dispatch.", &m.vendorCarves)
	m.writeCounterMap(w, "nenya_error_kind_total",
		"Total structured errors by kind and provider.", &m.errorKinds)
	m.writeCounterMap(w, "nenya_cb_failures_total",
		"Total circuit breaker failures by key.", &m.cbFailures)
	m.writeCounterMap(w, "nenya_cb_successes_total",
		"Total circuit breaker successes by key.", &m.cbSuccesses)
	m.writeHistogramMap(w, "nenya_interceptor_duration_seconds",
		"Interceptor execution duration in seconds.", &m.interceptorDuration)
	m.writeCounterMap(w, "nenya_interceptor_applied_total",
		"Total interceptor applications by name.", &m.interceptorApplied)
	m.writeCounterMap(w, "nenya_interceptor_errors_total",
		"Total interceptor errors by name.", &m.interceptorErrors)
	m.writeCounterMap(w, "nenya_adapter_conversions_total",
		"Total adapter conversions by adapter and status.", &m.adapterConversions)
	m.writeCounterMap(w, "nenya_ollama_enrichment_total",
		"Total Ollama model enrichments by status.", &m.ollamaEnrichmentTotal)
	m.writeHistogramMap(w, "nenya_ollama_enrichment_duration_seconds",
		"Ollama enrichment duration in seconds.", &m.ollamaEnrichmentDuration)
	m.writeCounterMap(w, "nenya_account_selection_total",
		"Total account selection attempts by provider and status.", &m.accountSelection)
	// Note: Using writeCounterAtomic for a gauge metric. Prometheus doesn't
	// distinguish between counters and gauges for display purposes, and
	// this simplifies the implementation while maintaining correct semantics.
	m.writeCounterAtomic(w, "nenya_mcp_active_goroutines",
		"Current number of active MCP transport goroutines.", uint64(m.mcpActiveGoroutines.Load()))

	m.writeRateLimitMetrics(w)
	m.writeCooldownMetrics(w)
	m.writeCBStateMetrics(w)
}

func (m *Metrics) writeCounterMap(w io.Writer, name, help string, mmap *sync.Map) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	_, _ = fmt.Fprintf(w, "# TYPE %s counter\n", name)
	var entries []*labeledEntry
	mmap.Range(func(_, v interface{}) bool {
		entries = append(entries, v.(*labeledEntry))
		return true
	})
	sort.Slice(entries, func(i, j int) bool {
		return labelKey(entries[i].labels) < labelKey(entries[j].labels)
	})
	for _, e := range entries {
		_, _ = fmt.Fprintf(w, "%s%s %d\n", name, labelStr(e.labels), e.value.Load())
	}
}

// writeInfraCounters exports the standalone atomic infrastructure counters
// (Ollama summarization, secure-memory failures, drain-gate misuse) plus the
// per-provider discovery/retry/in-flight maps. Extracted from WritePrometheus
// to keep each writer under the funlen statement budget.
func (m *Metrics) writeInfraCounters(w io.Writer) {
	m.writeCounterAtomic(w, "nenya_ollama_summarized_bytes_total",
		"Total bytes sent to Ollama for summarization.", m.ollamaBytes.Load())
	m.writeCounterAtomic(w, "nenya_secure_mem_init_failures_total",
		"Total secure memory allocation failures.", m.secureMemInitFailures.Load())
	m.writeCounterAtomic(w, "nenya_secure_mem_seal_failures_total",
		"Total secure memory seal (mprotect) failures.", m.secureMemSealFailures.Load())
	m.writeCounterAtomic(w, "nenya_drain_unpaired_exits_total",
		"Total unpaired gateway exit attempts (a release closure invoked twice for one admission) — structural pairing makes these impossible through the API; any nonzero value signals internal misuse (NENYA-333).", m.drainUnpairedExits.Load())
	m.writeCounterMap(w, "nenya_model_discovery_total",
		"Total model discovery fetch attempts by provider (status: success = catalog fetched, empty or not; auth_failure = 401/403 rejected credential; error = any other failure).", &m.modelDiscovery)
	m.writeCounterMap(w, "nenya_non_chat_models_dropped_total",
		"Total model classifications that excluded a model from the chat catalog (non_chat_models), by provider (cumulative across discovery runs).", &m.nonChatDropped)
	m.writeCounterMap(w, "nenya_retries_total",
		"Total retry attempts by operation and provider.", &m.retryTotal)
	m.writeGaugeMap(w, "nenya_inflight_requests",
		"Current in-flight requests by model, agent, and provider.", &m.inflightReqs)
}

func (m *Metrics) writeCounterAtomic(w io.Writer, name, help string, value uint64) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	_, _ = fmt.Fprintf(w, "# TYPE %s counter\n", name)
	_, _ = fmt.Fprintf(w, "%s %d\n", name, value)
}

func (m *Metrics) writeGaugeMap(w io.Writer, name, help string, mmap *sync.Map) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	_, _ = fmt.Fprintf(w, "# TYPE %s gauge\n", name)
	var entries []*labeledEntry
	mmap.Range(func(_, v interface{}) bool {
		entries = append(entries, v.(*labeledEntry))
		return true
	})
	sort.Slice(entries, func(i, j int) bool {
		return labelKey(entries[i].labels) < labelKey(entries[j].labels)
	})
	for _, e := range entries {
		_, _ = fmt.Fprintf(w, "%s%s %d\n", name, labelStr(e.labels), e.value.Load())
	}
}

func (m *Metrics) writeHistogramMap(w io.Writer, name, help string, mmap *sync.Map) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	_, _ = fmt.Fprintf(w, "# TYPE %s histogram\n", name)
	var hists []*histogram
	mmap.Range(func(_, v interface{}) bool {
		hists = append(hists, v.(*histogram))
		return true
	})
	sort.Slice(hists, func(i, j int) bool {
		return labelKey(hists[i].labels) < labelKey(hists[j].labels)
	})
	for _, h := range hists {
		ls := labelStr(h.labels)
		if ls == "" {
			for i, bkt := range h.buckets {
				_, _ = fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", name, bkt, h.counts[i].Load())
			}
			_, _ = fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", name, h.count.Load())
			_, _ = fmt.Fprintf(w, "%s_sum %g\n", name, float64(h.sumNS.Load())/1e9)
			_, _ = fmt.Fprintf(w, "%s_count %d\n", name, h.count.Load())
		} else {
			labelSuffix := stripTrailingBrace(ls)
			for i, bkt := range h.buckets {
				_, _ = fmt.Fprintf(w, "%s_bucket%s,le=\"%g\"} %d\n", name, labelSuffix, bkt, h.counts[i].Load())
			}
			_, _ = fmt.Fprintf(w, "%s_bucket%s,le=\"+Inf\"} %d\n", name, labelSuffix, h.count.Load())
			_, _ = fmt.Fprintf(w, "%s_sum%s %g\n", name, ls, float64(h.sumNS.Load())/1e9)
			_, _ = fmt.Fprintf(w, "%s_count%s %d\n", name, ls, h.count.Load())
		}
	}
}

func (m *Metrics) writeBuildMetrics(w io.Writer) {
	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	fprintln("# HELP nenya_build_info Nenya gateway build information.")
	fprintln("# TYPE nenya_build_info gauge")
	fprintln(`nenya_build_info{version="%s",go_version="%s"} 1`, version.Version, runtime.Version())

	fprintln("# HELP nenya_uptime_seconds Gateway uptime in seconds.")
	fprintln("# TYPE nenya_uptime_seconds gauge")
	fprintln("nenya_uptime_seconds %g", time.Since(m.startTime).Seconds())

	fprintln("# HELP nenya_go_goroutines Number of running goroutines.")
	fprintln("# TYPE nenya_go_goroutines gauge")
	fprintln("nenya_go_goroutines %d", runtime.NumGoroutine())
}

func (m *Metrics) writeSemanticCacheGauge(w io.Writer) {
	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	fprintln("# HELP nenya_semantic_cache_entries Current number of entries in semantic cache.")
	fprintln("# TYPE nenya_semantic_cache_entries gauge")
	fprintln("nenya_semantic_cache_entries %d", m.semanticCacheEntries.Load())
}

func (m *Metrics) writeSessionActiveGauge(w io.Writer) {
	if m.SessionActive == nil {
		return
	}
	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
	fprintln("# HELP nenya_session_active Number of active session pins (non-expired).")
	fprintln("# TYPE nenya_session_active gauge")
	fprintln("nenya_session_active %d", m.SessionActive())
}

func (m *Metrics) writeSessionMetrics(w io.Writer) {
	m.writeCounterMap(w, "nenya_session_pin_changes_total",
		"Total session routing pin changes by reason.", &m.sessionPinChanges)
	m.writeSessionActiveGauge(w)
}

// writeServiceMetrics writes the MCP, auth, and cache metrics in one block.
func (m *Metrics) writeServiceMetrics(w io.Writer) {
	m.writeCounterMap(w, "nenya_mcp_tool_calls_total",
		"Total MCP tool call executions.", &m.mcpToolCallsTotal)
	m.writeCounterMap(w, "nenya_mcp_unavailable_total",
		"Requests refused because an MCP server is unusable for a credential reason.", &m.mcpUnavailableTotal)
	m.writeCounterMap(w, "nenya_mcp_credential_rejections_total",
		"Runtime MCP credential rejections (401/403) that took a server out of service.", &m.mcpCredentialRejections)
	m.writeHistogramMap(w, "nenya_mcp_tool_call_duration_seconds",
		"MCP tool call duration in seconds.", &m.mcpToolCallDuration)
	m.writeCounterMap(w, "nenya_mcp_auto_search_total",
		"Total MCP auto-search attempts by outcome.", &m.mcpAutoSearchTotal)
	m.writeCounterMap(w, "nenya_mcp_auto_save_total",
		"Total MCP auto-save attempts by outcome.", &m.mcpAutoSaveTotal)
	m.writeCounterMap(w, "nenya_mcp_loop_iterations_total",
		"Total MCP multi-turn loop iterations.", &m.mcpLoopIterations)
	m.writeHistogramMap(w, "nenya_mcp_loop_duration_seconds",
		"Total MCP multi-turn loop duration in seconds.", &m.mcpLoopDuration)
	m.writeGaugeMap(w, "nenya_mcp_server_ready",
		"MCP server readiness (1=ready, 0=not ready).", &m.mcpServerReady)
	m.writeCounterMap(w, "nenya_auth_success_total",
		"Total successful authentications by type and key name.", &m.authSuccess)
	m.writeCounterMap(w, "nenya_auth_failure_total",
		"Total failed authentication attempts by type.", &m.authFailure)
	m.writeCounterMap(w, "nenya_auth_denials_total",
		"Total authorized requests denied by RBAC policy.", &m.authDenials)
	m.writeCounterMap(w, "nenya_cache_hit_total",
		"Total cache hits by cache type.", &m.cacheHit)
	m.writeCounterMap(w, "nenya_cache_miss_total",
		"Total cache misses by cache type.", &m.cacheMiss)
}

func (m *Metrics) writeRateLimitMetrics(w io.Writer) {
	if m.RateLimits == nil {
		return
	}

	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	fprintln("# HELP nenya_ratelimit_rpm_available Current RPM bucket available.")
	fprintln("# TYPE nenya_ratelimit_rpm_available gauge")
	fprintln("# HELP nenya_ratelimit_tpm_available Current TPM bucket available.")
	fprintln("# TYPE nenya_ratelimit_tpm_available gauge")

	for host, rl := range m.RateLimits() {
		fprintln(`nenya_ratelimit_rpm_available{host="%s"} %g`, host, rl.RPM)
		fprintln(`nenya_ratelimit_tpm_available{host="%s"} %g`, host, rl.TPM)
	}
}

func (m *Metrics) writeCooldownMetrics(w io.Writer) {
	if m.Cooldowns == nil {
		return
	}

	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	active := m.Cooldowns()
	fprintln("# HELP nenya_agent_active_cooldowns Number of currently active model cooldowns.")
	fprintln("# TYPE nenya_agent_active_cooldowns gauge")
	fprintln("nenya_agent_active_cooldowns %d", active)
}

func (m *Metrics) writeCBStateMetrics(w io.Writer) {
	if m.CBStates == nil {
		return
	}

	fprintln := func(format string, args ...interface{}) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	fprintln("# HELP nenya_cb_state Circuit breaker state per model key.")
	fprintln("# TYPE nenya_cb_state gauge")

	states := m.CBStates()
	keys := make([]string, 0, len(states))
	for k := range states {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		stateVal := 0
		switch states[key] {
		case "open":
			stateVal = 1
		case "half_open":
			stateVal = 2
		}
		fprintln(`nenya_cb_state{key="%s",state="%s"} %d`, key, states[key], stateVal)
	}
}

// stripTrailingBrace removes the trailing '}' from a label string,
// used for constructing Prometheus bucket labels.
// Example: {model="gpt-4"} -> {model="gpt-4"
func stripTrailingBrace(s string) string {
	if s == "" {
		return ""
	}
	return s[:len(s)-1]
}
