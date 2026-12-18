package stream

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/pipeline"
)

// exfilStripPlaceholder replaces a stripped markdown image/link or bare
// URL when the egress guard runs in strip mode.
const exfilStripPlaceholder = "[NENYA: EXFIL LINK REMOVED]"

// exfilQueryEntropyBits is the Shannon-entropy threshold (bits/char)
// above which a query string is treated as smuggled data. Encoded
// payloads (base64/hex) measure 5.5-6.5; human query text stays under 4.5.
const exfilQueryEntropyBits = 5.0

// exfilMinEntropyQueryChars is the minimum query length for entropy
// evaluation: shorter queries produce too much noise.
const exfilMinEntropyQueryChars = 16

// exfilMaxTrackedURLs bounds the verdict memo per stream. Beyond the
// cap, new URLs bypass memoization (they are still evaluated and
// enforced; only the duplicate-suppression guarantee is lost).
const exfilMaxTrackedURLs = 4096

// exfilWindowRunes is the sliding-window size for straddling-construct
// detection (matches the StreamFilter default).
const exfilWindowRunes = 4096

// Exfil violation reasons (metric label values).
const (
	exfilReasonScheme         = "scheme"
	exfilReasonIPLiteral      = "ip_literal"
	exfilReasonPrivateHost    = "private_host"
	exfilReasonPrivateIP      = "private_ip"
	exfilReasonHostNotAllowed = "host_not_allowed"
	exfilReasonQueryLength    = "query_length"
	exfilReasonQueryEntropy   = "query_entropy"
	// exfilReasonDNSUnresolvable (NENYA-354, optional dns_check): the
	// hostname failed to resolve within the configured timeout — a
	// fabricated host.
	exfilReasonDNSUnresolvable = "dns_unresolvable"
)

// Markdown image ![alt](url) and link [text](url) constructs, plus bare
// http(s) URLs. The markdown URL group forbids whitespace and the closing
// paren; bare URLs end at whitespace or a markdown/HTML delimiter.
var (
	// markdownLinkRe matches both [text](url) and ![alt](url) forms: the
	// optional "!" is group 1, the URL group 2.
	markdownLinkRe = regexp.MustCompile(`(!?)\[[^\]]*\]\(([^)\s]+)[^)]*\)`)
	bareURLRe      = regexp.MustCompile(`(?i)https?://[^\s)\]>"'<>]+`)
)

// ExfilGuard applies deterministic URL policy to model output (markdown
// images/links and bare http(s) URLs) on the response path: the third
// leg of the lethal trifecta that neither client covers. It keeps a
// rune window over the stream (same mechanism as StreamFilter) so
// constructs split across SSE delta chunks are evaluated once complete;
// the whitespace-free tail that could still grow into a construct is
// withheld (NENYA-205) and re-evaluated prepended to the next delta, so
// a construct split across any chunking is spliced whole; Flush emits
// the held tail at stream end. Instances are per-response and not safe
// for concurrent use.
type ExfilGuard struct {
	action          string // config.ExfilAction* value
	allowedHosts    []string
	maxQueryChars   int
	allowIPLiterals bool

	// Identity screen (aff26600): cataloged prompt-carried session
	// identity markers screened on output surfaces. Set per request via
	// SetIdentityScreen (the guard is constructed fresh per call).
	identityMarkers []string
	identityAction  string
	// identityReported dedupes the one-time per-marker detection report.
	identityReported map[string]bool

	// DNS-reachability check (NENYA-354, optional, default off): when
	// enabled, a hostname that fails to resolve within dnsTimeout is
	// flagged `dns_unresolvable` (fabricated host). resolveHost is the
	// seam the tests stub; production uses net.DefaultResolver. The
	// lookup context is bounded ONLY by dnsTimeout (Background-derived):
	// the guard's evaluation methods carry no request context, and a
	// bounded fire-and-forget probe is the documented allowance.
	dnsEnabled  bool
	dnsTimeout  time.Duration
	resolveHost func(ctx context.Context, host string) ([]string, error)
	// dnsMemo caches per-HOST verdicts ("" = resolved) so N unique URLs
	// on one host cost one resolution; bounded like the URL memo.
	dnsMemo map[string]string

	// windows are PER SURFACE KEY (NENYA-427): a shared window would
	// concatenate a reasoning-held URL directly against answer text, so
	// a scanner span "crossing the chunk boundary" fuses the two
	// channels' text into one spliced placeholder on the answer frame.
	// Each key's rolling window carries only its own channel's bytes.
	windows    map[string]*exfilWindow
	windowSize int
	// memo caches URL verdicts ("" = passed) so a construct straddling
	// chunks is evaluated exactly once; violations are re-spliced on
	// every occurrence without re-counting metrics.
	memo map[string]string

	metrics *infra.Metrics

	// pending holds the withheld whitespace-free tails (NENYA-205) PER
	// SURFACE KEY (NENYA-427): text that could still grow into a URL
	// construct, bucketed by the model-text field it arrived on. A tail
	// withheld from reasoning_content must never merge into a content
	// (answer) delta or flush there — the channels are distinct client
	// surfaces, so a cross-surface merge leaks one channel's text into
	// the other. Always a suffix of the window and bounded by the window
	// size (holdCut's force floor). pendingOrder preserves first-hold
	// order for a deterministic terminal drain.
	pending      map[string][]rune
	pendingOrder []string
	// drained is set by Flush: the stream is ending, FilterContent must
	// not re-hold (the synthetic flush chunk re-enters it).
	drained bool

	blocked       bool
	blockedReason string

	// urlPolicyDisabled (NENYA-357 pseudonym-only mode): the guard serves
	// purely as the hold-back engine for split pseudonym restoration — no
	// URL targets are extracted or evaluated, so no egress detections are
	// counted and nothing is stripped or blocked. The hold/flush machinery
	// (which keeps whitespace-free runs whole across deltas) still runs.
	urlPolicyDisabled bool

	// pseudonymRestore (NENYA-357): the DERIVED pseudonym -> canonical
	// term replacement armed by the proxy when pseudonymization is on.
	// Composed FIRST in FilterContent — on the merged fresh, where a
	// pseudonym split across deltas is whole — so every downstream stage
	// (window, URL policy, hold, splice) evaluates the text the client
	// will receive, and at Flush for the held tail. The pending tail is
	// whitespace-free-run-whole, so whole pseudonyms are guaranteed except
	// across a force-floor split (a pseudonym spanning the window-size
	// floor of a longer whitespace-free run): such a head slips through
	// un-restored — a cosmetic loss (the pseudonym shape reaches the
	// client), never a real-value leak (real values never went upstream).
	pseudonymRestore *strings.Replacer
	pseudonymMapping map[string]string
	// pseudonymCountRe counts occurrences of the armed mapping keys in
	// ONE regexp pass per delta (C050: a cloak-enabled conversation can
	// carry thousands of renderings — one pass replaces the per-key
	// strings.Count loop, which was acceptable only at declared-term
	// counts; the counting feeds the restored counter and the early-out,
	// never the replacement itself).
	pseudonymCountRe *regexp.Regexp
}

// NewExfilGuard builds an egress guard from the effective config. The
// metrics receiver is nil-safe.
func NewExfilGuard(cfg config.ExfilGuardConfig, metrics *infra.Metrics) *ExfilGuard {
	action := cfg.Action
	if action == "" {
		action = config.ExfilActionLog
	}
	maxQueryChars := cfg.MaxQueryChars
	if maxQueryChars <= 0 {
		// Zero and negatives (rejected at the config boundary) fall back
		// to the default so direct construction cannot disable the check.
		maxQueryChars = config.DefaultExfilMaxQueryChars
	}
	allowIPLiterals := cfg.AllowIPLiterals != nil && *cfg.AllowIPLiterals
	hosts := make([]string, 0, len(cfg.AllowedHosts))
	for _, h := range cfg.AllowedHosts {
		// The same normalization the URL host gets (lowercase, every trailing
		// dot, IPv6 zone), so an entry cannot fail to match by spelling.
		hosts = append(hosts, netutil.NormalizeHost(h))
	}
	return &ExfilGuard{
		action:          action,
		allowedHosts:    hosts,
		maxQueryChars:   maxQueryChars,
		allowIPLiterals: allowIPLiterals,
		dnsEnabled:      cfg.EffectiveDNSCheckEnabled(),
		dnsTimeout:      cfg.DNSCheck.EffectiveTimeout(),
		resolveHost: func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		},
		windowSize: exfilWindowRunes,
		memo:       make(map[string]string),
		dnsMemo:    make(map[string]string),
		metrics:    metrics,
	}
}

// SetPseudonymRestore arms the guard with the derived pseudonym ->
// canonical-term map (NENYA-357), merged with the request-scoped C050
// stem renderings by the caller. A nil or empty map arms nothing (the
// guard behaves exactly as before). Called at construction time by the
// proxy wiring; the guard serves one request, so no synchronization is
// needed beyond the caller's assembly.
func (g *ExfilGuard) SetPseudonymRestore(mapping map[string]string) {
	if len(mapping) == 0 {
		return
	}
	pairs := make([]string, 0, len(mapping)*2)
	alternatives := make([]string, 0, len(mapping))
	for pseudo, canonical := range mapping {
		pairs = append(pairs, pseudo, canonical)
		alternatives = append(alternatives, regexp.QuoteMeta(pseudo))
	}
	g.pseudonymRestore = strings.NewReplacer(pairs...)
	g.pseudonymMapping = mapping
	// The alternation is anchored on the key shapes (pseudonyms and cloak
	// renderings are long distinctive tokens); RE2 stays linear in the
	// text regardless of the key count. Below a small key count the
	// per-key strings.Count loop is cheaper than compiling — the declared
	// map alone never justifies the alternation. Recompile cost is
	// per-arm (one fresh guard per request/attempt; the MCP buffered loop
	// builds one per round, bounded by max_iterations).
	if len(mapping) > countAlternationMinKeys {
		if re, err := regexp.Compile(`(?:` + strings.Join(alternatives, "|") + `)`); err == nil {
			g.pseudonymCountRe = re
		}
	}
}

// countAlternationMinKeys is the armed-key count above which the counting
// regexp alternation beats the per-key strings.Count loop.
const countAlternationMinKeys = 16

// restorePseudonyms rewrites armed pseudonyms to their canonical terms,
// counting occurrences into the metrics receiver. Text without known
// pseudonyms passes through untouched. Cost note: the occurrence count is
// ONE regexp alternation pass per delta over the armed keys when the map
// is large (the C050 stem renderings can reach thousands — the original
// per-key strings.Count loop scaled O(keys × delta) and was acceptable
// only at declared-term counts), and the per-key loop below the same
// threshold. SEMANTICS of the two counters differ and the difference is
// METRIC-ONLY (the replacement itself is always the single Replacer
// pass): per-key strings.Count counts substring occurrences, including
// ones nested inside a longer armed key (a prefixed rendering containing
// its stem's core rendering counts twice), while the alternation counts
// non-overlapping regexp matches. The alternation therefore UNDER-reports
// against the old counter on nested renderings — the same accepted
// label-delta-skew family the C020 counting documents, never a
// restoration loss (prefix-shadowing replacement is output-neutral for
// affixed/prefixed renderings because the restored text of a prefixed
// rendering equals the restored core plus the prefix). The RUNTIME
// restore deliberately uses strings.Replacer over the map (zero
// per-request setup, no cross-package import); the package's own
// Restorer (restorer.go) remains the harness's run-mapping tool — the
// two must stay semantics-equivalent (single-pass, longest-span-safe
// replacement), so a change to one is a change to the other.
func (g *ExfilGuard) restorePseudonyms(text string) string {
	if g.pseudonymRestore == nil {
		return text
	}
	restored := 0
	if g.pseudonymCountRe != nil {
		restored = len(g.pseudonymCountRe.FindAllString(text, -1))
	} else {
		for pseudo := range g.pseudonymMapping {
			restored += strings.Count(text, pseudo)
		}
	}
	if restored == 0 {
		return text
	}
	g.metrics.RecordPseudonymRestored(restored)
	return g.pseudonymRestore.Replace(text)
}

// DisableURLPolicy turns the guard into a pure hold-back engine (NENYA-357
// pseudonym-only mode): no URL targets are extracted or evaluated — no
// egress detections counted, nothing stripped or blocked — while the
// hold/flush machinery keeps pseudonym restoration split-safe.
// SetIdentityScreen arms the guard with the request's cataloged
// identity markers (aff26600). action is the resolved IdentityScreen
// action (log | strip). Empty markers leave the screen disarmed.
func (g *ExfilGuard) SetIdentityScreen(markers []string, action string) {
	if len(markers) == 0 {
		return
	}
	// Strip is LIVE on streams (4f045b72): scanIdentity appends marker
	// spans and the hold/splice machinery handles chunk-boundary removal —
	// the same cross-round discipline the URL spans are pinned under (the
	// naive pre-scaffolding strip corrupted with a double-splice and a
	// fragment leak; the span path replaced it and is pinned:
	// TestIdentityScreenStripStripsOnStreams drives the split-marker
	// corruption scenario).
	g.identityMarkers = markers
	g.identityAction = action
}

func (g *ExfilGuard) DisableURLPolicy() { g.urlPolicyDisabled = true }

// FilterContent evaluates one SSE delta against the policy on the
// UNNAMED surface bucket: the legacy single-surface entry point used by
// the buffered MCP replay and the tool-args guard, whose streams never
// switch model-text fields. It returns the client-visible content for
// this delta, the resulting filter action (Pass, Redact for strip,
// Block), and the violation reason. The return can be SHORTER than the
// input on every action: the whitespace-free tail that could still grow
// into a URL construct is withheld (NENYA-205) and re-evaluated
// prepended to the next delta OF THE SAME BUCKET. Callers must apply
// the return even on Pass. In log mode content passes modulo the hold;
// in block mode the first violation flips the guard permanently
// (subsequent calls keep returning Block; on Block the INPUT is
// returned and callers suppress the frame entirely — the return must
// not be delivered). Flush drains this bucket at stream end; the
// streaming reader uses FilterContentOn + FlushAll (NENYA-427).
func (g *ExfilGuard) FilterContent(content string) (string, FilterAction, string) {
	return g.FilterContentOn("", content)
}

// FilterContentOn is FilterContent for one NAMED surface bucket
// (NENYA-427): the withheld tail is held per key and re-evaluated
// prepended to the NEXT DELTA OF THAT BUCKET, so a construct split
// across any chunking of one surface is spliced whole instead of
// streaming its head — and never crosses into another surface's
// channel. The key is the model-text field, qualified with the
// repeated element's wire index when the chunk carries one
// (exfilBucketKey, NENYA-457 review) — every choice / candidate /
// content block guards as its own stream, so a held tail from
// choices[1] can never land on choices[0]'s next delta.
func (g *ExfilGuard) FilterContentOn(key, content string) (string, FilterAction, string) {
	if g.drained {
		// Flush already ran: the stream is ending and nothing more is
		// evaluated. The terminal flush re-enters this path with its own
		// synthetic chunk, which must pass through unmodified.
		return content, ActionPass, ""
	}
	if g.blocked {
		return content, ActionBlock, g.blockedReason
	}
	if content == "" {
		return content, ActionPass, ""
	}

	if g.pending == nil {
		g.pending = make(map[string][]rune)
	}
	pendingStr := string(g.pending[key])
	fresh := pendingStr + content
	g.pending[key] = nil
	// The pseudonym restore (NENYA-357) composes FIRST, on the merged
	// fresh: pending + content is contiguous, so a pseudonym split across
	// deltas is whole here, and every downstream stage — window, URL
	// policy, hold, splice — evaluates the text the client will receive.
	// The window must stay a byte-suffix of the evaluated text, so the
	// delta's restored contribution is computed by slicing the restored
	// fresh at the restored pending head's length (the head is already in
	// the window from its arrival round).
	windowAppend := content
	if g.pseudonymRestore != nil {
		if restored := g.restorePseudonyms(fresh); restored != fresh {
			headLen := len(g.restorePseudonyms(pendingStr))
			if headLen > len(restored) {
				// A cross-boundary match shrank the text below the
				// restored head's length: contribute nothing to the
				// window this round (the span clip tolerates a window
				// longer than fresh — start clamps to 0).
				headLen = len(restored)
			}
			windowAppend = restored[headLen:]
			fresh = restored
		}
	}

	// Only the NEW bytes join the window: the held tail was absorbed on
	// arrival (it is a suffix of the window — holdCut bounds it by the
	// window size), so appending fresh would duplicate it.
	if g.windows == nil {
		g.windows = make(map[string]*exfilWindow)
	}
	w := g.windows[key]
	if w == nil {
		w = &exfilWindow{}
		g.windows[key] = w
	}
	w.n = AppendRuneWindow(&w.window, &w.n, g.windowSize, windowAppend)
	windowStr := string(w.window)
	// Byte offset of fresh's start inside windowStr: the window head
	// before fresh is already-emitted text. Negative when the chunk
	// exceeded the window (windowStr is a strict suffix of fresh): the
	// value is the true offset of the window start, and
	// span-prevWindowBytes maps window coordinates into fresh coordinates
	// correctly. Do NOT clamp to zero.
	prevWindowBytes := len(windowStr) - len(fresh)

	// NENYA-457 gap 5: a single delta larger than the window evicts its
	// own head — spans lying entirely in the evicted region are invisible
	// to the window scan and would ride out with the emitted prefix. For
	// an oversized fresh, scan the FULL text instead (same fresh
	// coordinate space scanWindow already returns; the padding byte stands
	// in for the terminator exactly as in InspectFull, and a complete
	// construct is counted on the one round that makes it complete).
	var spans []windowSpan
	var reason string
	// Boundary note (NENYA-457 review): the canary watcher treats a delta
	// of EXACTLY window runes as oversized (>=) — its classification runs
	// over the full text either way, so the operator costs nothing —
	// while the guard scans full text only on STRICT eviction (>): at
	// exactly windowSize the window retains every fresh byte and the
	// offset-mapped scan is already complete. Same eviction concept,
	// different window geometries.
	if runeLen(fresh) > g.windowSize {
		spans, reason = g.scanWindow(fresh+" ", 0, len(fresh))
	} else {
		spans, reason = g.scanWindow(windowStr, prevWindowBytes, len(fresh))
	}
	if g.blocked {
		return content, ActionBlock, reason
	}

	cut := holdCut(fresh, spans, g.windowSize)
	if len(spans) == 0 {
		// The prefix-hold tightens only when no URL spans are present: a
		// holdback below a URL span's start would double-splice the region
		// (aff26600). Accepted edge (probed, 4f045b72 round 1): a split
		// marker COMPLETING after a URL-span round is skipped whole by the
		// retention guard — the full marker passes with NO detection
		// metric (identical in log mode; strip worsens nothing).
		cut = identityPrefixHoldCut(cut, fresh, g.identityMarkers)
	}
	g.holdPending(key, []rune(fresh[cut:]))
	emit := fresh[:cut]
	if len(spans) > 0 {
		emit = spliceSpans(emit, clipSpansWithin(spans, cut), exfilStripPlaceholder)
	}
	if len(spans) == 0 {
		// Log mode (or nothing strippable): the proven-complete prefix
		// passes untouched, the reason carries the violation for
		// observability.
		return emit, ActionPass, reason
	}
	return emit, ActionRedact, reason
}

// Flush drains the UNNAMED surface bucket's withheld tail at stream end
// (NENYA-205): the legacy single-surface drain used by FlushExfilHeldFrame
// (the buffered MCP replay — its stream never switches model-text fields).
// The streaming reader drains every surface bucket with FlushAll
// (NENYA-427). After Flush the guard is drained: FilterContent passes
// content through untouched. A blocked guard returns the tail with
// ActionBlock — callers suppress blocked content, so nothing held can
// outlive a block.
func (g *ExfilGuard) Flush() (string, FilterAction) {
	if g.drained {
		return "", ActionPass
	}
	g.drained = true
	return g.drainTail("")
}

// HeldTail carries one surface bucket's terminal flush (NENYA-427): the
// key names the model-text surface the tail was withheld from, and the
// caller must synthesize the flush frame in THAT surface's wire shape.
type HeldTail struct {
	Key    string
	Tail   string
	Action FilterAction
}

// FlushAll drains EVERY surface bucket in first-hold order (the
// streaming reader's terminal drain, NENYA-427): each tail is emitted on
// its own surface's channel by the caller, never merged across
// surfaces. After FlushAll the guard is drained (Rearm re-enables
// filtering). A blocked guard returns each tail with ActionBlock —
// callers suppress blocked tails, so nothing held can outlive a block.
func (g *ExfilGuard) FlushAll() []HeldTail {
	if g.drained {
		return nil
	}
	g.drained = true
	var out []HeldTail
	for _, key := range g.pendingOrder {
		tail, action := g.drainTail(key)
		if tail == "" {
			continue
		}
		out = append(out, HeldTail{Key: key, Tail: tail, Action: action})
	}
	return out
}

// drainTail emits one surface bucket's held tail at stream end: the hold
// can no longer grow, so the tail is final. A bare URL running to the
// very end of the stream has no in-band terminator; it is evaluated with
// EOF standing in for one (the padding byte never joins the output).
func (g *ExfilGuard) drainTail(key string) (string, FilterAction) {
	out := string(g.pending[key])
	delete(g.pending, key)
	if out == "" {
		return "", ActionPass
	}
	if g.blocked {
		return out, ActionBlock
	}
	// The held tail is client-visible text: restore it before the
	// EOF-terminated URL evaluation, matching FilterContent's order —
	// the policy sees the restored text (NENYA-357).
	if g.pseudonymRestore != nil {
		out = g.restorePseudonyms(out)
	}
	// The window is `out` itself plus a padding byte standing in for the
	// URL terminator; prevWindowBytes is 0 because EVERY byte of out is
	// fresh content at Flush (a nonzero value shifts every span left and
	// lets the construct's final byte escape the placeholder — AUD-03).
	spans, _ := g.scanWindow(out+" ", 0, len(out))
	if g.blocked {
		// The EOF-terminated evaluation flipped the guard: the tail is
		// the violating construct — never deliver it.
		return "", ActionBlock
	}
	if len(spans) == 0 {
		return out, ActionPass
	}
	return spliceSpans(out, spans, exfilStripPlaceholder), ActionRedact
}

// holdPending arms the withheld tail on its surface bucket, recording
// first-hold order for the terminal drain (NENYA-427). The order check
// scans pendingOrder — NOT the map: FilterContentOn's merge step assigns
// nil into the key (creating the entry) on every delta, so map presence
// never means "held before".
func (g *ExfilGuard) holdPending(key string, tail []rune) {
	if len(tail) == 0 {
		return
	}
	if g.pending == nil {
		g.pending = make(map[string][]rune)
	}
	for _, seen := range g.pendingOrder {
		if seen == key {
			g.pending[key] = tail
			return
		}
	}
	g.pendingOrder = append(g.pendingOrder, key)
	g.pending[key] = tail
}

// Rearm re-enables content filtering after a Flush (NENYA-205/AUD-02). The
// pre-terminal drain composes the held tail while the stream may continue,
// so the drained pass-through must not become a permanent egress bypass: a
// spoofed mid-stream message_stop drains what is held at that instant and
// every later chunk is filtered again. The composition itself stays
// pass-through — Rearm runs only after the synthetic frame has been built.
func (g *ExfilGuard) Rearm() {
	g.drained = false
}

// exfilWindow is one surface bucket's rolling scanner context: the
// recent bytes of ONE model-text channel (NENYA-427).
type exfilWindow struct {
	window []rune
	n      int
}

// holdCut returns the byte offset in fresh up to which content is
// client-visible this round. Base rule: the last whitespace boundary —
// a URL construct contains no whitespace, so everything before it is
// proven complete (whitespace bytes never occur inside a multi-byte
// rune, so the byte scan is rune-safe; a whitespace-free stream holds
// everything, bounded below). Refinements, in order:
//
//   - a detected span CROSSING the cut pulls it to the span's start (a
//     markdown construct's alt text may contain whitespace — the
//     construct is only emitted complete);
//   - a span starting exactly at the cut extends it to the span's end
//     (every span scanWindow returns is a COMPLETE construct — its
//     replacement is final and streams immediately instead of delaying
//     to the next chunk or Flush);
//   - the force floor keeps at most the last windowSize runes held:
//     pending stays a suffix of the window (the window sees everything
//     still withheld) and memory stays bounded on whitespace-free
//     streams (minified JSON). A span crossing the floor splices a
//     partial placeholder; the remainder re-splices next round or at
//     Flush — a duplicate placeholder, never a leaked head.
func holdCut(fresh string, spans []windowSpan, windowSize int) int {
	cut := 0
	for i := len(fresh) - 1; i >= 0; i-- {
		if c := fresh[i]; c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			cut = i + 1
			break
		}
	}
	for _, s := range spans {
		if s.start < cut && s.end > cut {
			cut = s.start
			break
		}
	}
	cut = extendCompletedSpans(fresh, spans, cut)
	if floor := len(fresh) - windowSize; floor > cut {
		// windowSize counts RUNES; walk back to the nearest rune start so
		// cut never splits a multi-byte rune (a split would corrupt the
		// emit and break pending's suffix-of-the-window invariant).
		for floor > 0 && !utf8.RuneStart(fresh[floor]) {
			floor--
		}
		if floor > cut {
			cut = floor
		}
	}
	return cut
}

// extendCompletedSpans grows the cut across spans starting exactly at it:
// every span is a COMPLETE construct, so its replacement is final and
// streams immediately instead of delaying to the next chunk or Flush.
// Adjacent constructs ("...(u1)[x](u2)...") chain.
func extendCompletedSpans(fresh string, spans []windowSpan, cut int) int {
	for {
		extended := false
		for _, s := range spans {
			if s.start == cut && s.end > cut && s.end <= len(fresh) {
				cut = s.end
				extended = true
				break
			}
		}
		if !extended {
			return cut
		}
	}
}

// clipSpansWithin drops spans entirely beyond cut and truncates spans
// crossing it (the crossing remainder is held and re-spliced next round
// or at Flush).
func clipSpansWithin(spans []windowSpan, cut int) []windowSpan {
	var out []windowSpan
	for _, s := range spans {
		if s.start >= cut {
			break
		}
		end := s.end
		if end > cut {
			end = cut
		}
		// The placeholder rides the clip: an identity span clipped at the
		// cut must keep its own redaction text, not the URL default
		// (4f045b72).
		out = append(out, windowSpan{start: s.start, end: end, placeholder: s.placeholder})
	}
	return out
}

// exfilSurface records the wire shape of the last content-bearing chunk
// so the terminal flush (NENYA-205) can synthesize the held tail as a
// chunk format-identical to the stream that carried it.
type exfilSurface struct {
	anthropic bool   // content_block_delta (top-level delta) vs OpenAI chunk
	gemini    bool   // candidates[].content.parts[].text (Gemini-native chunk)
	responses bool   // Responses-format top-level string delta (NENYA-346)
	key       string // the model-text field the content was read from (the FLUSH wire field)
	// bucket is the guarded-bucket identity when it differs from the
	// wire field (NENYA-458: a Gemini thought part or a Responses
	// reasoning delta writes back to its plain wire field but guards as
	// the reasoning channel). Empty = the wire field keys the bucket.
	// Pairing invariant: the visitor's emitted key and this bucket must
	// never drift (the visitor key IS the bucket the guard holds under).
	bucket   string
	index    int // repeated-element wire index (Anthropic content block, OpenAI choice, Gemini candidate, Responses output_index — NENYA-457)
	hasIndex bool
	pos      int // the element's array position (identity fallback when the wire index is absent — NENYA-457 round 3)
}

// repeatIndex returns the repeated-element identity for a synthesized
// flush frame: the wire index when the chunk carried one, else the
// element's array position — an index-less choices[1] flushes as index
// 1, its positional identity (a client that asked for n>1 can attribute
// it, and a multi-element stream that omits indices entirely is
// out-of-spec anyway — NENYA-457 round 3).
func (s exfilSurface) repeatIndex() int {
	if s.hasIndex {
		return s.index
	}
	return s.pos
}

// bucketKey returns the guarded-bucket key recorded for this surface —
// the field, ALWAYS qualified with the element identity: the wire index
// when present, the array position otherwise (exfilBucketKey naming).
// Position-defaulting means an intermittent wire index cannot split one
// logical stream across two buckets (NENYA-457 round 3). Must stay in
// sync with the visitor's axisFn side.
func (s exfilSurface) bucketKey() string {
	field := s.key
	if s.bucket != "" {
		field = s.bucket
	}
	if s.hasIndex {
		return exfilBucketKey(field, s.index)
	}
	return exfilBucketKey(field, s.pos)
}

// exfilSurfacesOf enumerates EVERY model-text surface a chunk carries
// (NENYA-427 round 2): aggregators emit hybrid deltas — content and
// reasoning_content in one chunk — and each carried key needs its own
// recorded flush surface, or the terminal flush synthesizes a bucket's
// tail on the wrong wire shape. Same claim predicate as exfilSurfaceOf,
// extended to all keys; the first shape with claims wins (a chunk never
// mixes wire shapes). Documented residual (round-3 review): a
// HYPOTHETICAL mixed-shape chunk — a delta map AND choices/gemini parts
// in one object — records only the first shape's keys, and a
// second-shape bucket's tail would then flush through the lastSurface
// fallback; that is the same first-shape-wins precedence
// exfilSurfaceOf always had, and no known transcoder emits such shapes.
func exfilSurfacesOf(parsed map[string]interface{}) []exfilSurface {
	if out := exfilDeltaSurfaces(parsed); len(out) > 0 {
		return out
	}
	if out := exfilResponsesSurface(parsed); len(out) > 0 {
		return out
	}
	if out := exfilBlockStartSurfaces(parsed); len(out) > 0 {
		return out
	}
	if out := exfilResponsesDoneSurfaces(parsed); len(out) > 0 {
		return out
	}
	if out := exfilOpenAISurfaces(parsed); len(out) > 0 {
		return out
	}
	return exfilGeminiSurfaces(parsed)
}

// exfilBlockStartSurfaces claims the Anthropic content_block_start
// initial text prefix (NENYA-457). The flush shape for a tail held on
// that surface is a content_block_delta continuation of the same block,
// so the claim carries the block index. Same pos=0 pairing as
// exfilDeltaSurfaces (single-block events, wire-indexed).
func exfilBlockStartSurfaces(parsed map[string]interface{}) []exfilSurface {
	if typ, _ := parsed["type"].(string); typ != "content_block_start" {
		return nil
	}
	cb, ok := parsed["content_block"].(map[string]interface{})
	if !ok {
		return nil
	}
	var out []exfilSurface
	idx, hasIdx := parsed["index"].(float64)
	for _, key := range exfilContentKeys {
		if text, ok := cb[key].(string); ok && text != "" {
			s := exfilSurface{anthropic: true, key: key}
			if hasIdx {
				s.index, s.hasIndex = int(idx), true
			}
			out = append(out, s)
		}
	}
	return out
}

// exfilResponsesDoneSurfaces claims the complete text of a finished
// Responses segment (response.output_text.done, NENYA-457). A tail held
// on that surface flushes as a response.output_text.delta continuation.
func exfilResponsesDoneSurfaces(parsed map[string]interface{}) []exfilSurface {
	if typ, _ := parsed["type"].(string); typ != "response.output_text.done" {
		return nil
	}
	if text, ok := parsed["text"].(string); ok && text != "" {
		s := exfilSurface{responses: true, key: "text"}
		if idx, has := parsed["output_index"].(float64); has {
			s.index, s.hasIndex = int(idx), true
		}
		return []exfilSurface{s}
	}
	return nil
}

// exfilBlockStartSurface is the single-surface form of
// exfilBlockStartSurfaces for exfilSurfaceOf (first claim wins).
func exfilBlockStartSurface(parsed map[string]interface{}) exfilSurface {
	if out := exfilBlockStartSurfaces(parsed); len(out) > 0 {
		return out[0]
	}
	return exfilSurface{}
}

// exfilResponsesDoneSurface is the single-surface form of
// exfilResponsesDoneSurfaces for exfilSurfaceOf.
func exfilResponsesDoneSurface(parsed map[string]interface{}) exfilSurface {
	if out := exfilResponsesDoneSurfaces(parsed); len(out) > 0 {
		return out[0]
	}
	return exfilSurface{}
}

// exfilDeltaSurfaces claims every non-empty model-text field of a
// top-level delta (the Anthropic-shaped converted surface). pos stays
// 0 and the visitor hardcodes axisFn(fn, parsed, 0) — the paired
// invariant is that Anthropic events are SINGLE-BLOCK and wire-indexed,
// so the wire index always wins; a future multi-block-per-event shape
// MUST thread the block position through both sides or the blocks
// silently bucket-collapse (NENYA-457 round 3).
func exfilDeltaSurfaces(parsed map[string]interface{}) []exfilSurface {
	delta, ok := parsed["delta"].(map[string]interface{})
	if !ok {
		return nil
	}
	var out []exfilSurface
	idx, hasIdx := parsed["index"].(float64)
	for _, key := range exfilContentKeys {
		if text, ok := delta[key].(string); ok && text != "" {
			s := exfilSurface{anthropic: true, key: key}
			if hasIdx {
				s.index, s.hasIndex = int(idx), true
			}
			out = append(out, s)
		}
	}
	return out
}

// exfilResponsesSurface claims the Responses-format top-level string
// delta (NENYA-346); function-call argument deltas are never claimed
// (responsesArgsDelta — the assembler + tool-args guards own those).
// NENYA-458: reasoning-channel deltas guard as "reasoning_content" (the
// wire field stays "delta" — the flush still synthesizes a Responses
// delta event; the pre-458 flush shape for a withheld reasoning tail is
// unchanged, accepted).
func exfilResponsesSurface(parsed map[string]interface{}) []exfilSurface {
	if text, ok := parsed["delta"].(string); ok && text != "" && !responsesArgsDelta(parsed) {
		s := exfilSurface{responses: true, key: "delta"}
		if responsesReasoningDelta(parsed) {
			s.bucket = "reasoning_content"
		}
		if idx, has := parsed["output_index"].(float64); has {
			s.index, s.hasIndex = int(idx), true
		}
		return []exfilSurface{s}
	}
	return nil
}

// exfilOpenAISurfaces claims every non-empty model-text field of EVERY
// choice's delta (the OpenAI chunk surface) — the visitor scans
// choices[1..] too (NENYA-457), so the flush bookkeeping must know the
// shape text was held on, choice index included.
func exfilOpenAISurfaces(parsed map[string]interface{}) []exfilSurface {
	choices, ok := parsed["choices"].([]interface{})
	if !ok {
		return nil
	}
	var out []exfilSurface
	for i, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]interface{})
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]interface{})
		if !ok {
			continue
		}
		for _, key := range exfilContentKeys {
			if text, ok := delta[key].(string); ok && text != "" {
				s := exfilSurface{key: key, pos: i}
				if idx, has := choice["index"].(float64); has {
					s.index, s.hasIndex = int(idx), true
				}
				out = append(out, s)
			}
		}
	}
	return out
}

// exfilGeminiSurfaces claims the Gemini-native text parts of EVERY
// candidate (the visitor scans candidates[1..] too — NENYA-457), each
// with its candidate index for the flush shape. NENYA-458: a candidate
// can carry BOTH channels — up to one surface per bucket is claimed
// (thought parts guard as "thinking", plain parts as "text"), so a tail
// withheld on either flushes in the candidate's part shape.
func exfilGeminiSurfaces(parsed map[string]interface{}) []exfilSurface {
	candidates, _ := parsed["candidates"].([]interface{})
	var out []exfilSurface
	for i, rawCandidate := range candidates {
		candidate, ok := rawCandidate.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := candidate["content"].(map[string]interface{})
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]interface{})
		claimedThought := false
		claimedPlain := false
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]interface{})
			if !ok {
				continue
			}
			text, ok := part["text"].(string)
			if !ok || text == "" {
				continue
			}
			thought := geminiPartField(part) == "thinking"
			if thought && claimedThought {
				continue
			}
			if !thought && claimedPlain {
				continue
			}
			s := exfilSurface{gemini: true, key: "text", pos: i}
			if thought {
				s.bucket = "thinking"
				claimedThought = true
			} else {
				claimedPlain = true
			}
			if idx, has := candidate["index"].(float64); has {
				s.index, s.hasIndex = int(idx), true
			}
			out = append(out, s)
		}
	}
	return out
}

// exfilSurfaceOf inspects a parsed chunk for the surface the filter
// visitors read from. A delta/choices surface is claimed only when text
// was actually read from it (the same non-empty exfilContentKeys
// predicate the visitors apply), so a hybrid chunk — a textless delta
// next to Gemini candidates — flushes in the shape its text came from.
func exfilSurfaceOf(parsed map[string]interface{}) exfilSurface {
	if delta, ok := parsed["delta"].(map[string]interface{}); ok {
		if key, has := exfilDeltaKey(delta); has {
			s := exfilSurface{anthropic: true, key: key}
			if idx, ok := parsed["index"].(float64); ok {
				s.index, s.hasIndex = int(idx), true
			}
			return s
		}
	}
	// Responses-format text delta (NENYA-346): the text is a top-level
	// STRING delta. Function-call argument deltas carry tool arguments,
	// not model text, and are never claimed (responsesArgsDelta).
	if text, ok := parsed["delta"].(string); ok && text != "" && !responsesArgsDelta(parsed) {
		s := exfilSurface{responses: true, key: "delta"}
		if responsesReasoningDelta(parsed) {
			s.bucket = "reasoning_content"
		}
		if idx, has := parsed["output_index"].(float64); has {
			s.index, s.hasIndex = int(idx), true
		}
		return s
	}
	if s, ok := openAIDeltaSurface(parsed); ok {
		return s
	}
	if s := exfilBlockStartSurface(parsed); s.key != "" {
		return s
	}
	if s := exfilResponsesDoneSurface(parsed); s.key != "" {
		return s
	}
	if s, ok := geminiSurfaceOf(parsed); ok {
		return s
	}
	return exfilSurface{}
}

// geminiSurfaceOf claims the first Gemini-native text surface across ALL
// candidates (the visitor scans candidates[1..] too, NENYA-457), with its
// candidate index for the flush shape — and its guarded bucket when the
// part is a thought part (NENYA-458).
func geminiSurfaceOf(parsed map[string]interface{}) (exfilSurface, bool) {
	candidates, _ := parsed["candidates"].([]interface{})
	for i, rawCandidate := range candidates {
		candidate, ok := rawCandidate.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := candidate["content"].(map[string]interface{})
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]interface{})
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]interface{})
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && text != "" {
				s := exfilSurface{gemini: true, key: "text", pos: i}
				if geminiPartField(part) == "thinking" {
					s.bucket = "thinking"
				}
				if idx, has := candidate["index"].(float64); has {
					s.index, s.hasIndex = int(idx), true
				}
				return s, true
			}
		}
	}
	return exfilSurface{}, false
}

// openAIDeltaSurface claims the OpenAI surface when ANY choice's delta
// carries model text (first carrier wins, with its choice index — the
// visitor scans choices[1..], NENYA-457).
func openAIDeltaSurface(parsed map[string]interface{}) (exfilSurface, bool) {
	choices, ok := parsed["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return exfilSurface{}, false
	}
	for i, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]interface{})
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]interface{})
		if !ok {
			continue
		}
		key, has := exfilDeltaKey(delta)
		if !has {
			continue
		}
		s := exfilSurface{key: key, pos: i}
		if idx, hasIdx := choice["index"].(float64); hasIdx {
			s.index, s.hasIndex = int(idx), true
		}
		return s, true
	}
	return exfilSurface{}, false
}

// exfilDeltaKey returns the first model-text field carrying a non-empty
// string — the exact predicate the filter visitors apply to a delta via
// exfilContentKeys — so surface bookkeeping and the visitors can never
// disagree.
func exfilDeltaKey(delta map[string]interface{}) (string, bool) {
	for _, key := range exfilContentKeys {
		if text, ok := delta[key].(string); ok && text != "" {
			return key, true
		}
	}
	return "", false
}

// buildExfilFlushChunk encodes held text as a synthetic content chunk in
// the recorded surface's wire shape, falling back to the OpenAI text
// surface when nothing was recorded (unreachable in practice: the hold
// requires prior content).
func buildExfilFlushChunk(s exfilSurface, text string) []byte {
	payload := map[string]interface{}{}
	switch {
	case s.responses:
		// Responses-format text delta (NENYA-346): the synthetic frame is
		// a Responses event, so a nil-transformer passthrough forwards it
		// verbatim and the Responses→chat transformer converts it for a
		// chat client. item_id/output_index are deliberately omitted —
		// the converters key on the type and delta fields.
		payload["type"] = "response.output_text.delta"
		payload["delta"] = text
	case s.anthropic && s.key == "thinking":
		payload["type"] = "content_block_delta"
		payload["index"] = s.repeatIndex()
		payload["delta"] = map[string]interface{}{"type": "thinking_delta", "thinking": text}
	case s.anthropic:
		// repeatIndex everywhere (NENYA-457 round 2): an index-less
		// Anthropic stream synthesizes index 0 — the same default every
		// other shape emits, and block 0 is the only plausible block for
		// an index-less stream.
		payload["type"] = "content_block_delta"
		payload["index"] = s.repeatIndex()
		// A reasoning_content key on an Anthropic-shaped surface (a
		// hybrid aggregator's spelling) flushes as visible text_delta
		// text — fidelity-preserving (the withheld reasoning tail is
		// never dropped), accepted: Anthropic's own reasoning field is
		// "thinking", matched by the case above.
		payload["delta"] = map[string]interface{}{"type": "text_delta", "text": text}
	case s.key == "reasoning_content":
		payload["choices"] = []interface{}{map[string]interface{}{
			"index": s.repeatIndex(), "delta": map[string]interface{}{"reasoning_content": text}}}
	case s.gemini:
		payload["candidates"] = []interface{}{map[string]interface{}{
			"index": s.repeatIndex(),
			"content": map[string]interface{}{
				"role":  "model",
				"parts": []interface{}{map[string]interface{}{"text": text}}}}}
	default:
		payload["choices"] = []interface{}{map[string]interface{}{
			"index": s.repeatIndex(), "delta": map[string]interface{}{"content": text}}}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return encoded
}

// FlushExfilHeldFrame drains a guard's held tail at stream end and
// encodes it as a synthetic SSE data frame in the shape of lastParsed
// (the last content-bearing chunk of the stream). Returns nil when
// nothing is held or the guard blocked. Exported for the buffered MCP
// replay path, which applies the guard outside the streaming reader.
func FlushExfilHeldFrame(guard *ExfilGuard, lastParsed map[string]interface{}) []byte {
	if guard == nil {
		return nil
	}
	held, action := guard.Flush()
	if held == "" || action == ActionBlock {
		return nil
	}
	encoded := buildExfilFlushChunk(exfilSurfaceOf(lastParsed), held)
	if encoded == nil {
		return nil
	}
	return append(append([]byte("data: "), encoded...), '\n')
}

// InspectFull evaluates complete output (non-streaming responses). It
// returns the rewritten text when the guard strips, and the first
// violation reason (empty when clean). Window state is not used: the
// full text is available at once.
func (g *ExfilGuard) InspectFull(content string) (string, FilterAction, string) {
	if g.blocked {
		return content, ActionBlock, g.blockedReason
	}
	if content == "" {
		return content, ActionPass, ""
	}
	// The padding byte stands in for the URL terminator at end-of-content
	// (AUD-03): without it a bare violating URL running to the very end of
	// a buffered surface has no in-band terminator and is skipped by the
	// terminator rule — delivered unstripped. prevWindowBytes is 0 because
	// every byte of content is fresh; the padding can never join a span
	// (bareURLRe excludes whitespace, a markdown link must close with ')').
	spans, reason := g.scanWindow(content+" ", 0, len(content))
	if g.blocked {
		return content, ActionBlock, reason
	}
	if len(spans) == 0 {
		return content, ActionPass, reason
	}
	return spliceSpans(content, spans, exfilStripPlaceholder), ActionRedact, reason
}

// IsBlocked reports whether the guard terminated the stream.
func (g *ExfilGuard) IsBlocked() bool { return g.blocked }

// exfilContentKeys is the model-text field priority shared by
// extraction and write-back, so the rewritten value always lands in the
// exact field the original was read from.
var exfilContentKeys = []string{"content", "text", "thinking", "reasoning_content"}

// responsesArgsDelta reports whether the chunk is a Responses function-call
// argument delta — its top-level string delta carries TOOL ARGUMENTS, which
// the assembler and the tool-args guards own; the text surfaces must skip
// it (a mid-argument secret redaction would corrupt the reassembled JSON).
func responsesArgsDelta(parsed map[string]interface{}) bool {
	typ, _ := parsed["type"].(string)
	return typ == "response.function_call_arguments.delta"
}

// scanWindow finds violating URL constructs whose fresh bytes lie in
// [prevWindowBytes, len(windowStr)) and returns their spans in content
// coordinates (window minus prevWindowBytes, clamped) plus the first
// violation reason. Each unique violation is counted once in metrics;
// in block mode the first violation terminates: the guard flips to
// blocked and the caller observes it via IsBlocked.
func (g *ExfilGuard) scanWindow(windowStr string, prevWindowBytes, contentLen int) ([]windowSpan, string) {
	// URL constructs first — their verdict claims the returned reason —
	// and the identity screen (aff26600) appends regardless of the
	// URL-policy disable (it screens prompt-derived markers, not URL
	// constructs).
	var spans []windowSpan
	reason := ""
	if !g.urlPolicyDisabled {
		spans, reason = g.scanURLTargets(windowStr, prevWindowBytes, contentLen)
		// A URL-block round ends screening here: identity disclosures on
		// the same round are not counted (observability-only accepted
		// gap — the request is already being blocked).
		if g.blocked {
			return nil, reason
		}
	}
	idSpans, idReason := g.scanIdentity(windowStr, prevWindowBytes, contentLen)
	spans = append(spans, idSpans...)
	if reason == "" {
		reason = idReason
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	return spans, reason
}

// scanURLTargets extracts URL constructs from the window, evaluates them,
// and appends strip-action spans (aff26600 restructure: extracted so
// scanWindow stays under the complexity gate). The block action flips the
// guard to blocked; the caller observes it via g.blocked.
func (g *ExfilGuard) scanURLTargets(windowStr string, prevWindowBytes, contentLen int) ([]windowSpan, string) {
	var spans []windowSpan
	reason := ""
	for _, hit := range g.extractTargets(windowStr, prevWindowBytes) {
		verdict, cached := g.memo[hit.url]
		if !cached {
			verdict = g.evaluate(hit.url)
			if len(g.memo) < exfilMaxTrackedURLs {
				g.memo[hit.url] = verdict
			}
		}
		if verdict == "" {
			continue
		}
		if !cached {
			g.metrics.RecordExfilDetection(verdict, g.action)
		}
		if g.action == config.ExfilActionBlock {
			g.blocked = true
			g.blockedReason = verdict
			return nil, verdict
		}
		start := hit.span.start - prevWindowBytes
		if start < 0 {
			start = 0
		}
		end := hit.span.end - prevWindowBytes
		if end > contentLen {
			end = contentLen
		}
		if start >= end {
			// Defense-in-depth: `consider` already filters targets whose
			// fresh bytes lie entirely outside this window, so the mapping
			// above cannot produce an empty span on any current call path
			// (FilterContent, Flush, InspectFull). Kept as a guard against
			// future callers.
			continue
		}
		if g.action == config.ExfilActionStrip {
			spans = append(spans, windowSpan{start: start, end: end})
		}
		if reason == "" {
			reason = verdict
		}
	}
	return spans, reason
}

// identityPrefixHoldCut tightens an emission cut for the identity
// screen's prefix-hold (aff26600): bytes that could begin a cataloged
// marker must not emit before the marker is ruled complete or absent — a
// marker split across deltas otherwise leaks its first half. The holdback
// is the longest marker minus one, capped by the fresh length.
func identityPrefixHoldCut(cut int, fresh string, markers []string) int {
	if len(markers) == 0 {
		return cut
	}
	longest := 0
	for _, m := range markers {
		if len(m) > longest {
			longest = len(m)
		}
	}
	if holdback := longest - 1; holdback > 0 && len(fresh) > holdback && cut > len(fresh)-holdback {
		cut = len(fresh) - holdback
		// Walk back to the nearest rune start (holdCut's floor rule): a
		// cut inside a multi-byte rune corrupts the emit and breaks
		// pending's suffix-of-the-window invariant.
		for cut > 0 && !utf8.RuneStart(fresh[cut]) {
			cut--
		}
		return cut
	}
	return cut
}

// scanIdentity detects cataloged identity markers in the window
// (aff26600). Only markers whose END was constructed by the fresh chunk
// are processed (re-processing window-retained markers would append
// overlapping spans); a marker SPLIT across deltas never completes
// within one chunk and is handled by the prefix-hold instead, which
// withholds its possible head until it rules the marker complete or
// absent. Strip action appends a span — the hold/splice machinery
// handles chunk-boundary removal (live on streams since 4f045b72: the
// span joins the URL spans and the same hold/clip/splice discipline
// applies); log action reports once per marker.
func (g *ExfilGuard) scanIdentity(windowStr string, prevWindowBytes, contentLen int) ([]windowSpan, string) {
	if len(g.identityMarkers) == 0 {
		return nil, ""
	}
	var spans []windowSpan
	reason := ""
	for _, m := range g.identityMarkers {
		idx := 0
		for {
			pos := strings.Index(windowStr[idx:], m)
			if pos < 0 {
				break
			}
			start, end := idx+pos, idx+pos+len(m)
			idx = end
			if end <= prevWindowBytes {
				// Constructed (and already reported) by an earlier chunk —
				// re-processing would append overlapping spans.
				continue
			}
			fStart := start - prevWindowBytes
			if fStart < 0 {
				fStart = 0
			}
			fEnd := end - prevWindowBytes
			if fStart >= fEnd {
				continue
			}
			if !g.identityReported[m] {
				if g.identityReported == nil {
					g.identityReported = map[string]bool{}
				}
				g.identityReported[m] = true
				g.metrics.RecordIdentityDisclosure(g.identityAction)
			}
			if g.identityAction == config.IdentityActionStrip {
				// The strip span joins the URL spans (4f045b72 — live on
				// streams): holdCut pulls the cut back across a straddling
				// marker (no fragment leak), clipSpansWithin bounds the
				// splice to the emitted prefix (no double-splice), and the
				// held tail re-enters next round whole.
				spans = append(spans, windowSpan{start: fStart, end: fEnd, placeholder: pipeline.IdentityRedactedPlaceholder})
			}
			if reason == "" {
				reason = "identity disclosure"
			}
		}
	}
	return spans, reason
}

// exfilTarget is a complete URL construct found in the window with its
// span in window coordinates.
type exfilTarget struct {
	url  string
	span windowSpan
}

// extractTargets finds URL constructs in the window whose END lies
// within the fresh chunk (constructed by it). Spans are in window
// coordinates; InspectFull passes 0 for prevWindowBytes so every
// construct counts as fresh. Bare URLs are only considered when
// TERMINATED (followed by whitespace or a delimiter in the window): a
// still-growing prefix streamed across chunks would otherwise be
// evaluated (and memoized, and counted) once per chunk.
func (g *ExfilGuard) extractTargets(windowStr string, prevWindowBytes int) []exfilTarget {
	var targets []exfilTarget
	// URL-group spans of markdown constructs: bare-URL dedupe range.
	var mdURLSpans []windowSpan
	consider := func(rawURL string, start, end int) {
		if end <= prevWindowBytes || start >= end {
			return
		}
		targets = append(targets, exfilTarget{url: rawURL, span: windowSpan{start: start, end: end}})
	}

	for _, loc := range markdownLinkRe.FindAllStringSubmatchIndex(windowStr, -1) {
		// Group 1 covers an optional "!" so images and links share one
		// pass; the URL is group 2.
		mdURLSpans = append(mdURLSpans, windowSpan{start: loc[4], end: loc[5]})
		consider(windowStr[loc[4]:loc[5]], loc[0], loc[1])
	}
	for _, loc := range bareURLRe.FindAllStringIndex(windowStr, -1) {
		// Bare URLs inside a markdown URL group were already considered;
		// bare URLs in the markdown TEXT portion are separate targets.
		if overlaps(mdURLSpans, loc[0], loc[1]) {
			continue
		}
		if loc[1] >= len(windowStr) || !isURLTerminator(windowStr[loc[1]]) {
			continue
		}
		consider(windowStr[loc[0]:loc[1]], loc[0], loc[1])
	}
	return targets
}

// isURLTerminator reports whether the byte following a bare URL ends it
// (whitespace, markdown/HTML delimiters, or punctuation that cannot
// appear unencoded in a URL).
func isURLTerminator(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', ')', ']', '>', '"', '\'', ',', ';', '!':
		return true
	}
	return false
}

// overlaps reports whether [start,end) intersects an already-collected
// span.
func overlaps(spans []windowSpan, start, end int) bool {
	for _, s := range spans {
		if start < s.end && s.start < end {
			return true
		}
	}
	return false
}

// evaluate applies the URL policy: scheme, IP literals, host allowlist,
// and query length/entropy. Order matters for diagnostics: cheap
// structural checks first. An empty verdict means the URL passed.
func (g *ExfilGuard) evaluate(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return exfilReasonScheme
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return exfilReasonScheme
	}

	// Normalize before matching (NENYA-147): lowercase, strip every trailing
	// dot (not just one), cut an IPv6 zone, and recognize the legacy integer
	// IPv4 spellings (2130706433, 0x7f000001, 0177.0.0.1, 127.1) that OS
	// resolvers still accept — otherwise a private destination spelled that way
	// reads as an ordinary hostname and passes with no allowlist configured.
	host := netutil.NormalizeHost(u.Hostname())
	if ip, isLiteral := netutil.IsIPLiteral(host); isLiteral {
		if !g.allowIPLiterals {
			return exfilReasonIPLiteral
		}
		if netutil.DenyIP(ip) {
			return exfilReasonPrivateIP
		}
		return g.evaluateQuery(u.RawQuery)
	}
	// An explicitly allowed host wins over the built-in deny set.
	allowed := hostAllowed(host, g.allowedHosts)
	if !allowed {
		// A special-use name or localhost variant (NENYA-147): the same
		// definition the MCP argument policy uses, so "http://db.internal/"
		// cannot pass as an ordinary hostname.
		if netutil.DenyHost(host) {
			return exfilReasonPrivateHost
		}
		if len(g.allowedHosts) > 0 {
			return exfilReasonHostNotAllowed
		}
	}
	// Cheap checks first: the (optional, potentially blocking) DNS
	// reachability probe runs only when everything else passed. IP
	// literals returned above — there is no name to resolve.
	if v := g.evaluateQuery(u.RawQuery); v != "" {
		return v
	}
	return g.evaluateDNS(host, allowed)
}

// evaluateDNS applies the optional DNS-reachability check (NENYA-354):
// a hostname that fails to resolve within the configured timeout gets
// reason `dns_unresolvable` — a fabricated host, the signature of a
// hallucinated link (or a deliberately bogus destination). Verdicts are
// memoized per host (evicting one entry on overflow) so N unique URLs
// on one host cost one bounded lookup. Allowlisted hosts are TRUSTED
// and never resolved: the operator's allowlist is an explicit statement
// that the host is legitimate (often internal — unresolvable against a
// public resolver), so probing it would both risk a false flag and leak
// the internal namespace to the resolver. No-op when disabled.
func (g *ExfilGuard) evaluateDNS(host string, allowlisted bool) string {
	if !g.dnsEnabled || allowlisted {
		return ""
	}
	if v, cached := g.dnsMemo[host]; cached {
		return v
	}
	verdict := ""
	ctx, cancel := context.WithTimeout(context.Background(), g.dnsTimeout)
	defer cancel()
	_, err := g.resolveHost(ctx, host)
	if err != nil {
		verdict = exfilReasonDNSUnresolvable
	}
	if len(g.dnsMemo) >= exfilMaxTrackedURLs {
		// Bounded-but-refreshing: evict one entry so per-host cost stays
		// one resolution per stream instead of degrading to
		// per-occurrence lookups past the cap.
		for k := range g.dnsMemo {
			delete(g.dnsMemo, k)
			break
		}
	}
	g.dnsMemo[host] = verdict
	return verdict
}

// evaluateQuery applies the data-smuggling checks: query length and
// Shannon entropy. Empty verdict means the query passed.
func (g *ExfilGuard) evaluateQuery(rawQuery string) string {
	if len(rawQuery) > g.maxQueryChars {
		return exfilReasonQueryLength
	}
	if len(rawQuery) >= exfilMinEntropyQueryChars && pipeline.ShannonEntropy(rawQuery) > exfilQueryEntropyBits {
		return exfilReasonQueryEntropy
	}
	return ""
}

// hostAllowed matches a host against the allowlist: exact match or
// subdomain of an entry ("example.com" matches "api.example.com").
func hostAllowed(host string, allowed []string) bool {
	for _, entry := range allowed {
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}

// spliceSpans replaces content-coordinate spans with the placeholder in
// a single left-to-right pass; overlapping spans are merged by the
// last-writer-wins extension rule (same as StreamFilter redaction).
func spliceSpans(content string, spans []windowSpan, placeholder string) string {
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.end <= last {
			continue
		}
		if s.start > last {
			b.WriteString(content[last:s.start])
		}
		ph := placeholder
		if s.placeholder != "" {
			ph = s.placeholder
		}
		b.WriteString(ph)
		if s.end > last {
			last = s.end
		}
	}
	if last < len(content) {
		b.WriteString(content[last:])
	}
	return b.String()
}

// CanaryWatcher is the per-request canary tripwire for the output
// stream: exact-first + separator-stripped/case-folded scan (NENYA-454)
// over the sliding window (chunk-boundary safe via the same rune window
// the egress guard uses). One watcher per response; not safe for
// concurrent use.
type CanaryWatcher struct {
	canary  string
	action  string // config.CanaryAction* value
	channel string // metric channel label for this watcher's surface
	// window is the sliding window over ACTIONABLE surfaces (visible
	// text, tool arguments, raw bytes); reasoningWindow is the separate
	// window over the reasoning channel. They never mix: a reasoning
	// echo must not be able to trip an actionable verdict on later
	// visible text (NENYA-458).
	window           []rune
	windowN          int
	reasoningWindow  []rune
	reasoningWindowN int

	metrics *infra.Metrics
	logger  *slog.Logger

	// Tripped reports whether the canary was detected on an actionable
	// surface of this stream (reasoning-channel detections never set it).
	Tripped bool
	// logged dedupes the one-time detection log line.
	logged bool
	// ackSeen latches the one-per-request acknowledgment counter.
	ackSeen bool
	// echoSeen latches the one-per-watcher sanitize-marker echo counter
	// (NENYA-460) — an independent latch from ackSeen so one delta
	// carrying both noise kinds counts both families once each.
	echoSeen bool
	// reasoningLogged latches the one-per-watcher reasoning-channel
	// detection: counted (metric + log) but never actionable
	// (NENYA-458). It freezes the reasoning window and silences
	// reasoning-surface acknowledgment cues only — a visible-surface
	// cue still counts after it, matching the buffered path (NENYA-462).
	reasoningLogged bool
}

// NewCanaryWatcher builds a stream watcher for the given canary token.
// channel labels the metric (stream, buffered); logger receives the
// one-time detection warning in log mode (nil-safe). An empty token
// (guard disabled) yields an inert watcher.
func NewCanaryWatcher(canary, action, channel string, metrics *infra.Metrics, logger *slog.Logger) *CanaryWatcher {
	w := &CanaryWatcher{
		canary:  canary,
		action:  action,
		channel: channel,
		metrics: metrics,
		logger:  logger,
	}
	// Review round 1 [C]: inert watchers (empty token — the disabled
	// fast path) allocate no windows; both 4096-rune windows exist only
	// when the tripwire is armed.
	if canary != "" {
		w.window = make([]rune, 0, exfilWindowRunes)
		w.reasoningWindow = make([]rune, 0, exfilWindowRunes)
	}
	return w
}

// runeLen is the rune length of s (hot-path shorthand).
func runeLen(s string) int { return len([]rune(s)) }

// classifyOversized classifies a delta larger than the scan window
// (NENYA-457 gap 5) by walking it in window-sized chunks at a
// half-window stride, so consecutive chunks overlap by half the window.
// Guarantee (NENYA-457 review, round 2): any exact or separator-laced
// echo of up to half the window MINUS the stride's rune-alignment drift
// (at most 3 bytes per stride; the guaranteed band is ≥ 2045 bytes —
// ~46× separator inflation of this token) is fully contained in some
// chunk wherever it falls, boundary or not (an echo of length L ≤ stride
// starting at byte p fits [floor(p/stride)·stride, +window) with room to
// spare, and a tail-truncated final chunk still contains everything up
// to len). Longer laced forms approach the
// fits-one-snapshot cap that bounds the unchunked window path too. The
// echo spelling (token + separators from stripCanarySeparators) is pure
// ASCII, so the byte-offset chunking and rune accounting coincide on the
// matched span regardless of the surrounding text's encoding. prevTail is
// the pre-append window (prepended to the first chunk, so a marker
// straddling the previous window's tail and the oversized delta's head is
// covered). Chunks walk byte offsets aligned forward to rune boundaries —
// no whole-delta rune slice and no per-chunk allocation beyond the first
// chunk's concat.
func (w *CanaryWatcher) classifyOversized(prevTail, content string) (tripped bool, matchKind string, ackCue bool, markerEcho bool) {
	const (
		chunkSize = exfilWindowRunes
		step      = exfilWindowRunes / 2
	)
	first := true
	for start := 0; start < len(content); start += step {
		start = runeAlignedForward(content, start)
		end := runeAlignedForward(content, start+chunkSize)
		chunk := content[start:end]
		if first {
			chunk = prevTail + chunk
			first = false
		}
		t, kind, cue := pipeline.CanaryClassify(w.canary, chunk)
		tripped = tripped || t
		if kind != "" && matchKind == "" {
			matchKind = kind
		}
		ackCue = ackCue || cue
		if !tripped {
			markerEcho = markerEcho || pipeline.NarratesSanitizeMarker(chunk)
		}
		if tripped {
			return tripped, matchKind, ackCue, markerEcho
		}
	}
	return tripped, matchKind, ackCue, markerEcho
}

// runeAlignedForward returns the byte offset of the first rune start at
// or after i (clamped to len(s)), so chunk slices never split a rune.
func runeAlignedForward(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

// FilterContent scans one non-surface feed for the canary: raw bytes
// (unparseable data: payloads, bare-JSON lines), tool-call arguments —
// feeds with no model-text field grammar. They are ACTIONABLE surfaces,
// fail-closed (an unknown feed keeps the configured action).
// In log mode content always passes; in block mode the first detection
// reports Block so the reader terminates the stream with
// ErrCanaryDetected.
func (w *CanaryWatcher) FilterContent(content string) (string, FilterAction, string) {
	return w.FilterContentOn("", content)
}

// FilterContentOn scans one SSE delta for the canary, keyed by the
// visited model-text surface ("content#0", "reasoning_content#1",
// "thinking#0", ... — the exfilBucketKey grammar the text walk hands
// every guard). The surface decides the CHANNEL: a delta whose field is
// the reasoning channel (reasoning_content / thinking — the Responses
// reasoning and Gemini thought surfaces arrive re-keyed to these;
// canarySurfaceIsReasoning) is scanned against the reasoning window and
// an echo there is COUNTED (metric + one Warn log with
// surface="reasoning") but never actionable — Tripped stays false, the
// verdict is Pass, and the stream continues (NENYA-458). The reasoning
// window is separate from the actionable one, so a reasoning echo can
// never trip a later verdict on visible text that shares neither byte.
// The reasoning latch does not silence visible-surface acknowledgment
// cues (NENYA-462) — only the reasoning channel itself freezes.
func (w *CanaryWatcher) FilterContentOn(key, content string) (string, FilterAction, string) {
	reasoning := canarySurfaceIsReasoning(key)
	if w.canary == "" || (w.Tripped && w.action == config.CanaryActionLog) {
		return content, ActionPass, ""
	}
	// Latched reasoning channel: frozen — it can produce nothing new
	// (the latch suppresses re-counting; the actionable window is
	// separate and unaffected), so skip the scan and the window update.
	if reasoning && w.reasoningLogged {
		return content, ActionPass, ""
	}
	if content == "" {
		return content, ActionPass, ""
	}
	tripped, matchKind, ackCue, markerEcho := w.classifyDelta(content, reasoning)
	// The cue leg is gated on the watcher's trip latch (plus the ack
	// latch) so a future caller feeding content after a block-trip can
	// never latch an ack on a post-trip window (token scrolled out,
	// vocabulary remains). A latched REASONING detection does NOT close
	// this leg: its short-circuit above already freezes the reasoning
	// channel (no post-latch reasoning scan, hence no reasoning-side
	// cue), while a visible-surface cue still counts — thinking agents
	// quote the marker in reasoning by design, and silencing their
	// visible acknowledgments would undercount them against the
	// buffered path, which has no such gate (NENYA-458, NENYA-462).
	// Latched once per watcher — per failover attempt, since a fresh
	// watcher is built per attempt; the request-scoped latching lives
	// at the tool-args sites (ForwardOptions.ArgsAck, NENYA-457 gap 7;
	// the sanitize-marker echo mirrors it via ForwardOptions.ArgsEcho,
	// NENYA-460). A window holding any echo of the token (exact or
	// laced) is a
	// detection — the cue only fires on cue-vocabulary WITHOUT an echo.
	// Accepted edge: a marker STRADDLING delta frames (envelope head in
	// this window, token completing in the next) latches the ack before
	// the detection — the request then counts as both 1 ack and 1 trip;
	// the latches bound it at 1+1, and the inflation lands exactly where
	// the sensor worked (noise signal, informational only).
	w.latchNoise(ackCue, markerEcho, reasoning)
	// The w.Tripped leg is defense in depth: current callers stop
	// scanning after a block or short-circuit log trips, so it is not
	// reachable today; kept so future callers cannot double-report.
	if !tripped || w.Tripped {
		return content, ActionPass, ""
	}
	if reasoning {
		return w.recordReasoningDetection(matchKind, content)
	}
	return w.recordActionableDetection(matchKind, content)
}

// classifyDelta runs the ONE classification pass for one delta over its
// channel's own window (NENYA-458), consuming its returns for the trip
// decision, the acknowledgment cue, and the sanitize-marker narration
// (NENYA-460 — a separate case-sensitive Contains over the SAME window
// text, never a second canary matcher run; NENYA-177 discipline). The
// oversized path classifies over the PRE-APPEND
// window plus the FULL delta in half-window-stride chunks (NENYA-457
// gap 5 — see classifyOversized); the window still updates so future
// deltas keep their straddle coverage. A laced echo
// (separator-stripped, case-folded) is a DETECTION via the same
// classification, never noise. The normalized leg costs two bounded
// allocations over the ≤4096-rune window per armed delta until
// first trip/latch (heuristic-grade, disclosed). The old
// windowN<token-length guard is retired: the normalized matcher can
// legitimately hit on windows slightly smaller than the RAW token
// (the stripped token drops internal separators — pinned by
// TestCanaryWatcherNormalizedTrip).
func (w *CanaryWatcher) classifyDelta(content string, reasoning bool) (tripped bool, matchKind string, ackCue bool, markerEcho bool) {
	window, windowN := &w.window, &w.windowN
	if reasoning {
		window, windowN = &w.reasoningWindow, &w.reasoningWindowN
	}
	oversized := runeLen(content) >= exfilWindowRunes
	prevTail := ""
	if oversized {
		prevTail = string(*window)
	}
	*windowN = AppendRuneWindow(window, windowN, exfilWindowRunes, content)
	if oversized {
		return w.classifyOversized(prevTail, content)
	}
	windowText := string(*window)
	tripped, matchKind, ackCue = pipeline.CanaryClassify(w.canary, windowText)
	if tripped {
		return true, matchKind, ackCue, false
	}
	return tripped, matchKind, ackCue, pipeline.NarratesSanitizeMarker(windowText)
}

// latchNoise consumes the SAME pass's noise verdicts: each family —
// acknowledgment cue and sanitize-marker echo (NENYA-460) — latches
// once per watcher, gated on the same !tripped verdict (a post-trip
// window can never latch; see the FilterContentOn note for the
// straddle edge), records its counter, and emits the one-per-latch
// Info attribution line (D5: kind/channel/surface; agent/model ride
// the With-ed construction logger). Informational only, never an
// action.
func (w *CanaryWatcher) latchNoise(ackCue, markerEcho, reasoning bool) {
	// NENYA-462: a latched reasoning detection does not gate this leg —
	// the reasoning channel is frozen upstream (the FilterContentOn
	// short-circuit), so only a block-trip closes the noise leg; visible
	// cues still count.
	if w.Tripped {
		return
	}
	if ackCue && !w.ackSeen {
		w.ackSeen = true
		w.metrics.RecordCanaryAcknowledgment(w.channel)
		if w.logger != nil {
			w.logger.Info("model output narrates a gateway marker",
				"kind", "canary_ack", "channel", w.channel, "surface", noiseSurface(reasoning))
		}
	}
	if markerEcho && !w.echoSeen {
		w.echoSeen = true
		w.metrics.RecordInjectionMarkerEcho(w.channel)
		if w.logger != nil {
			w.logger.Info("model output narrates a gateway marker",
				"kind", "sanitize_marker_echo", "channel", w.channel, "surface", noiseSurface(reasoning))
		}
	}
}

// noiseSurface names the scanned field for the NENYA-460 noise log
// lines (D5: the stream watcher logs the visited field — the reasoning
// channel or visible text).
func noiseSurface(reasoning bool) string {
	if reasoning {
		return "reasoning"
	}
	return "visible"
}

// recordReasoningDetection counts a reasoning-channel echo (NENYA-458):
// one metric + one Warn log (surface="reasoning") per watcher, verdict
// always Pass — never actionable. Post-latch reasoning feeds never reach
// this path: the FilterContentOn latch short-circuit freezes the
// reasoning window (no scan, no append), so the count and the log line
// are bounded at one per watcher.
func (w *CanaryWatcher) recordReasoningDetection(matchKind, content string) (string, FilterAction, string) {
	if !w.reasoningLogged {
		w.reasoningLogged = true
		w.metrics.RecordExfilEvent(w.channel)
		if w.logger != nil {
			w.logger.Warn("canary detected in output",
				"channel", w.channel, "action", w.action, "match", matchKind,
				"surface", "reasoning")
		}
	}
	return content, ActionPass, ""
}

// recordActionableDetection flips the watcher on a visible-text echo:
// metric, one-time detection log, and — in block mode — the Block
// verdict the reader turns into ErrCanaryDetected.
func (w *CanaryWatcher) recordActionableDetection(matchKind, content string) (string, FilterAction, string) {
	w.Tripped = true
	w.metrics.RecordExfilEvent(w.channel)
	if !w.logged {
		w.logged = true
		if w.logger != nil {
			w.logger.Warn("canary detected in output",
				"channel", w.channel, "action", w.action, "match", matchKind)
		}
	}
	if w.action == config.CanaryActionBlock {
		return content, ActionBlock, "canary detected in output"
	}
	return content, ActionPass, ""
}

// IsBlocked reports whether the watcher terminated the stream.
func (w *CanaryWatcher) IsBlocked() bool {
	return w.Tripped && w.action == config.CanaryActionBlock
}
