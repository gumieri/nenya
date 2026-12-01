package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	mcpproxy "github.com/nenya/internal/proxy/mcp"
	"github.com/nenya/internal/testutil"
)

// NENYA-370 stream-through pins. The buffered MCP loop withholds every
// response until the loop ends (one replay Write); stream-through must
// forward frames to the client as they arrive, splice at the first
// MCP-named tool-call delta, and keep the buffered behavior for every
// opt-out (disabled, guarded agents, non-OpenAI client formats).

// writeCountRecorder counts Write calls on the way to the recorder: the
// buffered loop replays the whole buffer as ONE write, so a per-frame
// forwarded stream is distinguishable by count alone.
type writeCountRecorder struct {
	*httptest.ResponseRecorder
	writes int
}

func (w *writeCountRecorder) Write(p []byte) (int, error) {
	w.writes++
	return w.ResponseRecorder.Write(p)
}

// Flush satisfies http.Flusher (the loop's flush writer probes for it).
func (w *writeCountRecorder) Flush() {}

// scriptedUpstream serves a scripted sequence of SSE rounds keyed by
// dispatch order, one Write per frame, and captures every request body so
// tests can assert the tool-result append.
type scriptedUpstream struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  int
	bodies []string
}

func newScriptedUpstream(t *testing.T, rounds ...string) *scriptedUpstream {
	t.Helper()
	s := &scriptedUpstream{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readAllString(r)
		s.mu.Lock()
		idx := s.calls
		s.calls++
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		if idx >= len(rounds) {
			idx = len(rounds) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range strings.Split(rounds[idx], "\n\n") {
			if frame == "" {
				continue
			}
			_, _ = w.Write([]byte(frame + "\n\n"))
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *scriptedUpstream) snapshot() (int, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, append([]string(nil), s.bodies...)
}

func readAllString(r *http.Request) (string, error) {
	b, err := io.ReadAll(r.Body)
	return string(b), err
}

const (
	// streamRoundNoTool is a content-only round (two content deltas, a
	// finish, [DONE]).
	streamRoundNoTool = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" then more\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
		"data: [DONE]\n\n"

	// streamRoundToolCall is round 1 of the splice test: content prefix,
	// then an MCP-named tool call, finish tool_calls, [DONE].
	streamRoundToolCall = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Let me \"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"look that up.\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"memory__test_tool\",\"arguments\":\"\"}}]}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"query\\\":\\\"pin\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	// streamRoundAnswer is the post-tool round: plain content answer.
	streamRoundAnswer = "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"The answer is 4.\"}}]}\n\n" +
		"data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":6,\"total_tokens\":16}}\n\n" +
		"data: [DONE]\n\n"

	// streamRoundClientTool is a complete NON-MCP (client-side) tool call:
	// the client must receive it intact so it can execute the tool.
	streamRoundClientTool = "data: {\"id\":\"c3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"running the tests.\"}}]}\n\n" +
		"data: {\"id\":\"c3\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_c\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"{\\\"cmd\\\":\\\"go test\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c3\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"

	// streamRoundMixed is round 1 of the mixed test: a COMPLETE client tool
	// call followed by an MCP-named call in the same round. The tap must
	// suppress the whole tool-call region once the MCP name is seen (a
	// truncated client tool call must never reach the client).
	streamRoundMixed = "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"checking things.\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_c\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"{\\\"cmd\\\":\\\"go test\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"memory__test_tool\",\"arguments\":\"{\\\"query\\\":\\\"pin\\\"}\"}}]}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
)

// streamThroughProxyFor builds the budget-harness proxy with the given
// upstream behind the fallback chain, the mock MCP server attached, and the
// agent's stream_through set to the given value.
func streamThroughProxyFor(t *testing.T, upstreamURL string, streamThrough bool) (*Proxy, *gateway.NenyaGateway) {
	t.Helper()
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: upstreamURL, AuthStyle: "none"}}, config.ApiKey{}, 600, 10_000_000)
	attachTestMCPClient(t, gw)
	gw.Config.Agents["test-agent"].MCP.StreamThrough = config.PtrTo(streamThrough)
	return p, gw
}

// TestStreamThroughNoToolCallStreamsProgressively is the primary pin: with
// stream_through enabled and a content-only upstream round, the client
// receives the frames PROGRESSIVELY (a write per frame) instead of the
// buffered loop's single end-of-loop replay write. Pre-fix this fails:
// the buffered loop writes exactly once.
func TestStreamThroughNoToolCallStreamsProgressively(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundNoTool)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.writes < 3 {
		t.Fatalf("write calls = %d, want >= 3 (progressive per-frame streaming, not one replay write)", rec.writes)
	}
	body := rec.Body.String()
	for _, want := range []string{"\"content\":\"ok\"", "\"content\":\" then more\"", "\"finish_reason\":\"stop\"", "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("streamed body missing %q: %s", want, body)
		}
	}
	calls, _ := up.snapshot()
	if calls != 1 {
		t.Fatalf("upstream dispatched %d times, want 1", calls)
	}
}

// TestStreamThroughToolCallExecutesAndStreamsAnswer pins the splice: the
// MCP-named tool-call frames never reach the client, the tool executes
// (round 2 dispatched with the tool result appended), and the client sees
// the round-1 content prefix followed by the round-2 answer.
func TestStreamThroughToolCallExecutesAndStreamsAnswer(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundToolCall, streamRoundAnswer)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	calls, bodies := up.snapshot()
	if calls != 2 {
		t.Fatalf("upstream dispatched %d times, want 2 (tool round + answer round)", calls)
	}
	if len(bodies) == 2 && !strings.Contains(bodies[1], "\"role\":\"tool\"") {
		t.Fatalf("round 2 payload missing the tool result message: %s", bodies[1])
	}
	body := rec.Body.String()
	for _, want := range []string{"Let me ", "look that up.", "The answer is 4.", "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("streamed body missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "memory__test_tool") {
		t.Fatalf("MCP tool-call frames leaked to the client: %s", body)
	}
	if strings.Contains(body, "\"finish_reason\":\"tool_calls\"") {
		t.Fatalf("round-1 finish_reason leaked to the client: %s", body)
	}
}

// TestStreamThroughDisabledKeepsBufferedReplay pins the opt-out: without
// stream_through the loop keeps the single end-of-loop replay write.
func TestStreamThroughDisabledKeepsBufferedReplay(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundNoTool)
	p, _ := streamThroughProxyFor(t, up.srv.URL, false)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.writes != 1 {
		t.Fatalf("write calls = %d, want exactly 1 (buffered replay preserved when stream_through is off)", rec.writes)
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("replayed body incomplete: %s", rec.Body.String())
	}
}

// TestStreamThroughClientToolCallStreamsToEnd pins the client-tool path: a
// non-MCP tool call is forwarded COMPLETE (the client executes it), the
// loop does not intercept it, and no MCP execution happens.
func TestStreamThroughClientToolCallStreamsToEnd(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundClientTool)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	calls, _ := up.snapshot()
	if calls != 1 {
		t.Fatalf("upstream dispatched %d times, want 1 (client tool calls are not the loop's business)", calls)
	}
	body := rec.Body.String()
	for _, want := range []string{"\"name\":\"client_tool\"", "go test", "\"finish_reason\":\"tool_calls\"", "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("client tool call not forwarded intact, missing %q: %s", want, body)
		}
	}
}

// TestStreamThroughMixedRoundSplicesAtMCPTool pins the mixed-round hazard:
// when a round carries BOTH a client tool call and an MCP call, forwarding
// stops at the MCP-named delta (a truncated client tool call must never
// reach the client); after the loop executes the MCP tool, the re-dispatch
// re-emits the client tool call and THAT copy is forwarded intact.
func TestStreamThroughMixedRoundSplicesAtMCPTool(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundMixed, streamRoundClientTool)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	calls, bodies := up.snapshot()
	if calls != 2 {
		t.Fatalf("upstream dispatched %d times, want 2 (mixed round + re-dispatch)", calls)
	}
	if len(bodies) == 2 && !strings.Contains(bodies[1], "\"role\":\"tool\"") {
		t.Fatalf("round 2 payload missing the MCP tool result: %s", bodies[1])
	}
	body := rec.Body.String()
	if strings.Contains(body, "memory__test_tool") {
		t.Fatalf("MCP tool-call frames leaked to the client: %s", body)
	}
	// The round-1 client_tool call (truncated region) must not appear; the
	// round-2 copy must appear exactly once, complete.
	if got := strings.Count(body, "\"name\":\"client_tool\""); got != 1 {
		t.Fatalf("client_tool occurrences = %d, want exactly 1 (the round-2 copy): %s", got, body)
	}
	if !strings.Contains(body, "\"finish_reason\":\"tool_calls\"") {
		t.Fatalf("round-2 finish_reason missing: %s", body)
	}
}

// TestStreamThroughEligibility pins the eligibility gate: OpenAI-family
// client formats are eligible, Anthropic/Gemini/Responses clients keep the
// buffered path (their replay is a format conversion, not a passthrough).
func TestStreamThroughEligibility(t *testing.T) {
	p, gw := streamThroughProxyFor(t, "http://127.0.0.1:1/sse", true)
	host := p.mcpHost()
	agent := gw.Config.Agents["test-agent"]

	for _, tc := range []struct {
		sourceFormat string
		want         bool
	}{
		{"", true},
		{"openai", true},
		{"anthropic", false},
		{"gemini", false},
		{"openai-responses", false},
	} {
		if got := mcpproxy.StreamThroughEligible(host, gw, agent, "test-agent", tc.sourceFormat, "", nil); got != tc.want {
			t.Fatalf("StreamThroughEligible(sourceFormat=%q) = %v, want %v", tc.sourceFormat, got, tc.want)
		}
	}
	// Opt-out: stream_through disabled is never eligible.
	gw.Config.Agents["test-agent"].MCP.StreamThrough = config.PtrTo(false)
	if mcpproxy.StreamThroughEligible(host, gw, agent, "test-agent", "openai", "", nil) {
		t.Fatal("disabled stream_through must not be eligible")
	}
	// Canary-active requests keep the buffered loop (the tripwire needs the
	// full-buffer verdict before the first byte).
	gw.Config.Agents["test-agent"].MCP.StreamThrough = config.PtrTo(true)
	if mcpproxy.StreamThroughEligible(host, gw, agent, "test-agent", "openai", "canary-token", nil) {
		t.Fatal("canary-active request must not be eligible")
	}
	// NENYA-360 round-1 review pin (HIGH): the cloak's restore is armed
	// per request but GROWS mid-loop (the rescan cloaks appended tool
	// results into the shared map) — a request-start snapshot of an EMPTY
	// map cannot see that, so the cloak stage being armed at all
	// (StemRestoreMap non-nil per its ForwardOptions contract) keeps the
	// buffered loop. Nil (cloak disabled) stays eligible.
	if mcpproxy.StreamThroughEligible(host, gw, agent, "test-agent", "openai", "", map[string]string{}) {
		t.Fatal("an armed cloak session (even an empty map) must keep the buffered loop: mid-loop rescan renderings would otherwise forward raw")
	}
}

// streamRoundCombinedFinish is the combined OpenAI shape: the FINAL tool
// delta rides the same chunk as finish_reason. The region must resolve here
// (never held), so the client receives the complete call + finish.
const streamRoundCombinedFinish = "data: {\"id\":\"c4\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"calling the client tool.\"}}]}\n\n" +
	"data: {\"id\":\"c4\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_d\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"{\\\"cmd\\\":\\\"go vet\\\"}\"}}],\"finish_reason\":\"tool_calls\"}}]}\n\n" +
	"data: [DONE]\n\n"

// TestStreamThroughCombinedFinishShape pins the combined shape: a
// finish_reason riding the final tool-call delta resolves the region (the
// review's zero-truncation hole — held-forever would swallow the call).
func TestStreamThroughCombinedFinishShape(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundCombinedFinish)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	for _, want := range []string{"\"name\":\"client_tool\"", "go vet", "\"finish_reason\":\"tool_calls\"", "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("combined-shape call not delivered, missing %q: %s", want, body)
		}
	}
}

// streamRoundTruncated ends mid-tool-region: the client tool call's args
// never complete, there is no finish and no [DONE]. The buffered replay
// would have delivered the partial tail verbatim — stream-through must too.
const streamRoundTruncated = "data: {\"id\":\"c5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"starting the run.\"}}]}\n\n" +
	"data: {\"id\":\"c5\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_e\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"{\\\"cmd\\\":\\\"go\"}}]}}]}\n\n"

// TestStreamThroughTruncatedRegionFlushesAtEOF pins the end-of-round
// disposition: a region still open at EOF is flushed verbatim (the buffered
// replay's tail), never silently dropped.
func TestStreamThroughTruncatedRegionFlushesAtEOF(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundTruncated)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	if !strings.Contains(body, "\"name\":\"client_tool\"") {
		t.Fatalf("truncated region dropped: %s", body)
	}
	if !strings.Contains(body, "go") {
		t.Fatalf("held args tail dropped: %s", body)
	}
}

// streamRoundReasoningInterleaved holds the region across an interleaved
// non-tool frame (a reasoning delta between the name delta and the args
// continuation) — flushing on "content means resolved" would put a
// truncated call on the wire.
const streamRoundReasoningInterleaved = "data: {\"id\":\"c6\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"on it.\"}}]}\n\n" +
	"data: {\"id\":\"c6\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_f\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"\"}}]}}]}\n\n" +
	"data: {\"id\":\"c6\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"planning the invocation\"}}]}\n\n" +
	"data: {\"id\":\"c6\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"cmd\\\":\\\"go build\\\"}\"}}]}}]}\n\n" +
	"data: {\"id\":\"c6\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: [DONE]\n\n"

// TestStreamThroughRegionHoldsAcrossInterleavedFrames pins the hold: every
// frame between the tool-region open and its resolution holds (in order),
// so the client sees the COMPLETE call — never a truncated one.
func TestStreamThroughRegionHoldsAcrossInterleavedFrames(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundReasoningInterleaved)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	// The args ride JSON-in-JSON (escaped on the wire): assert the plain
	// fragment, not the quoted form.
	if !strings.Contains(body, "go build") {
		t.Fatalf("args continuation missing: %s", body)
	}
	// The call must arrive complete: the name delta and the args in the same
	// delivered stream, with the finish after them.
	nameIdx := strings.Index(body, "\"name\":\"client_tool\"")
	argsIdx := strings.Index(body, "go build")
	finishIdx := strings.Index(body, "\"finish_reason\":\"tool_calls\"")
	if nameIdx < 0 || argsIdx < nameIdx || finishIdx < argsIdx {
		t.Fatalf("delivery order broken (name=%d args=%d finish=%d): %s", nameIdx, argsIdx, finishIdx, body)
	}
}

// TestStreamThroughMixedFormatChainFallsBackToBuffering pins the per-round
// target gate: an OpenAI-format target that fails over to an
// anthropic-format target buffers the anthropic round and delivers the
// CONVERTED client frames — raw Anthropic SSE never reaches an OpenAI
// client.
func TestStreamThroughMixedFormatChainFallsBackToBuffering(t *testing.T) {
	// p1 always fails 500; p2 serves anthropic-format SSE.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(fail.Close)
	anth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"converted answer\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n"))
	}))
	t.Cleanup(anth.Close)

	cfg := testutil.MinimalConfig()
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.MaxRetryAttempts = 0
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {URL: fail.URL, AuthStyle: "none"},
		"p2": {URL: anth.URL, AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models: []config.AgentModel{
				{Provider: "p1", Model: "test-model"},
				{Provider: "p2", Model: "test-model", Format: "anthropic"},
			},
			MCP: &config.AgentMCPConfig{Servers: []string{"memory"}, StreamThrough: config.PtrTo(true)},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys:     map[string]config.ApiKey{"k": {Name: "k", Token: "budget-key-token-1234567890", Roles: []string{"user"}, Enabled: true}},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, newTestLogger())
	p := &Proxy{}
	p.StoreGateway(gw)
	attachTestMCPClient(t, gw)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	if strings.Contains(body, "message_start") || strings.Contains(body, "content_block_delta") {
		t.Fatalf("raw Anthropic frames reached the OpenAI client: %s", body)
	}
	// The buffered conversion ran (the anthropic round arrived as OpenAI
	// chat.completion.chunk frames + [DONE], not raw passthrough).
	if !strings.Contains(body, "chat.completion.chunk") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("the converted round missing: %s", body)
	}
}

// TestStreamThroughFailedRedispatchWritesTerminator pins the terminator:
// when a spliced round's re-dispatch exhausts every target, the
// already-started client stream ends with an in-band error event + [DONE] —
// never bare EOF.
func TestStreamThroughFailedRedispatchWritesTerminator(t *testing.T) {
	var calls int
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range strings.Split(streamRoundToolCall, "\n\n") {
				if frame == "" {
					continue
				}
				_, _ = w.Write([]byte(frame + "\n\n"))
			}
			return
		}
		http.Error(w, "upstream exploded", http.StatusInternalServerError)
	}))
	t.Cleanup(up.Close)
	p, _ := streamThroughProxyFor(t, up.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	if !strings.Contains(body, "look that up.") {
		t.Fatalf("round-1 prefix missing: %s", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls < 2 {
		t.Fatalf("upstream dispatched %d times, want >= 2 (the re-dispatch happened and failed)", calls)
	}
	// Exact terminator shape: an error event, then a final [DONE], then
	// NOTHING (bare EOF after the prefix is the regression this pins).
	lastDone := strings.LastIndex(body, "data: [DONE]")
	if lastDone < 0 {
		t.Fatalf("no [DONE] terminator: %s", body)
	}
	if tail := body[lastDone+len("data: [DONE]\n\n"):]; tail != "" {
		t.Fatalf("bytes after the final [DONE]: %q", tail)
	}
	errIdx := strings.LastIndex(body[:lastDone], "data: {\"error\"")
	if errIdx < 0 {
		t.Fatalf("no in-band error event before the final [DONE]: %s", body)
	}
	if !strings.Contains(body[errIdx:lastDone], "All upstream providers failed") {
		t.Fatalf("the error event does not carry the failure: %s", body[errIdx:lastDone])
	}
}

// streamRoundHeldClientTool splits the client tool call across
// deltas: the region holds across every delta until the finish resolves it,
// then delivers the complete call — never a truncated one.
const streamRoundHeldClientTool = "data: {\"id\":\"c7\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"running it.\"}}]}\n\n" +
	"data: {\"id\":\"c7\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_g\",\"type\":\"function\",\"function\":{\"name\":\"client_tool\",\"arguments\":\"\"}}]}}]}\n\n" +
	"data: {\"id\":\"c7\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"cmd\\\":\\\"go\"}}]}}]}\n\n" +
	"data: {\"id\":\"c7\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\" test\\\"}\"}}]}}]}\n\n" +
	"data: {\"id\":\"c7\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: [DONE]\n\n"

// TestStreamThroughClientToolHeldUntilResolution pins the split-args client
// tool call: the region holds across the argument deltas and delivers the
// COMPLETE call at resolution — every delta present, the round's finish
// frame after them, and exactly one [DONE].
func TestStreamThroughClientToolHeldUntilResolution(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundHeldClientTool)
	p, _ := streamThroughProxyFor(t, up.srv.URL, true)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	if !strings.Contains(body, "go") || !strings.Contains(body, " test") {
		t.Fatalf("held deltas missing at resolution: %s", body)
	}
	if !strings.Contains(body, "\"finish_reason\":\"tool_calls\"") {
		t.Fatalf("finish missing: %s", body)
	}
	if strings.Count(body, "data: [DONE]") != 1 {
		t.Fatalf("exactly one [DONE] expected: %s", body)
	}
}

// TestStreamThroughExhaustionWritesTerminator pins the exhaustion path:
// max_iterations reached after a spliced round → in-band terminator.
func TestStreamThroughExhaustionWritesTerminator(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundToolCall)
	p, gw := streamThroughProxyFor(t, up.srv.URL, true)
	gw.Config.Agents["test-agent"].MCP.MaxIterations = 1

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	body := rec.Body.String()
	if !strings.Contains(body, "look that up.") {
		t.Fatalf("round-1 prefix missing: %s", body)
	}
	if !strings.Contains(body, "\"error\"") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("exhaustion terminator missing: %s", body)
	}
}

// TestStreamThroughEmptyResponseFailsOver pins NENYA-258 parity under the
// tap: a 200-with-no-SSE first target fails over to the second (the void
// must not be served, and the failure must not be wiped by an outcome
// record).
func TestStreamThroughEmptyResponseFailsOver(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	t.Cleanup(empty.Close)
	up := newScriptedUpstream(t, streamRoundNoTool)

	cfg := testutil.MinimalConfig()
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.MaxRetryAttempts = 0
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {URL: empty.URL, AuthStyle: "none"},
		"p2": {URL: up.srv.URL, AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy: "fallback",
			Models: []config.AgentModel{
				{Provider: "p1", Model: "test-model"},
				{Provider: "p2", Model: "test-model"},
			},
			MCP: &config.AgentMCPConfig{Servers: []string{"memory"}, StreamThrough: config.PtrTo(true)},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys:     map[string]config.ApiKey{"k": {Name: "k", Token: "budget-key-token-1234567890", Roles: []string{"user"}, Enabled: true}},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, newTestLogger())
	p := &Proxy{}
	p.StoreGateway(gw)
	attachTestMCPClient(t, gw)

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	if !strings.Contains(rec.Body.String(), "\"finish_reason\":\"stop\"") {
		t.Fatalf("the second target's answer missing: %s", rec.Body.String())
	}
	calls, _ := up.snapshot()
	if calls != 1 {
		t.Fatalf("second target dispatched %d times, want 1 (the void failed over)", calls)
	}
}

// TestStreamThroughGuardedAgentKeepsBuffered pins the egress-guard opt-out:
// an agent with the exfil guard enabled never takes the stream-through path
// (the guard verdict needs the full buffer before the first byte).
func TestStreamThroughGuardedAgentKeepsBuffered(t *testing.T) {
	up := newScriptedUpstream(t, streamRoundNoTool)
	p, gw := streamThroughProxyFor(t, up.srv.URL, true)
	gw.Config.Governance.ExfilGuard = &config.ExfilGuardConfig{Enabled: config.PtrTo(true)}

	rec := &writeCountRecorder{ResponseRecorder: httptest.NewRecorder()}
	p.ServeHTTP(rec, budgetRequest())

	if rec.writes != 1 {
		t.Fatalf("write calls = %d, want exactly 1 (guarded agent keeps the buffered replay)", rec.writes)
	}
	if !strings.Contains(rec.Body.String(), "\"finish_reason\":\"stop\"") {
		t.Fatalf("replayed body incomplete: %s", rec.Body.String())
	}
}
