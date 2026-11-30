package pipeline

import (
	"context"
	"sync"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pseudonym"
)

// PseudonymInterceptor performs reversible declared-term pseudonymization
// on request message text (NENYA-357): every declared term is replaced
// with its deterministic pseudonym before dispatch, so the model never
// sees the real values while the conversation stays coherent. Restoration
// to the declared terms happens on the response path (the derived mapping
// the proxy arms the egress guard with) — the interceptor is the
// request-side half.
//
// Priority: 11 — after Tier-0 redaction, before spotlighting: redaction
// must scrub secrets before anything else reasons about the text, and the
// pseudonym patch must land before any stage that could summarize,
// spotlight, or forward the raw values.
type PseudonymInterceptor struct {
	name     string
	priority int
	enabled  bool
	table    *pseudonym.Table
	patcher  *pseudonym.Patcher
	// cloaker is the C050 stem cloaker (nil = the feature is off and the
	// stage costs nothing). Set after construction via SetCodeCloaker.
	cloaker *StemCloaker
	// patchMu serializes Patch calls: the shared patcher accumulates its
	// occurrence mapping across requests, and the map write is not
	// concurrent-safe. Patching is fast (one fused regex pass), so
	// contention is negligible; correctness beats a per-request patcher
	// recompiling the table regexes on every chat request.
	patchMu sync.Mutex
	metrics *infra.Metrics
}

// NewPseudonymInterceptor creates the request-side pseudonymizer. The
// table must be non-empty for the interceptor to handle anything (the
// config boundary enforces at least one term when enabled). The metrics
// receiver is nil-safe. The salt scopes the pseudonym space: the same
// salt derives byte-identical pseudonyms across restarts (restore
// continuity needs no persistent store), a rotated salt re-keys every
// pseudonym (and, measured in the C010 spike, busts the upstream prompt
// cache completely).
func NewPseudonymInterceptor(table *pseudonym.Table, salt []byte, metrics *infra.Metrics) *PseudonymInterceptor {
	if table == nil {
		// Code-cloak-only wiring (C050): no declared terms, but the salt
		// still scopes the cloak space.
		table = pseudonym.NewTable(nil)
	}
	return &PseudonymInterceptor{
		name:     "pseudonym",
		priority: 11,
		enabled:  len(table.Terms()) > 0,
		table:    table,
		patcher:  pseudonym.NewPatcher(table, salt),
		metrics:  metrics,
	}
}

// SetCodeCloaker arms the C050 Go identifier-stem cloak stage (NENYA-360).
// A nil cloaker disables the stage. Called at chain assembly time, before
// the interceptor serves.
func (p *PseudonymInterceptor) SetCodeCloaker(c *StemCloaker) {
	p.cloaker = c
	if c != nil {
		p.enabled = true
	}
}

func (p *PseudonymInterceptor) Name() string  { return p.name }
func (p *PseudonymInterceptor) Priority() int { return p.priority }

// Strict implements StrictInterceptor: pseudonymization is a security
// surface — an operational failure must not forward the declared real
// values upstream.
func (p *PseudonymInterceptor) Strict() bool { return true }

// deterministicSecurity marks pseudonymization for the MCP loop's rescan
// subset: appended tool results are request text, and a tool result
// carrying a declared term must reach the model no more raw than the
// client's own history does.
func (p *PseudonymInterceptor) deterministicSecurity() {}

// CanHandle reports whether the interceptor should run: enabled (a
// non-empty table), with parsed messages present. The probe does not
// depend on message content — the single fused pass inside Process is the
// only scan.
func (p *PseudonymInterceptor) CanHandle(_ context.Context, req *InterceptRequest) bool {
	return p.enabled && len(req.Messages) > 0
}

// Process patches declared terms in message text and cloaks Go identifier
// stems in Go code surfaces (C050, when the code cloaker is armed).
// Mutations are applied in place, preserving the payload's original
// []interface{} message slice type for downstream consumers.
//
// Surfaces: message body text (system/user/assistant/tool content) takes
// the flat declared-term pass; tool-call arguments decode as JSON and
// every string value takes the declared patch plus — when the value reads
// as Go source — the identifier-stem cloak, re-encoding canonically when
// changed (the C020 flat-args boundary closes for decode-re-encodeable
// JSON; non-JSON arguments degrade to the flat declared patch). Go
// identifier tokens inside Go surfaces are owned by the cloak (identifier
// shapes preserved); declared terms own prose, comments, and literals.
func (p *PseudonymInterceptor) Process(_ context.Context, req *InterceptRequest) (*InterceptResult, error) {
	patched := 0
	modified := false
	// The declared walker's arguments fn stays a no-op: the C050 stage
	// owns the arguments surface (decode/re-encode — flat matching would
	// corrupt JSON structure the way it would break code).
	noop := func(content string) string { return content }
	patch := func(content string) string {
		res := p.patcher.Patch(content)
		patched += res.Stats.Patched
		return res.Text
	}
	// The shared patcher's occurrence-mapping accumulation is not
	// concurrent-safe: serialize the walk (fast — one fused regex pass).
	// Defer the unlock: a panic mid-walk must not deadlock every later
	// request on a gateway-lifetime mutex.
	p.patchMu.Lock()
	defer p.patchMu.Unlock()
	// C050 stage: cloak project-specific identifier stems in Go code
	// surfaces before the declared-term pass — the cloak owns identifier
	// tokens (rendered in identifier-safe shapes); the declared pass owns
	// prose, comments, and string-literal occurrences. The arguments
	// surface (decode/re-encode with the declared patch on string values)
	// runs regardless of the cloak being armed; the emitted renderings
	// ride req.StemMapping to the response path.
	var sess *cloakSession
	if p.cloaker != nil {
		if req.StemMapping == nil {
			req.StemMapping = map[string]string{}
		}
		sess = p.cloaker.newSession(req.StemMapping)
	}
	for _, msg := range req.Messages {
		cloakedSubs, declaredSubs, err := processMessageCodeAndArgs(msg, sess, patch)
		if err != nil {
			return nil, err
		}
		patched += declaredSubs
		if cloakedSubs > 0 {
			p.metrics.RecordCloakStems(cloakedSubs)
		}
		if cloakedSubs > 0 || declaredSubs > 0 {
			modified = true
		}
	}
	for _, msg := range req.Messages {
		if WalkMessageTextArgs(msg, patch, noop) {
			modified = true
		}
	}
	if !modified {
		return &InterceptResult{Payload: req.Payload, Skip: true}, nil
	}
	p.metrics.RecordPseudonymTermsPatched(patched)
	return &InterceptResult{
		Payload:   req.Payload,
		Truncated: true,
		Reason:    "pseudonymized",
	}, nil
}
