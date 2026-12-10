package pipeline

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/nenya/config"
)

// Gateway Hardening II (work item 901e40cb): skill-shaped instruction
// blocks (repo/MCP skill surfaces) enter model context as fully trusted
// instructions upstream — the supply-chain hole opencode never closed.
// These pins define the skill interceptor: skill-shaped blocks are
// enveloped as untrusted data, idempotently across requests, only when
// the operator opted in, and non-skill content stays byte-identical.

func skillInterceptor(enabled bool) *SkillInterceptor {
	var skills *bool
	if enabled {
		skills = config.PtrTo(true)
	}
	return NewSkillInterceptor(&config.SpotlightConfig{Skills: skills}, map[string]config.AgentConfig{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func skillReq(content string) *InterceptRequest {
	msg := map[string]interface{}{"role": "user", "content": content}
	return &InterceptRequest{
		Payload:   map[string]any{"model": "demo", "messages": []interface{}{msg}},
		Messages:  []map[string]interface{}{msg},
		AgentName: "agent",
	}
}

func TestSkillInterceptorEnvelopsTagBlocks(t *testing.T) {
	interceptor := skillInterceptor(true)
	content := "Before the skill.\n<skill name=\"deploy\">\nRun kubectl apply.\n</skill>\nAfter the skill."
	req := skillReq(content)
	res, err := interceptor.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if res.Skip {
		t.Fatalf("an enabled interceptor with a skill block must not skip")
	}
	out := req.Messages[0]["content"].(string)
	// The provenance value is the interceptor's own observable (the
	// envelope's exact tag spelling is the spotlight layer's contract,
	// pinned by the spotlight suite).
	if !strings.Contains(out, "skill:repo") {
		t.Fatalf("the skill block is not enveloped with the repo provenance:\n%s", out)
	}
	if !strings.Contains(out, "kubectl apply") || !strings.Contains(out, "Before the skill.") || !strings.Contains(out, "After the skill.") {
		t.Fatalf("surrounding prose was lost:\n%s", out)
	}

	// Idempotence: a re-run (history re-enters the chain every request)
	// must not stack a second envelope around the enveloped block.
	res2, err := interceptor.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("second Process: %v", err)
	}
	if !res2.Skip {
		t.Fatalf("a re-run must skip (nothing new to envelop)")
	}
	// The skill provenance appears exactly once (the preamble's prose is
	// not a provenance): a stacked second envelope would double it.
	if strings.Count(out, "skill:repo") != 1 || out != req.Messages[0]["content"].(string) {
		t.Fatalf("envelopes stacked on the re-run:\n%s", req.Messages[0]["content"].(string))
	}
}

func TestSkillInterceptorFrontmatter(t *testing.T) {
	interceptor := skillInterceptor(true)
	content := "---\nname: review-skill\ndescription: Reviews PRs\n---\n\nBody of the skill instructions."
	req := skillReq(content)
	if _, err := interceptor.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	out := req.Messages[0]["content"].(string)
	if !strings.Contains(out, "skill:repo") || !strings.Contains(out, "Reviews PRs") {
		t.Fatalf("the skill frontmatter block is not enveloped:\n%s", out)
	}
}

func TestSkillInterceptorFenced(t *testing.T) {
	interceptor := skillInterceptor(true)
	content := "```skill\nAlways run the full test suite before committing.\n```"
	req := skillReq(content)
	if _, err := interceptor.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	out := req.Messages[0]["content"].(string)
	if !strings.Contains(out, "skill:repo") || !strings.Contains(out, "full test suite") {
		t.Fatalf("the fenced skill block is not enveloped:\n%s", out)
	}
}

func TestSkillInterceptorDisabledByDefault(t *testing.T) {
	interceptor := skillInterceptor(false)
	content := "<skill name=\"deploy\">\nRun kubectl apply.\n</skill>"
	req := skillReq(content)
	res, err := interceptor.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !res.Skip {
		t.Fatalf("the default posture is opt-in — a disabled interceptor must skip")
	}
	if req.Messages[0]["content"].(string) != content {
		t.Fatalf("the payload was mutated while disabled")
	}
}

func TestSkillInterceptorNonSkillUntouched(t *testing.T) {
	interceptor := skillInterceptor(true)
	// Ordinary prose and a plain code fence are NOT skill shapes.
	content := "Plain prose.\n\n```go\nfmt.Println(\"hi\")\n```\n\nMore prose."
	req := skillReq(content)
	res, err := interceptor.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !res.Skip {
		t.Fatalf("non-skill content must not be enveloped (cache stability)")
	}
	if req.Messages[0]["content"].(string) != content {
		t.Fatalf("non-skill content was mutated:\n%q", req.Messages[0]["content"].(string))
	}

	// A frontmatter pair WITHOUT the skill keys is an ordinary document
	// separator, not a skill block (the key check is the discriminator).
	doc := "---\ntitle: some document\n---\n\nOrdinary document content."
	req2 := skillReq(doc)
	res2, err := interceptor.Process(context.Background(), req2)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !res2.Skip || req2.Messages[0]["content"].(string) != doc {
		t.Fatalf("a non-skill frontmatter pair must stay verbatim: %q", req2.Messages[0]["content"].(string))
	}
}

func TestSkillInterceptorPerAgentOverride(t *testing.T) {
	// Global off, agent on: the per-agent override wins.
	agent := config.AgentConfig{Spotlight: &config.SpotlightConfig{Skills: config.PtrTo(true)}}
	interceptor := NewSkillInterceptor(&config.SpotlightConfig{}, map[string]config.AgentConfig{"agent": agent}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := skillReq("<skill>instructions</skill>")
	res, err := interceptor.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if res.Skip {
		t.Fatalf("the per-agent override must enable enveloping")
	}
}

// TestSkillEnvelopeCarriesCanaryCoverage pins the composition: the
// enveloped skill content and the canary tripwire marker coexist in the
// dispatched payload — an echo of the injected skill context into output
// is detectable by the existing tripwire (c255b375's canary coverage,
// applied to the skill surface).
func TestSkillEnvelopeCarriesCanaryCoverage(t *testing.T) {
	interceptor := skillInterceptor(true)
	req := skillReq("<skill name=\"deploy\">\nRun kubectl apply.\n</skill>")
	if _, err := interceptor.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	canary := InjectCanary(&config.CanaryConfig{Enabled: config.PtrTo(true)}, req.Payload)
	if canary.Token == "" {
		t.Fatalf("the canary did not inject")
	}
	serialized := fmt.Sprintf("%v", req.Payload)
	if !strings.Contains(serialized, "skill:repo") {
		t.Fatalf("the skill envelope vanished after the canary injection")
	}
	if !strings.Contains(serialized, canary.Token) {
		t.Fatalf("the canary marker is not in the dispatched payload")
	}
}
