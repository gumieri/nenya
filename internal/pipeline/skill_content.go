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
// (c255b375's sibling hardening, work item 901e40cb): the envelope is the
// same untrusted_content delimiter pair the spotlight applies, so the
// injection scanner still sees the text and the canary tripwire still
// covers the injected context.

// Skill provenance sources (the envelope's source attribute).
const (
	SkillSourceRepo = "skill:repo"
	SkillSourceMCP  = "skill:mcp"
)

// SkillBlock is one detected skill-shaped region of message content.
type SkillBlock struct {
	Content string
	Start   int // byte offset of the block's first byte
	End     int // byte offset one past the block's last byte
	Source  string
}

var (
	skillTagOpenRe  = regexp.MustCompile(`(?is)<skill\b[^>]*>`)
	skillTagCloseRe = regexp.MustCompile(`(?i)</skill\s*>`)
	// skillFrontmatterKeyRe matches the SKILL.md frontmatter keys on a body
	// line (name:/description: are the identifying pair).
	skillFrontmatterKeyRe  = regexp.MustCompile(`(?mi)^(name|description):\s*\S`)
	frontmatterDelimiterRe = regexp.MustCompile(`(?m)^---\s*$`)
	// Derived from the production envelope constants (QuoteMeta'd), so a
	// future tag-spelling change cannot silently break the spans.
	envelopeOpenRe  = regexp.MustCompile(`(?is)` + regexp.QuoteMeta(spotlightOpenPrefix) + `[^>]*>`)
	envelopeCloseRe = regexp.MustCompile(`(?i)` + regexp.QuoteMeta(spotlightClose))
	fenceLineRe     = regexp.MustCompile("(?m)^```[^\\n]*$")
)

// envelopeSpans returns the byte ranges of gateway-authored
// untrusted_content envelopes in content (each open paired with the next
// close after it). Skill detection skips blocks inside these spans:
// history re-enters the interceptor chain on every request, and a block
// already enveloped on an earlier turn must not stack envelopes.
func envelopeSpans(content string) [][2]int {
	opens := envelopeOpenRe.FindAllStringIndex(content, -1)
	closes := envelopeCloseRe.FindAllStringIndex(content, -1)
	spans := make([][2]int, 0, len(opens))
	ci := 0
	for _, open := range opens {
		for ci < len(closes) && closes[ci][0] < open[1] {
			ci++
		}
		if ci >= len(closes) {
			break
		}
		spans = append(spans, [2]int{open[0], closes[ci][1]})
		ci++
	}
	return spans
}

// inSpans reports whether [start,end) lies inside any span.
func inSpans(spans [][2]int, start, end int) bool {
	for _, span := range spans {
		if start >= span[0] && end <= span[1] {
			return true
		}
	}
	return false
}

// ExtractSkillBlocks finds skill-shaped instruction blocks in message
// content, left to right, skipping blocks already inside a gateway-authored
// envelope (idempotence across requests): <skill>…</skill> tag blocks,
// SKILL.md-style frontmatter blocks (a --- pair whose body carries
// name:/description: keys), and fenced blocks whose info string is a skill
// reference.
func ExtractSkillBlocks(content string) []SkillBlock {
	spans := envelopeSpans(content)
	blocks := make([]SkillBlock, 0, 4)
	blocks = appendTagSkillBlocks(blocks, content, spans)
	blocks = appendFrontmatterSkillBlocks(blocks, content, spans)
	blocks = appendFencedSkillBlocks(blocks, content, spans)
	// Positional order + overlap drop: the caller replaces blocks
	// right-to-left, so offsets must descend; overlapping detections
	// (a fence inside a tag block) envelope once, leftmost wins.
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

// appendTagSkillBlocks appends <skill>…</skill> tag blocks.
func appendTagSkillBlocks(blocks []SkillBlock, content string, spans [][2]int) []SkillBlock {
	for _, open := range skillTagOpenRe.FindAllStringIndex(content, -1) {
		close := -1
		for _, c := range skillTagCloseRe.FindAllStringIndex(content, -1) {
			if c[0] >= open[1] {
				close = c[1]
				break
			}
		}
		if close < 0 {
			continue // unterminated: not a skill block, left verbatim
		}
		if inSpans(spans, open[0], close) {
			continue
		}
		blocks = append(blocks, SkillBlock{
			Content: content[open[0]:close],
			Start:   open[0],
			End:     close,
			Source:  SkillSourceRepo,
		})
	}
	return blocks
}

// appendFrontmatterSkillBlocks appends SKILL.md-style frontmatter blocks
// (a --- pair whose body carries name:/description: keys).
func appendFrontmatterSkillBlocks(blocks []SkillBlock, content string, spans [][2]int) []SkillBlock {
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
		close := bodyStart + endLoc[1]
		if !skillFrontmatterKeyRe.MatchString(body) {
			continue
		}
		if inSpans(spans, loc[0], close) {
			continue
		}
		blocks = append(blocks, SkillBlock{
			Content: content[loc[0]:close],
			Start:   loc[0],
			End:     close,
			Source:  SkillSourceRepo,
		})
	}
	return blocks
}

// appendFencedSkillBlocks appends fenced blocks with a skill info string.
func appendFencedSkillBlocks(blocks []SkillBlock, content string, spans [][2]int) []SkillBlock {
	for _, fence := range fenceLineRe.FindAllStringIndex(content, -1) {
		info := strings.TrimSpace(strings.TrimPrefix(content[fence[0]:fence[1]], "```"))
		lower := strings.ToLower(info)
		if lower != "skill" && !strings.Contains(lower, "skill.md") {
			continue
		}
		// The closing fence is the next fence line after this one.
		next := -1
		for _, other := range fenceLineRe.FindAllStringIndex(content, -1) {
			if other[0] > fence[1] {
				next = other[1]
				break
			}
		}
		if next < 0 {
			continue
		}
		if inSpans(spans, fence[0], next) {
			continue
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

// SkillInterceptor envelops skill-shaped instruction blocks in message
// content as untrusted data. Priority 13: after the spotlight's history
// enveloping (12), before the injection scanner (15) — the injection
// scanner still sees the enveloped text. Strict: enveloping is a security
// surface, an operational failure must not forward raw skill instructions.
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

// CanHandle reports whether skill enveloping applies to this request.
func (s *SkillInterceptor) CanHandle(ctx context.Context, req *InterceptRequest) bool {
	if ctx.Err() != nil {
		return false
	}
	return s.resolveSkills(req)
}

// Strict implements StrictInterceptor.
func (s *SkillInterceptor) Strict() bool { return true }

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

// Process envelopes every detected skill block in the payload's messages.
// The envelope is inert data (untrusted_content delimiters with a skill
// provenance source); the injected context it joins already carries the
// canary tripwire's coverage.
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
		switch content := msg["content"].(type) {
		case string:
			out, n := s.envelopeText(content, &preamblePending)
			if n > 0 {
				msg["content"] = out
				enveloped += n
			}
		case []interface{}:
			changed := false
			for _, partRaw := range content {
				part, ok := partRaw.(map[string]interface{})
				if !ok {
					continue
				}
				text, ok := part["text"].(string)
				if !ok {
					continue
				}
				out, n := s.envelopeText(text, &preamblePending)
				if n > 0 {
					part["text"] = out
					enveloped += n
					changed = true
				}
			}
			if changed {
				msg["content"] = content
			}
		}
	}
	if enveloped == 0 {
		return &InterceptResult{Payload: req.Payload, Skip: true}, nil
	}
	s.metrics.RecordSkillBlocksEnveloped(enveloped)
	return &InterceptResult{Payload: req.Payload}, nil
}

// envelopeText replaces every detected skill block with its envelope,
// right-to-left so the byte offsets stay valid. The FIRST enveloped block
// in a request carries the preamble (exactly one rule per request).
func (s *SkillInterceptor) envelopeText(content string, preamblePending *bool) (string, int) {
	blocks := ExtractSkillBlocks(content)
	if len(blocks) == 0 {
		return content, 0
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		block := blocks[i]
		envelope := SpotlightDelimiters(block.Content, block.Source)
		if *preamblePending {
			envelope = SpotlightPreamble + "\n\n" + envelope
			*preamblePending = false
		}
		content = content[:block.Start] + envelope + content[block.End:]
	}
	return content, len(blocks)
}
