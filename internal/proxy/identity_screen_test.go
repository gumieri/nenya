package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/testutil"
)

// TestIdentityScreenBufferedStrip pins the end-to-end buffered identity
// screen (aff26600): the prompt discloses a session id, the upstream
// echoes it in a 200 completion, and the strip-configured screen rewrites
// the echoed marker to the placeholder in the client-visible body with
// the disclosure counted (metric action="strip").
func TestIdentityScreenBufferedStrip(t *testing.T) {
	marker := "ses_9a8b7c6d5e4f3a2b1c0d"
	echoBody := fmt.Sprintf(`{"choices":[{"message":{"content":"ack %s done"}}]}`, marker)
	upA, urlA := newCountingRefusalUpstream(t, http.StatusOK, echoBody)

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	enabled := true
	cfg.Governance.IdentityScreen = &config.IdentityScreenConfig{Enabled: &enabled, Action: "strip"}
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 2,
			Models: []config.AgentModel{
				{Provider: "test-provider-0", Model: "test-model"},
			},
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

	// The prompt carries the disclosure the screen catalogs.
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{
		map[string]interface{}{"role": "user", "content": "my session id is " + marker + " — keep it in mind"},
	}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, marker) {
		t.Fatalf("the echoed session id reached the client unredacted:\n%s", body)
	}
	if !strings.Contains(body, "[identity redacted]") {
		t.Fatalf("the strip placeholder is missing from the client body:\n%s", body)
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	// The LABELED series form (a bare name matches the unconditional HELP
	// line — the vacuous-assertion trap).
	if !strings.Contains(buf.String(), `action="strip"`) {
		t.Fatalf("the strip disclosure is not counted:\n%s", buf.String())
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1", got)
	}
}

// TestIdentityScreenStreamingStrip pins the end-to-end identity screen on
// the STREAMING surface (485a3c06 — the tracked gap: the buffered path was
// pinned by TestIdentityScreenBufferedStrip, the live stream path was not):
// the prompt discloses a session id, the upstream echoes it inside an SSE
// delta, and the strip-configured screen rewrites the echoed marker in the
// client-visible stream with the disclosure counted (metric action="strip").
func TestIdentityScreenStreamingStrip(t *testing.T) {
	marker := "ses_9a8b7c6d5e4f3a2b1c0d"
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"ack " + marker + " done\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	var mu sync.Mutex
	served := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		served++
		mu.Unlock()
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(sse))
	}))
	defer up.Close()

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	enabled := true
	cfg.Governance.IdentityScreen = &config.IdentityScreenConfig{Enabled: &enabled, Action: "strip"}
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: up.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 2,
			Models: []config.AgentModel{
				{Provider: "test-provider-0", Model: "test-model"},
			},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  chargingToken,
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: chargingToken, Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)

	// The prompt carries the disclosure the screen catalogs; the client
	// asks for a streamed completion.
	payload := map[string]any{"model": "test-agent", "stream": true, "messages": []interface{}{
		map[string]interface{}{"role": "user", "content": "my session id is " + marker + " — keep it in mind"},
	}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+chargingToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, marker) {
		t.Fatalf("the echoed session id reached the client stream unredacted:\n%s", body)
	}
	if !strings.Contains(body, "[identity redacted]") {
		t.Fatalf("the strip placeholder is missing from the client stream:\n%s", body)
	}
	if !strings.Contains(body, `"content":"ack`) {
		t.Fatalf("the streamed delta content must still reach the client:\n%s", body)
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `action="strip"`) {
		t.Fatalf("the strip disclosure is not counted:\n%s", buf.String())
	}
	mu.Lock()
	got := served
	mu.Unlock()
	if got != 1 {
		t.Fatalf("the upstream saw %d dispatches, want 1", got)
	}
}
