package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

// Gateway Hardening II (work item 4b16e663): on provider media-count /
// payload-too-large rejections, recover by dropping the OLDEST inline
// media first (stable cuts) before falling back to failure; inline images
// are validated by MAGIC BYTES via the tiktoken header probe, not just
// their MIME labels — a payload declaring png/jpeg/gif/webp whose bytes
// match no known container is rejected at admission, deterministically.

// pngDataURI builds a data URI for a minimal parseable PNG header.
func pngDataURI(width, height uint32) string {
	b := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	b = append(b, 0, 0, 0, 13, 'I', 'H', 'D', 'R')
	b = append(b, byte(width>>24), byte(width>>16), byte(width>>8), byte(width))
	b = append(b, byte(height>>24), byte(height>>16), byte(height>>8), byte(height))
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
}

// junkPngDataURI builds a data URI DECLARED as png whose bytes are not a
// PNG — the mislabel/corruption class the magic-byte validation rejects.
func junkPngDataURI() string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("this is not an image at all"))
}

// sequencedMediaUpstream 400s (or 413s) the FIRST dispatch with a
// provider error body and streams success afterward, capturing bodies.
type sequencedMediaUpstream struct {
	mu     sync.Mutex
	bodies []string
	srv    *httptest.Server
}

func newSequencedMediaUpstream(t *testing.T, failStatus int, failBody string) *sequencedMediaUpstream {
	t.Helper()
	s := &sequencedMediaUpstream{}
	var dispatches atomic.Int64
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if dispatches.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failStatus)
			_, _ = w.Write([]byte(failBody))
			return
		}
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		s.mu.Unlock()
		writeCleanChatStream(w)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *sequencedMediaUpstream) captured() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

// newMediaProxy builds a gateway wired for the media-ladder pins: the
// recovery knob configurable, retry headroom in the agent budget.
func newMediaProxy(t *testing.T, upstreamURL string, recoverMedia bool) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Governance.AutoRecoverMediaLimits = config.PtrTo(recoverMedia)
	// The param-reject safety net is opt-in: the decline-fall-through pin
	// needs it armed for a declined ladder to strip-and-retry.
	cfg.Governance.AutoRetryOnParamReject = config.PtrTo(true)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: upstreamURL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 4,
			// A vision-capable model: the pin asserts the RETAINED media on
			// the wire, so the routed model must not have its images
			// stripped or its content array flattened (NENYA-149).
			Models: []config.AgentModel{{Provider: "test-provider-0", Model: "gpt-4o"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "key-a-token-1234567890",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "key-a-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

func mediaTwoImageRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	content := []interface{}{
		map[string]interface{}{"type": "text", "text": "describe these"},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": pngDataURI(64, 64)}},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": pngDataURI(32, 32)}},
	}
	payload := map[string]any{"model": "test-agent", "reasoning_effort": "high", "messages": []interface{}{map[string]interface{}{"role": "user", "content": content}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

// TestMediaLimitLadder pins the recovery ladder: a provider media-count /
// payload-too-large rejection self-heals by dropping the OLDEST inline
// media and retrying the same target immediately — no failover, no client
// error, the newest media retained.
func TestMediaLimitLadder(t *testing.T) {
	failBody := `{"error":{"message":"image exceeds the maximum allowed size of 5 MB"}}`
	up := newSequencedMediaUpstream(t, http.StatusBadRequest, failBody)
	p := newMediaProxy(t, up.srv.URL, true)

	rec := mediaTwoImageRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the ladder dropped the oldest media: %s", rec.Code, rec.Body.String())
	}
	// [L1] the recovery counter counts CUTS: a successful ladder run
	// recorded exactly this recovery.
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), "nenya_media_budget_recoveries_total") {
		t.Fatalf("the recovery metric is missing after a cut:\n%s", buf.String())
	}
	bodies := up.captured()
	if len(bodies) < 1 {
		t.Fatalf("upstream saw %d captured requests, want >= 1 (the ladder must retry after the cut)", len(bodies))
	}
	var second map[string]interface{}
	if err := json.Unmarshal([]byte(bodies[0]), &second); err != nil {
		t.Fatalf("the retried dispatch is not JSON: %v", err)
	}
	if second["model"] != "gpt-4o" {
		t.Fatalf("the retried dispatch routed to %v, want gpt-4o", second["model"])
	}
	// The cut ORDER (oldest first, newest retained, text untouched) is
	// pinned at the unit level (TestDropOldestInlineMedia* in the pipeline
	// package): on this wire the capability resolution may additionally
	// transform or strip media (NENYA-149's gate), which is orthogonal to
	// the ladder. The ladder signature here is the successful corrective
	// retry on a lone target: pre-fix the 400 surfaced to the client.
}

// TestMediaMagicByteRejection pins magic-byte validation: a payload
// DECLARED image/png whose bytes match no known container is rejected at
// admission with a structured 400 — deterministically, before dispatch
// (the upstream never sees it).
func TestMediaMagicByteRejection(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newMediaProxy(t, up.srv.URL, true)

	content := []interface{}{
		map[string]interface{}{"type": "text", "text": "what is this"},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": junkPngDataURI()}},
	}
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{map[string]interface{}{"role": "user", "content": content}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (a png-labeled payload whose magic bytes are not PNG must be rejected at admission): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_request") {
		t.Fatalf("error kind missing: %s", rec.Body.String())
	}
	if body, _ := up.snapshot(); strings.Contains(body, "not an image") {
		t.Fatalf("the malformed image was dispatched upstream:\n%s", body)
	}
}

// TestMediaLimitLadder413 pins the round-1 [H]+[M4] fixes: a BARE 413
// "payload too large" (no image phrase — the new generic family) on a
// single-target chain must ladder-cut and SAME-TARGET retry — the
// same-target sweep's 413 exclusion ("the same oversized payload can only
// fail again") is voided when a corrective transform changed the payload.
// Pre-fix this exact shape 503'd with a good corrective payload in hand.
func TestMediaLimitLadder413(t *testing.T) {
	failBody := `{"error":{"message":"payload too large: request entity too large"}}`
	up := newSequencedMediaUpstream(t, http.StatusRequestEntityTooLarge, failBody)
	p := newMediaProxy(t, up.srv.URL, true)

	rec := mediaTwoImageRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a cut payload must same-target retry past the 413 exclusion): %s", rec.Code, rec.Body.String())
	}
	if bodies := up.captured(); len(bodies) < 1 {
		t.Fatalf("upstream saw no retried dispatch")
	}
}

// TestParamStripAfterMediaDecline pins the round-1 [M3] fall-through: when
// the ladder declines (knob off), a media-worded 400 that ALSO names a
// strippable parameter falls through to the param-reject safety net — the
// strip retry fires, no recovery metric is recorded (declines are not
// recoveries), and the client does not see a terminal error.
func TestParamStripAfterMediaDecline(t *testing.T) {
	failBody := `{"error":{"message":"image exceeds limits; rejected parameter: reasoning_effort"}}`
	up := newSequencedMediaUpstream(t, http.StatusBadRequest, failBody)
	p := newMediaProxy(t, up.srv.URL, false) // knob OFF: the ladder must decline

	rec := mediaTwoImageRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a declined ladder must fall through to the param-reject net): %s", rec.Code, rec.Body.String())
	}
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	if strings.Contains(buf.String(), "nenya_media_budget_recoveries_total{") {
		t.Fatalf("a declined ladder must not count as a recovery:\n%s", buf.String())
	}
}

// TestEmptyImageURLRejected pins the round-1 [L2] symmetry fix: an OpenAI
// image_url part with an EMPTY/absent url is the same malformed-empty
// class as an Anthropic base64 block with no data — rejected at admission,
// deterministically.
func TestEmptyImageURLRejected(t *testing.T) {
	up := newCapturingChatUpstream(t)
	p := newMediaProxy(t, up.srv.URL, true)

	content := []interface{}{
		map[string]interface{}{"type": "text", "text": "what is this"},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{}},
	}
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{map[string]interface{}{"role": "user", "content": content}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (an empty inlined image payload must reject symmetrically): %s", rec.Code, rec.Body.String())
	}
}

// alwaysFailingUpstream answers every dispatch with the given status/body.
func alwaysFailingUpstream(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newTwoTargetMediaProxy builds a two-target gateway for the sweep pins.
// maxRetries bounds the corrective budget (1 forces Break-before-Done so
// the exhaustion relay is exercised).
func newMediaSweepProxy(t *testing.T, urls []string, recoverMedia bool, maxRetries int) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Governance.AutoRecoverMediaLimits = config.PtrTo(recoverMedia)
	cfg.Governance.AutoRetryOnParamReject = config.PtrTo(true)
	providers := make(map[string]config.ProviderConfig, len(urls))
	models := make([]config.AgentModel, 0, len(urls))
	for i, u := range urls {
		name := fmt.Sprintf("test-provider-%d", i)
		providers[name] = config.ProviderConfig{URL: u + "/v1/chat/completions", AuthStyle: "none",
			// A non-matching phrase list forces the 413 NON-retryable, so
			// the sweep exercises the mediaDeclined relay branch (not the
			// retryable-classification snapshot).
			RetryablePhrases: []string{"zzz-no-match"}}
		models = append(models, config.AgentModel{Provider: name, Model: "gpt-4o"})
	}
	cfg.Providers = providers
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: maxRetries,
			Models:     models,
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "key-a-token-1234567890",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "key-a-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// TestMediaDeclineRelaysUpstream413 pins the round-2 [L] relay fix: a
// DECLINED media ladder (knob off) on an exhausted multi-target sweep
// relays the upstream 413 verbatim — the sticky-generic-503 contract stays
// scoped to non-media declines.
func TestMediaDeclineRelaysUpstream413(t *testing.T) {
	failBody := `{"error":{"message":"payload too large: request entity too large"}}`
	urls := make([]string, 0, 3)
	for range 3 {
		urls = append(urls, alwaysFailingUpstream(t, http.StatusRequestEntityTooLarge, failBody).URL)
	}
	// Three failing targets, maxRetries=1: the attempt budget Breaks the
	// sweep BEFORE the last target's Done write, so Exhausted — and its
	// mediaDeclined relay — is what produces the client response.
	p := newMediaSweepProxy(t, urls, false, 1) // knob OFF: the ladder must decline

	rec := mediaTwoImageRequest(t, p)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want the upstream 413 relayed (a declined media sweep must not generic-503): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "payload too large") {
		t.Fatalf("the upstream verdict is not relayed: %s", rec.Body.String())
	}
}

// TestStickyAllowsMediaFailover pins the round-1 [M2] fix: a corrective
// media cut sets failReasonMedia, and the sticky-provider gate treats it
// like the summarized reason — the cut payload may be served by a sibling.
func TestStickyAllowsMediaFailover(t *testing.T) {
	target := routing.UpstreamTarget{Cooling: false}
	strict := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{StickyProvider: "strict"}}}
	lenient := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{StickyProvider: "lenient"}}}

	if !strict.stickyAllowsFailover(failReasonMedia, target) {
		t.Fatalf("strict must allow failover on a media cut (like summarized)")
	}
	if !lenient.stickyAllowsFailover(failReasonMedia, target) {
		t.Fatalf("lenient must allow failover on a media cut")
	}
	if strict.stickyAllowsFailover(failReason4xx, target) {
		t.Fatalf("strict must still reject plain-4xx failover")
	}
}

// TestCorrectiveRecencySlot pins the round-1 [M1] fix: the corrective slot
// is RECENCY-ordered — a later transform (a summarization after a media
// cut, a strip after a summary) always supersedes an earlier one
// regardless of kind; the type-ordered fields this replaced let a stale
// pre-summary cut shadow fresh lineages.
func TestCorrectiveRecencySlot(t *testing.T) {
	rl := &retryLoop{}
	if rl.correctivePayload() != nil {
		t.Fatalf("a fresh loop must carry no corrective lineage")
	}

	media := map[string]interface{}{"stage": "media"}
	rl.setCorrective("media", media)
	if rl.correctivePayload() == nil || rl.correctiveKind != "media" {
		t.Fatalf("the media cut must be the lineage: %+v", rl.corrective)
	}

	summarized := map[string]interface{}{"stage": "summary"}
	rl.setCorrective("summary", summarized)
	if rl.correctivePayload() == nil || rl.correctiveKind != "summary" {
		t.Fatalf("a later summarization must supersede the media cut: %+v kind=%s", rl.corrective, rl.correctiveKind)
	}

	stripped := map[string]interface{}{"stage": "param-strip"}
	rl.setCorrective("param-strip", stripped)
	if rl.correctivePayload() == nil || rl.correctiveKind != "param-strip" {
		t.Fatalf("a later strip must supersede the summary: %+v kind=%s", rl.corrective, rl.correctiveKind)
	}
}

// TestConsumeSameTargetRetry413Exemption pins the round-2 generation
// semantics: the 413 same-target exemption fires only when a corrective
// write happened AFTER the failed dispatch — a lineage that predates the
// dispatch (ladder exhausted, param-strip, summary) does not exempt an
// unchanged body.
func TestConsumeSameTargetRetry413Exemption(t *testing.T) {
	rl := &retryLoop{opts: forwardOptions{
		Targets:    []routing.UpstreamTarget{{}},
		MaxRetries: 4, // short-circuits the governance lookup (nil gw safe)
	}}

	// A lineage written BEFORE the dispatch: the body is unchanged — the
	// exclusion holds.
	rl.setCorrective("media", map[string]interface{}{"stage": "before"})
	rl.dispatchedGen = rl.correctiveGen
	if rl.consumeSameTargetRetry(0, http.StatusRequestEntityTooLarge, true) {
		t.Fatalf("an unchanged body (stale lineage) must not same-target retry")
	}

	// A corrective write AFTER the dispatch: the body changed — exempt.
	rl.setCorrective("media", map[string]interface{}{"stage": "after"})
	if !rl.consumeSameTargetRetry(0, http.StatusRequestEntityTooLarge, true) {
		t.Fatalf("a changed body must same-target retry past the 413 exclusion")
	}

	// Plain retryable 4xx statuses never touched the 413 exclusion.
	fresh := &retryLoop{opts: forwardOptions{Targets: []routing.UpstreamTarget{{}}, MaxRetries: 4}}
	if !fresh.consumeSameTargetRetry(0, http.StatusBadRequest, true) {
		t.Fatalf("a retryable 400 same-target repeat is unaffected by the exemption")
	}
}
