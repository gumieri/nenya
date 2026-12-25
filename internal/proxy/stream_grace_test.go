package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/testutil"
)

// NENYA-484 pins: the bounded post-disconnect drain. With
// governance.usage.stream_disconnect_grace_seconds > 0, a client disconnect
// no longer tears the upstream down immediately — the gateway keeps reading
// (never relaying) under the grace so the terminal usage frame still
// records output tokens for aborted streams. With the knob absent (0), the
// immediate teardown is unchanged (the NENYA-13 guarantee, pinned by
// TestClientDisconnect_CancelsUpstreamMidStream).

func graceTestConfig(t *testing.T, url string, grace float64) *config.Config {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	if grace > 0 {
		cfg.Governance.Usage = &config.StreamUsageConfig{StreamDisconnectGraceSeconds: grace}
	}
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: url + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 4,
			Models:     []config.AgentModel{{Provider: "test-provider-0", Model: "gpt-4o"}},
		},
	}
	return cfg
}

func newGraceProxy(t *testing.T, cfg *config.Config) *Proxy {
	t.Helper()
	secrets := &config.SecretsConfig{
		ClientToken:  "tok-client-grace-0123456789",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "tok-test-0123456789abcdef", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// usageRecorded scans the usage snapshot for a recorded completion-token
// count of 25 (the fixture's usage frame).
func usageRecorded(t *testing.T, gw *gateway.NenyaGateway) bool {
	t.Helper()
	models, _ := gw.Stats.Snapshot()["models"].(map[string]interface{})
	for _, m := range models {
		entry, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		for _, v := range entry {
			switch n := v.(type) {
			case float64:
				if n == 25 {
					return true
				}
			case int64:
				if n == 25 {
					return true
				}
			case int:
				if n == 25 {
					return true
				}
			case uint64:
				if n == 25 {
					return true
				}
			}
		}
	}
	return false
}

func TestStreamDisconnectGrace_RecordsTerminalUsage(t *testing.T) {
	const usageFrame = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":25,"total_tokens":35}}` + "\n\ndata: [DONE]\n\n"

	// The upstream commits the stream, keeps ticking past the client
	// disconnect, then sends the terminal usage frame — only a drain (or a
	// never-torn-down upstream) can capture it.
	runUpstream := func(t *testing.T, usageSent *atomic.Bool, tornDown *atomic.Bool) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, canFlush := w.(http.Flusher)
			if !canFlush {
				t.Error("upstream writer is not a flusher")
				return
			}
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
			flusher.Flush()
			for i := 0; i < 30; i++ {
				select {
				case <-r.Context().Done():
					tornDown.Store(true)
					return
				case <-time.After(50 * time.Millisecond):
				}
				if i == 4 {
					// Well past the disconnect: only a grace drain (or a
					// surviving upstream) can still receive this.
					_, _ = fmt.Fprint(w, usageFrame)
					flusher.Flush()
					usageSent.Store(true)
					continue
				}
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"tick\"}}]}\n\n")
				flusher.Flush()
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
	}

	t.Run("grace on: the terminal usage frame records output tokens", func(t *testing.T) {
		var usageSent, tornDown atomic.Bool
		upstream := runUpstream(t, &usageSent, &tornDown)
		defer upstream.Close()

		p := newGraceProxy(t, graceTestConfig(t, upstream.URL, 2.0))
		proxySrv := httptest.NewServer(p)
		defer proxySrv.Close()

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
			proxySrv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer tok-test-0123456789abcdef")
		req.Header.Set("Content-Type", "application/json")

		resp, err := proxySrv.Client().Do(req)
		if err != nil {
			t.Fatalf("dispatch through proxy: %v", err)
		}
		buf := make([]byte, 128)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			t.Fatalf("read first SSE chunk: %v", err)
		}
		cancelReq()
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		// The usage frame goes out at ~250ms; the drain (2s grace) must
		// capture it into the usage tracker.
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if usageSent.Load() && usageRecorded(t, p.Gateway()) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("aborted stream recorded no usage (usageSent=%v tornDown=%v): %v",
			usageSent.Load(), tornDown.Load(), p.Gateway().Stats.Snapshot())
	})

	t.Run("grace off: the teardown stays immediate and records no usage", func(t *testing.T) {
		var usageSent, tornDown atomic.Bool
		upstream := runUpstream(t, &usageSent, &tornDown)
		defer upstream.Close()

		p := newGraceProxy(t, graceTestConfig(t, upstream.URL, 0))
		proxySrv := httptest.NewServer(p)
		defer proxySrv.Close()

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
			proxySrv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer tok-test-0123456789abcdef")
		req.Header.Set("Content-Type", "application/json")

		resp, err := proxySrv.Client().Do(req)
		if err != nil {
			t.Fatalf("dispatch through proxy: %v", err)
		}
		buf := make([]byte, 128)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			t.Fatalf("read first SSE chunk: %v", err)
		}
		cancelReq()
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		// Today's behavior: the upstream is torn down promptly (before its
		// tick 4 usage frame) and no usage is recorded.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if tornDown.Load() {
				if usageRecorded(t, p.Gateway()) {
					t.Fatal("grace off must not record usage from the aborted stream")
				}
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("the upstream was not torn down promptly with the knob off")
	})
}
