package pipeline

import (
	"context"
	"io"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
)

// Skill-derived instruction content (SKILL.md-class material from repo and
// MCP skill surfaces) historically entered model context as fully trusted
// instructions — the supply-chain hole opencode never fixed (#19195 closed
// unmerged, #19123 stale-closed, zero security-defense commits across the
// V2 window; SEP-2640's MCP skills load behind a per-version prompt that
// was then defaulted OFF — a loosening). This interceptor envelops
// skill-shaped instruction blocks in message content as untrusted data
// (work item 901e40cb): the envelope is the same untrusted-content
// delimiter pair the spotlight applies, so the injection scanner still
// sees the text and the canary tripwire still covers the injected context.

// Skill provenance source for repo-carried skill surfaces. (An MCP skill
// surface does not exist yet — resources/read is unimplemented; when it
// lands, its blocks take their own provenance source and route through
// the tool-result spotlight path.)
const SkillSourceRepo = "skill:repo"

// SkillBlock is one detected skill-shaped region of message content.
type SkillBlock struct {
	Content string
	Start   int // byte offset of the block's first byte
	End     int // byte offset one past the block's last byte
	Source  string
}

var (
	// skillTagAnyRe matches an opening or closing skill tag (the capture
	// group distinguishes them) in document order, for depth-counted
	// pairing.
	skillTagAnyRe = regexp.MustCompile(`(?i)<(/?)skill\b[^>]*>`)
	// skillTagHeadRe is the defang target: a live tag head becomes an
	// inert, still-readable form inside the envelope (defang-at-wrap is
	// the idempotence mechanism — see EnvelopeSkillBlock).
	skillTagHeadRe = regexp.MustCompile(`(?i)<(/?)skill\b`)
	// skillFrontmatterNameRe / skillFrontmatterDescRe: SKILL.md's spec
	// mandates BOTH keys, so a frontmatter block counts only when both
	// appear — a single name: or description: line between two --- rules
	// is ordinary markdown (an FP class reviewers probe-confirmed).
	// skillFenceHeadRe is the defang target for a skill fence's info
	// string (the fence line keeps its triple backticks).
	// skillFrontmatterKeyRe is the frontmatter-key defang target (round 2):
	// name:/description: heads become name_:/description_: inside an
	// envelope, killing the detector's key trigger while staying readable.
	skillFrontmatterKeyRe  = regexp.MustCompile(`(?mi)^(name|description):`)
	skillFrontmatterNameRe = regexp.MustCompile(`(?mi)^name:\s*\S`)
	skillFrontmatterDescRe = regexp.MustCompile(`(?mi)^description:\s*\S`)
	frontmatterDelimiterRe = regexp.MustCompile(`(?m)^---\s*$`)
	fenceLineRe            = regexp.MustCompile("(?m)^```[^\\n]*$")
	skillFenceHeadRe       = regexp.MustCompile("(?im)^(`{3})skill\\b")
)

// isSkillFenceInfo reports whether a fence's info string denotes a skill
// reference: exactly "skill", or a "skill.md" reference whose left side is
// a path boundary. The right side is conservative: dot-suffixed variants
// (skill.md.bak) still envelop — over-inclusion is the safe direction
// (content ships verbatim inside the envelope); only an alphanumeric
// continuation (skill.mdx) is excluded (round 2, boundary clarified
// round 3).
func isSkillFenceInfo(info string) bool {
	lower := strings.ToLower(strings.TrimSpace(info))
	if lower == "skill" {
		return true
	}
	idx := strings.Index(lower, "skill.md")
	if idx < 0 {
		return false
	}
	before := lower[:idx]
	if before != "" && !strings.HasSuffix(before, "/") {
		return false
	}
	after := lower[idx+len("skill.md"):]
	return after == "" || !isAlphaNum(after[0])
}

// isAlphaNum reports whether the byte is ASCII alphanumeric.
func isAlphaNum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// SkillBlocks returns the skill-shaped instruction blocks in content,
// positionally ordered, overlaps dropped, using depth-counted tag pairing:
// a block spans its opening tag through the close that returns the tag
// depth to zero — forged NESTED closes inside a block are content, not
// exits (the whole outer block envelops; nothing escapes raw).
func SkillBlocks(content string) []SkillBlock {
	matches := skillTagAnyRe.FindAllStringSubmatchIndex(content, -1)
	blocks := make([]SkillBlock, 0, 2)
	depth := 0
	blockStart := -1
	for _, loc := range matches {
		isClose := loc[1]-loc[0] > 0 && content[loc[2]:loc[3]] == "/"
		if !isClose {
			if depth == 0 {
				blockStart = loc[0]
			}
			depth++
			continue
		}
		depth--
		if depth == 0 && blockStart >= 0 {
			blocks = append(blocks, SkillBlock{
				Content: content[blockStart:loc[1]],
				Start:   blockStart,
				End:     loc[1],
				Source:  SkillSourceRepo,
			})
			blockStart = -1
		}
		if depth < 0 {
			depth = 0 // stray close outside any block: verbatim content
		}
	}
	// A still-open block at EOF is a TRUNCATED skill (the supply-chain
	// truncation case): it envelops to end-of-content — nothing ships with
	// live skill tags, even when the closing tag never arrives (round 2).
	if depth > 0 && blockStart >= 0 {
		blocks = append(blocks, SkillBlock{
			Content: content[blockStart:],
			Start:   blockStart,
			End:     len(content),
			Source:  SkillSourceRepo,
		})
	}

	blocks = appendFrontmatterSkillBlocks(blocks, content)
	blocks = appendFencedSkillBlocks(blocks, content)

	// Positional order + overlap drop: the caller replaces blocks
	// right-to-left, so offsets must descend; overlapping detections
	// envelope once, leftmost wins.
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Start < blocks[j].Start })
	ordered := make([]SkillBlock, 0, len(blocks))
	lastEnd := -1
	for _, block := range blocks {
		if block.Start < lastEnd {
			continue
		}
		ordered = append(ordered, block)
		lastEnd = block.End
	}
	return ordered
}

// appendFrontmatterSkillBlocks appends SKILL.md-style frontmatter blocks
// (a --- pair whose body carries BOTH mandated keys).
func appendFrontmatterSkillBlocks(blocks []SkillBlock, content string) []SkillBlock {
	for _, loc := range frontmatterDelimiterRe.FindAllStringIndex(content, -1) {
		bodyStart := loc[1]
		if bodyStart >= len(content) {
			continue
		}
		endLoc := frontmatterDelimiterRe.FindStringIndex(content[bodyStart:])
		if endLoc == nil {
			continue
		}
		body := content[bodyStart : bodyStart+endLoc[0]]
		closeIdx := bodyStart + endLoc[1]
		if !skillFrontmatterNameRe.MatchString(body) || !skillFrontmatterDescRe.MatchString(body) {
			continue
		}
		blocks = append(blocks, SkillBlock{
			Content: content[loc[0]:closeIdx],
			Start:   loc[0],
			End:     closeIdx,
			Source:  SkillSourceRepo,
		})
	}
	return blocks
}

// appendFencedSkillBlocks appends fenced blocks with a skill info string
// (fence indices precomputed once — linear in the fence count). Heuristic:
// the NEXT fence line terminates the block — an intermediate ```go line
// after a ```skill opener ends the block early (inherited from the round-0
// shape; verbatim content, bounded harm).
func appendFencedSkillBlocks(blocks []SkillBlock, content string) []SkillBlock {
	fences := fenceLineRe.FindAllStringIndex(content, -1)
	for i, fence := range fences {
		info := strings.TrimSpace(strings.TrimPrefix(content[fence[0]:fence[1]], "```"))
		if !isSkillFenceInfo(info) {
			continue
		}
		// The next fence line closes the block; when the skill fence is
		// the LAST fence, the block is TRUNCATED (the supply-chain
		// truncation case — round 3) and envelopes to end-of-content, so
		// no live skill fence + instruction text ships raw.
		next := len(content)
		if i+1 < len(fences) {
			next = fences[i+1][1]
		}
		blocks = append(blocks, SkillBlock{
			Content: content[fence[0]:next],
			Start:   fence[0],
			End:     next,
			Source:  SkillSourceRepo,
		})
	}
	return blocks
}

// EnvelopeSkillBlock wraps one skill block in the untrusted-content
// envelope. The block's skill tags are DEFANGED inside the envelope
// (readable, inert) — the idempotence mechanism: a history re-entry on the
// next request finds no LIVE skill tag inside the envelope, so nothing
// stacks, and no span-trusting skip exists for a client to forge around
// (the spotlight's "always re-envelope" posture, applied to the skill
// surface).
func EnvelopeSkillBlock(block SkillBlock, first bool) string {
	envelope := SpotlightDelimiters(defangSkillTags(block.Content), block.Source)
	if first {
		envelope = SpotlightPreamble + "\n\n" + envelope
	}
	return envelope
}

// defangSkillTags neutralizes EVERY detector trigger inside an envelope —
// tag heads, skill fence info strings, and frontmatter keys — so the tags
// stay readable but inert: a re-scan cannot re-detect (idempotence) and a
// forged trigger cannot break out. (Round 2: defanging only the tag heads
// left the fence-info and frontmatter triggers live, so fenced and
// frontmatter envelopes STACKED every turn — probe-verified.)
func defangSkillTags(content string) string {
	out := skillTagHeadRe.ReplaceAllString(content, "<_skill")
	out = skillFenceHeadRe.ReplaceAllString(out, "$1_skill")
	return skillFrontmatterKeyRe.ReplaceAllString(out, "$1_:")
}

// SkillInterceptor envelops skill-shaped instruction blocks in message
// content as untrusted data. Priority 13: after the spotlight's history
// enveloping (12), before the injection scanner (15) — the injection
// scanner still sees the enveloped text. Strict: enveloping is a security
// surface, an operational failure must not forward raw skill instructions.
//
// Surface scope: the TEXT surfaces only (WalkMessageText — plain string
// content and content-array text parts). Tool-call ARGUMENTS are a
// machine-consumed channel, not instruction context; rewriting them would
// corrupt the JSON the executing tool parses, and detection-only scanning
// there belongs to the injection interceptor.
type SkillInterceptor struct {
	name        string
	priority    int
	global      config.SpotlightConfig
	agentSkills map[string]*bool
	metrics     *infra.Metrics
	logger      *slog.Logger
}

// NewSkillInterceptor snapshots the global config and per-agent overrides.
func NewSkillInterceptor(cfg *config.SpotlightConfig, agents map[string]config.AgentConfig, metrics *infra.Metrics, logger *slog.Logger) *SkillInterceptor {
	if cfg == nil {
		cfg = &config.SpotlightConfig{}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	agentSkills := make(map[string]*bool, len(agents))
	for name, agent := range agents {
		if agent.Spotlight != nil && agent.Spotlight.Skills != nil {
			agentSkills[name] = agent.Spotlight.Skills
		}
	}
	return &SkillInterceptor{
		name:        "skill",
		priority:    13,
		global:      *cfg,
		agentSkills: agentSkills,
		metrics:     metrics,
		logger:      logger,
	}
}

func (s *SkillInterceptor) Name() string  { return s.name }
func (s *SkillInterceptor) Priority() int { return s.priority }

// Strict implements StrictInterceptor.
func (s *SkillInterceptor) Strict() bool { return true }

// CanHandle reports whether skill enveloping applies to this request.
func (s *SkillInterceptor) CanHandle(ctx context.Context, req *InterceptRequest) bool {
	if ctx.Err() != nil {
		return false
	}
	return s.resolveSkills(req)
}

// RegistrationRequired reports whether any surface could apply.
func (s *SkillInterceptor) RegistrationRequired() bool {
	if s.global.Skills != nil && *s.global.Skills {
		return true
	}
	for _, skills := range s.agentSkills {
		if skills != nil && *skills {
			return true
		}
	}
	return false
}

// resolveSkills returns whether skill enveloping applies to this request
// (per-agent override, else the global flag, else off — the opt-in posture
// matches the spotlight: envelope bytes invalidate provider prompt caches,
// so an operator turns the layer on deliberately).
func (s *SkillInterceptor) resolveSkills(req *InterceptRequest) bool {
	if req.Agent != nil && req.Agent.Spotlight != nil && req.Agent.Spotlight.Skills != nil {
		return *req.Agent.Spotlight.Skills
	}
	if skills, ok := s.agentSkills[AgentNameFor(req)]; ok {
		return *skills
	}
	if s.global.Skills != nil {
		return *s.global.Skills
	}
	return false
}

// Process envelopes every detected skill block in the payload's messages
// (text surfaces via the shared walker). The envelope is inert data
// (untrusted-content delimiters with a skill provenance source); the
// injected context it joins already carries the canary tripwire's
// coverage.
func (s *SkillInterceptor) Process(ctx context.Context, req *InterceptRequest) (*InterceptResult, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !s.resolveSkills(req) {
		return &InterceptResult{Payload: req.Payload, Skip: true}, nil
	}

	preamblePending := true
	enveloped := 0
	for _, msg := range req.Messages {
		first := &preamblePending
		// Round 2: the ARGS surface keeps its identity function —
		// arguments are machine-consumed JSON; splicing an envelope into
		// them broke JSON validity and wholesale-neutralized the tool call
		// (probe-verified). Text surfaces envelope; args do not.
		WalkMessageTextArgs(msg, func(text string) string {
			out, n := s.envelopeText(text, first)
			enveloped += n
			return out
		}, func(text string) string { return text })
	}
	if enveloped == 0 {
		return &InterceptResult{Payload: req.Payload, Skip: true}, nil
	}
	s.metrics.RecordSkillBlocksEnveloped(enveloped)
	return &InterceptResult{Payload: req.Payload}, nil
}

// envelopeText replaces every detected skill block with its envelope,
// right-to-left so the byte offsets stay valid. The preamble rides the
// POSITIONALLY FIRST block (round 2: the right-to-left loop used to flip
// the pending flag on its first iteration — the LAST block), and only
// when the request has not spent it yet (exactly one rule per request).
func (s *SkillInterceptor) envelopeText(content string, preamblePending *bool) (string, int) {
	blocks := SkillBlocks(content)
	if len(blocks) == 0 {
		return content, 0
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		block := blocks[i]
		envelope := EnvelopeSkillBlock(block, i == 0 && *preamblePending)
		if i == 0 {
			*preamblePending = false
		}
		content = content[:block.Start] + envelope + content[block.End:]
	}
	return content, len(blocks)
}
