package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/mcp"
)

// NENYA-372 pins: {secret:<path>} references in mcp_servers headers resolve
// at transport construction, fail closed on unresolvable/empty references,
// never mutate the operator's config (diagnostics keep surfacing the
// reference), and re-resolve on reload.

// secretProbeServer is a minimal legacy-SSE MCP server that records the
// headers of every request (the initialize handshake rides GET /sse and
// POST /message, both header-stamped by the transport).
type secretProbeServer struct {
	t    *testing.T
	srv  *httptest.Server
	push chan []byte

	mu    sync.Mutex
	auth  []string // Authorization header per /sse request
	dept  []string // X-Zread-Dept header per /message request
	count int      // total requests received
}

func newSecretProbeServer(t *testing.T) *secretProbeServer {
	ps := &secretProbeServer{t: t, push: make(chan []byte, 4)}
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", ps.handleSSE)
	mux.HandleFunc("/message", ps.handleMessage)
	ps.srv = httptest.NewServer(mux)
	t.Cleanup(ps.srv.Close)
	return ps
}

func (ps *secretProbeServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		ps.t.Error("response writer not a flusher")
		return
	}
	ps.mu.Lock()
	ps.auth = append(ps.auth, r.Header.Get("Authorization"))
	ps.count++
	ps.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	_, _ = fmt.Fprintf(w, "event: endpoint\ndata: %s\n\n", ps.srv.URL+"/message")
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ps.push:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		}
	}
}

func (ps *secretProbeServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	ps.mu.Lock()
	ps.dept = append(ps.dept, r.Header.Get("X-Zread-Dept"))
	ps.count++
	ps.mu.Unlock()
	var req mcp.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
		return
	}
	if req.Method == "initialize" {
		result := mcp.InitializeResult{
			ProtocolVersion: "2025-03-26",
			Capabilities:    mcp.ServerCapabilities{Tools: &mcp.ToolsCapability{}},
			ServerInfo:      mcp.ImplementationInfo{Name: "probe", Version: "0"},
		}
		payload, _ := json.Marshal(mcp.Response{JSONRPC: mcp.JSONRPCVersion2, ID: req.ID, Result: result})
		ps.push <- payload
	}
	w.WriteHeader(http.StatusAccepted)
}

func (ps *secretProbeServer) firstAuth() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.auth) == 0 {
		return ""
	}
	return ps.auth[0]
}

func (ps *secretProbeServer) firstDept() string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.dept) == 0 {
		return ""
	}
	return ps.dept[0]
}

func (ps *secretProbeServer) requestCount() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.count
}

// secretRefServerConfig builds a one-server config whose Authorization
// header carries the canonical zread reference.
func secretRefServerConfig(url string) config.Config {
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"zread": {
			URL: url + "/sse",
			Headers: map[string]string{
				"Authorization": "Bearer {secret:provider_keys.zai-coding-plan}",
				"X-Zread-Dept":  "team-{secret:provider_keys.team}-{secret:provider_keys.region}",
			},
			RequiredHeaders: []string{"Authorization"},
		},
	}
	return cfg
}

func secretRefSecrets() *config.SecretsConfig {
	return &config.SecretsConfig{
		ClientToken: "test",
		ProviderKeys: map[string]string{
			"zai-coding-plan": "sk-plan-secret",
			"team":            "core",
			"region":          "eu",
		},
	}
}

// TestBuildMCPClientsResolvesSecretHeaderRefs pins the resolution point: the
// client's transport carries the RESOLVED credential on the wire (verified
// end-to-end through the initialize handshake), including composed
// multi-reference values.
func TestBuildMCPClientsResolvesSecretHeaderRefs(t *testing.T) {
	probe := newSecretProbeServer(t)
	cfg := secretRefServerConfig(probe.srv.URL)

	clients, unavailable := buildMCPClients(cfg, secretRefSecrets(), testLogger())
	if len(unavailable) != 0 {
		t.Fatalf("server wrongly unavailable: %v", unavailable)
	}
	client := clients["zread"]
	if client == nil {
		t.Fatal("zread client missing")
	}
	// The transport holds the probe's SSE GET open: close it before the
	// httptest cleanup, or Server.Close waits forever on the handler.
	t.Cleanup(func() { _ = client.Close() })

	initCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Initialize(initCtx); err != nil {
		t.Fatalf("initialize handshake: %v", err)
	}
	if got := probe.firstAuth(); got != "Bearer sk-plan-secret" {
		t.Fatalf("wire Authorization = %q, want the resolved credential", got)
	}
	if got := probe.firstDept(); got != "team-core-eu" {
		t.Fatalf("wire X-Zread-Dept = %q, want the composed value", got)
	}
}

// TestBuildMCPSecretRefMissingFailsClosed pins the fail-closed rule: a
// reference that cannot resolve makes the server unusable EVEN WHEN the
// header is not declared in required_headers — never an unauthenticated
// connection — and the unavailable reason names the reference, not a value.
func TestBuildMCPSecretRefMissingFailsClosed(t *testing.T) {
	probe := newSecretProbeServer(t)
	cfg := secretRefServerConfig(probe.srv.URL)
	// Drop RequiredHeaders: the guard must come from the reference itself.
	// (Rebuild the entry: Go cannot assign a struct field through a map
	// index.)
	serverCfg := cfg.MCPServers["zread"]
	serverCfg.Headers["Authorization"] = "Bearer {secret:provider_keys.absent}"
	serverCfg.RequiredHeaders = nil
	cfg.MCPServers["zread"] = serverCfg

	clients, unavailable := buildMCPClients(cfg, secretRefSecrets(), testLogger())
	if len(clients) != 0 {
		t.Fatalf("server built a client despite an unresolvable reference — an unauthenticated call is now possible")
	}
	reason, ok := unavailable["zread"]
	if !ok {
		t.Fatal("no unavailable record for the failed reference")
	}
	if !strings.Contains(reason, "provider_keys.absent") {
		t.Fatalf("reason %q does not name the reference", reason)
	}
	if probe.requestCount() != 0 {
		t.Fatalf("probe server received %d requests; the failed server must never dial", probe.requestCount())
	}
}

// TestBuildMCPSecretRefEmptyValueFailsClosed pins the empty-resolution rule:
// a referenced secret resolving to whitespace-only is treated as missing.
func TestBuildMCPSecretRefEmptyValueFailsClosed(t *testing.T) {
	probe := newSecretProbeServer(t)
	cfg := secretRefServerConfig(probe.srv.URL)
	secrets := secretRefSecrets()
	secrets.ProviderKeys["zai-coding-plan"] = "   "

	clients, unavailable := buildMCPClients(cfg, secrets, testLogger())
	if len(clients) != 0 {
		t.Fatal("server built a client despite an empty secret")
	}
	if _, ok := unavailable["zread"]; !ok {
		t.Fatal("no unavailable record for the empty secret")
	}
}

// TestBuildMCPSecretRefConfigUnmodified pins the no-writeback invariant: the
// operator's config keeps the raw reference so diagnostics surface the
// reference (not secret, not the resolved value) — and the resolved value
// never leaks back into the shared config.
func TestBuildMCPSecretRefConfigUnmodified(t *testing.T) {
	probe := newSecretProbeServer(t)
	cfg := secretRefServerConfig(probe.srv.URL)

	buildMCPClients(cfg, secretRefSecrets(), testLogger())
	got := cfg.MCPServers["zread"].Headers["Authorization"]
	if got != "Bearer {secret:provider_keys.zai-coding-plan}" {
		t.Fatalf("config header mutated: %q", got)
	}
}

// TestReloadReResolvesSecretHeaderRefs pins reload semantics: a gateway built
// with a resolving reference serves normally; reloading with the secret now
// gone takes the server out of service fail-closed while the reload itself
// succeeds (no wedge, no restart). The URL is a dead port on purpose: this
// pin exercises construction-time resolution only, and a live server would
// have discovery hold its SSE connection open past cleanup.
func TestReloadReResolvesSecretHeaderRefs(t *testing.T) {
	cfg := secretRefServerConfig("http://127.0.0.1:1")

	gw := New(context.Background(), cfg, secretRefSecrets(), testLogger())
	if reason, bad := gw.MCPUnavailableReason("zread"); bad {
		t.Fatalf("server unavailable before reload: %s", reason)
	}

	newSecrets := &config.SecretsConfig{ClientToken: "test"} // the secret is gone
	newGW := gw.Reload(context.Background(), cfg, newSecrets)

	reason, bad := newGW.MCPUnavailableReason("zread")
	if !bad {
		t.Fatal("server still usable after its secret vanished on reload")
	}
	if !strings.Contains(reason, "secret reference") {
		t.Fatalf("reason %q does not identify the secret-reference failure", reason)
	}
}
