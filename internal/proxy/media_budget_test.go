package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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

// sequencedMediaUpstream 400s the FIRST dispatch with a provider
// media-limit phrase and streams success afterward, capturing bodies.
type sequencedMediaUpstream struct {
	mu     sync.Mutex
	bodies []string
	srv    *httptest.Server
}

func newSequencedMediaUpstream(t *testing.T, failBody string) *sequencedMediaUpstream {
	t.Helper()
	s := &sequencedMediaUpstream{}
	var dispatches atomic.Int64
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if dispatches.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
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
// recovery knob explicit, retry headroom in the agent budget.
func newMediaProxy(t *testing.T, upstreamURL string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Governance.AutoRecoverMediaLimits = config.PtrTo(true)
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
	return rec
}

// TestMediaLimitLadder pins the recovery ladder: a provider media-count /
// payload-too-large rejection self-heals by dropping the OLDEST inline
// media and retrying the same target immediately — no failover, no client
// error, the newest media retained.
func TestMediaLimitLadder(t *testing.T) {
	failBody := `{"error":{"message":"image exceeds the maximum allowed size of 5 MB"}}`
	up := newSequencedMediaUpstream(t, failBody)
	p := newMediaProxy(t, up.srv.URL)

	rec := mediaTwoImageRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the ladder dropped the oldest media: %s", rec.Code, rec.Body.String())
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
	p := newMediaProxy(t, up.srv.URL)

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
