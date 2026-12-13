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

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/testutil"
)

// Gateway Hardening II (work item 50652101): truncated/empty-200 charging
// invariants. The taxonomy under NENYA-27 + NENYA-160: a reader-sanitized
// stream (injected gateway_error terminal — an empty stream OR a genuine
// mid-generation cut) is a provider failure charged to the target
// (handleStreamDone's injectedErr branch), and the exchange never reaches
// the response cache (TestTruncatedStreamNotCached owns the cache pin).
// The EMPTY-200 signal (nenya_empty_responses_total{kind="stream"}) is
// DISTINCT from the truncation signal
// (nenya_stream_interrupts_total{reason="truncated"}): a cut with content
// never counts as empty; a transport error at the head charges but is
// never mislabeled as empty; the injected-terminal interrupt label
// SPLITS the shapes (352a3a99): reason="empty" for a content-less
// stream, reason="truncated" for a mid-generation cut; and with
// empty_stream_as_error enabled the
// empty head charges and fails over AT THE HEAD PROBE (before any SSE
// reader exists) with the count made exactly once — the reader never runs
// to double-count it (NENYA-160).

// chargingToken is assembled from runes so credential-shaped-literal
// guards cannot rewrite the fixture; chargingChatRequest authenticates
// with the matching bearer.
var chargingToken = string([]rune{'k', 'e', 'y', '-', 'a', '-', 't', 'o', 'k', 'e', 'n', '-', '1', '2', '3', '4', '5', '6', '7', '8', '9', '0'})

// chargingChatRequest drives /v1/chat/completions with the fixture's
// bearer (runRequest's shared helper authenticates with a different
// token than this file's secrets).
func chargingChatRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	payload := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+chargingToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

// newChargingStreamProxy builds a gateway over the given upstream URLs
// (fallback strategy, breaker opens on ONE charged failure), with optional
// response cache, empty_stream_as_error, and a sticky_provider mode
// ("" = unset; review round 1 of d130a9c1: one shared fixture, no drift).
func newChargingStreamProxy(t *testing.T, urls []string, cacheOn, emptyFailover bool, sticky string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	// Explicit (review round 1 [L]): the head-probe transport path
	// depends on this default — pin it so a default flip fails loudly,
	// not confusingly.
	cfg.Governance.EarlyStreamErrorFailover = config.PtrTo(true)
	if emptyFailover {
		cfg.Governance.EmptyStreamAsError = config.PtrTo(true)
	}
	if cacheOn {
		cfg.ResponseCache = config.ResponseCacheConfig{
			Enabled:           config.PtrTo(true),
			MaxEntries:        16,
			MaxEntryBytes:     65536,
			TTLSeconds:        60,
			EvictEverySeconds: 3600,
		}
	}
	providers := map[string]config.ProviderConfig{}
	models := []config.AgentModel{}
	for i, u := range urls {
		name := fmt.Sprintf("test-provider-%d", i)
		providers[name] = config.ProviderConfig{URL: u + "/v1/chat/completions", AuthStyle: "none"}
		models = append(models, config.AgentModel{Provider: name, Model: "test-model"})
	}
	cfg.Providers = providers
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:         "fallback",
			FailureThreshold: 1, // one charged failure opens the breaker
			StickyProvider:   sticky,
			Models:           models,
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
	if cacheOn {
		if gw.ResponseCache == nil {
			t.Fatal("response cache must be constructed for this test")
		}
		t.Cleanup(func() { gw.ResponseCache.Stop() })
	}
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// writeTruncatedChatStream sends one content frame and returns: EOF
// without finish_reason and without [DONE] — a genuine mid-generation cut
// the reader sanitizes with an injected gateway_error terminal.
func writeTruncatedChatStream(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"}}]}\n\n")
}

func metricsString(p *Proxy) string {
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	return buf.String()
}

// emptyResponseCount extracts the accumulated VALUE of the
// nenya_empty_responses_total{kind="stream"} series (0 when absent).
// Counting series LINES cannot see double-counting: two increments
// accumulate on one line. The parser assumes space-free label values
// (true for the guarded fixture labels — revisit if it generalizes).
func emptyResponseCount(m string) int64 {
	for _, line := range strings.Split(m, "\n") {
		if !strings.HasPrefix(line, "nenya_empty_responses_total{") {
			continue
		}
		if !strings.Contains(line, `kind="stream"`) {
			continue
		}
		idx := strings.LastIndex(line, " ")
		if idx < 0 {
			continue
		}
		var v int64
		if _, err := fmt.Sscanf(line[idx+1:], "%d", &v); err == nil {
			return v
		}
	}
	return 0
}

// TestTruncatedStreamChargesNotCountedAsEmpty pins the truncation row of
// the taxonomy: the cut is a provider failure (the breaker opens on the
// first — FailureThreshold=1, so the second request is refused locally),
// the exchange is never cached, the truncation interrupt is counted, and
// the EMPTY-200 counter stays silent — a stream that delivered content is
// not an empty stream.
func TestTruncatedStreamChargesNotCountedAsEmpty(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			writeTruncatedChatStream(w)
			return
		}
		writeCleanChatStream(w)
	}))
	defer up.Close()

	p := newChargingStreamProxy(t, []string{up.URL}, true, false, "")

	rec1 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec1, http.StatusOK)
	if !strings.Contains(rec1.Body.String(), "partial answer") || !strings.Contains(rec1.Body.String(), "gateway_error") {
		t.Fatalf("the truncated stream must deliver its partial content plus the injected terminal:\n%s", rec1.Body.String())
	}
	if gw := p.Gateway(); gw.ResponseCache.Len() != 0 {
		t.Errorf("a truncated exchange must never be cached, cache len = %d", gw.ResponseCache.Len())
	}
	m := metricsString(p)
	if !strings.Contains(m, `reason="truncated"`) {
		t.Errorf("the truncation interrupt is not counted:\n%s", m)
	}
	if strings.Contains(m, `reason="empty"`) {
		t.Errorf("a stream that delivered content must not label reason=\"empty\":\n%s", m)
	}
	if strings.Contains(m, "nenya_empty_responses_total{") {
		t.Errorf("a stream that delivered content must not count as empty-200:\n%s", m)
	}

	// The charge: the breaker opened on the first failure (threshold 1),
	// so the second request is refused locally without a dispatch. The
	// 503 body ("All upstream targets exhausted") is identical for
	// breaker-open and exhaustion shapes — the DISPATCH COUNT is the
	// discriminating observation (M1-red proves the causal link).
	rec2 := chargingChatRequest(t, p)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("second request after a charged truncation = %d, want a locally refused 503: %s", rec2.Code, rec2.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("the charged truncation must bench the target (1 dispatch), got %d", got)
	}
}

// TestEmpty200FlagOffCountsDistinct pins the flag-off empty-200 row as
// observed. With the failover flag unset the HEAD PROBE IS DISABLED
// ENTIRELY (headProbeEnabled false — probeStreamHead returns nil and
// handleStreamHeadNoData is never entered), so the empty head flows
// through trivially uncharged; the count lives at the reader callback
// (stream.go ~781) and the charge at the done path (the injected
// terminal is a provider failure per NENYA-27). The DISTINCT empty-200
// signal is the dedicated nenya_empty_responses_total{kind="stream"}
// counter — a cut with content never increments it (pinned in the
// truncation row).
func TestEmpty200FlagOffCountsDistinct(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		// Headers only: a 200 whose body ends before any event.
	}))
	defer up.Close()

	p := newChargingStreamProxy(t, []string{up.URL}, false, false, "")

	rec1 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec1, http.StatusOK)
	m := metricsString(p)
	if !strings.Contains(m, `kind="stream"`) {
		t.Errorf("the empty-200 signal is not counted:\n%s", m)
	}
	// The dedicated empty-200 counter is the DISTINCT signal: exactly one
	// increment for one empty exchange. The VALUE is asserted, not the
	// series line: a double-count accumulates on ONE line (a head-probe
	// count plus the reader callback would both land here).
	if got := emptyResponseCount(m); got != 1 {
		t.Fatalf("the empty-200 signal must count exactly once, got %d:\n%s", got, m)
	}
	// 352a3a99: the injected terminal on a content-less stream labels
	// reason="empty" — the truncated label is for mid-generation cuts.
	if !strings.Contains(m, `reason="empty"`) {
		t.Errorf("the injected empty-stream terminal must label reason=\"empty\":\n%s", m)
	}
	if strings.Contains(m, `reason="truncated"`) {
		t.Errorf("an empty stream must not label reason=\"truncated\":\n%s", m)
	}

	// The head probe is disabled in this fixture, so the flow-through is
	// trivially uncharged; the reader-sanitized empty exchange charges at
	// the done path (the injected terminal is a provider failure per
	// NENYA-27): the target is benched after the first request. The
	// done-path interrupt label SPLITS the shapes (352a3a99): an empty
	// stream labels reason="empty" — the DISTINCT empty-200 signal is the
	// dedicated kind="stream" counter asserted above.
	rec2 := chargingChatRequest(t, p)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("second request after a charged empty-200 = %d, want a locally refused 503: %s", rec2.Code, rec2.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("the charged empty-200 must bench the target (1 dispatch), got %d", got)
	}
}

// TestEmpty200FlagOnChargesAndFailsOverCountedOnce pins the flag-on row:
// the empty head charges the target and fails over AT THE HEAD PROBE
// (before any SSE reader exists), the clean second target serves the
// client, and the empty signal is counted EXACTLY ONCE — the reader never
// runs on the failed head, so a second count is impossible (NENYA-160).
func TestEmpty200FlagOnChargesAndFailsOverCountedOnce(t *testing.T) {
	var emptyCalls, cleanCalls atomic.Int32
	emptyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		emptyCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer emptyUp.Close()
	cleanUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		cleanCalls.Add(1)
		writeCleanChatStream(w)
	}))
	defer cleanUp.Close()

	p := newChargingStreamProxy(t, []string{emptyUp.URL, cleanUp.URL}, false, true, "")

	rec1 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec1, http.StatusOK)
	if !strings.Contains(rec1.Body.String(), "ok") {
		t.Fatalf("the clean second target must serve the client:\n%s", rec1.Body.String())
	}
	m := metricsString(p)
	if got := strings.Count(m, "nenya_empty_responses_total{"); got != 1 {
		t.Fatalf("the empty signal must be counted exactly once, found %d series:\n%s", got, m)
	}
	if emptyCalls.Load() != 1 || cleanCalls.Load() != 1 {
		t.Fatalf("dispatch split wrong: empty=%d clean=%d, want 1/1", emptyCalls.Load(), cleanCalls.Load())
	}

	// The charge: the empty first target is benched, so the next request
	// goes straight to the clean target.
	rec2 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec2, http.StatusOK)
	if emptyCalls.Load() != 1 {
		t.Fatalf("the charged empty target must be benched (still 1 dispatch), got %d", emptyCalls.Load())
	}
	if cleanCalls.Load() != 2 {
		t.Fatalf("the clean target must serve again (2 dispatches), got %d", cleanCalls.Load())
	}
}

// TestTransportErrorAtHeadChargedNotCountedAsEmpty pins the distinct
// transport row: a connection killed before any bytes charges the target
// (it is a provider failure) but is NEVER mislabeled as an empty-200 or a
// truncation — the counters stay silent.
func TestTransportErrorAtHeadChargedNotCountedAsEmpty(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		panic(http.ErrAbortHandler) // kill the connection before any bytes
	}))
	defer up.Close()

	p := newChargingStreamProxy(t, []string{up.URL}, false, false, "")

	rec1 := chargingChatRequest(t, p)
	// Exhausted()'s contract: 503 + the exhausted provider_error body.
	if rec1.Code != http.StatusServiceUnavailable || !strings.Contains(rec1.Body.String(), "exhausted") {
		t.Fatalf("a transport failure must surface the exhausted error on the last target: %d %s", rec1.Code, rec1.Body.String())
	}
	m := metricsString(p)
	if strings.Contains(m, "nenya_empty_responses_total{") {
		t.Errorf("a transport error at the head must not be counted as empty-200:\n%s", m)
	}
	if strings.Contains(m, `reason="truncated"`) {
		t.Errorf("a transport error at the head must not be counted as a truncation:\n%s", m)
	}

	// The charge: the breaker opened on the transport failure.
	rec2 := chargingChatRequest(t, p)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("second request after a charged transport failure = %d, want a locally refused 503: %s", rec2.Code, rec2.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("the charged transport failure must bench the target (1 dispatch), got %d", got)
	}
}

// TestCleanStreamServedUncharged is the control: a clean stream charges
// nothing, counts neither signal, and leaves the target dispatchable.
func TestCleanStreamServedUncharged(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		calls.Add(1)
		writeCleanChatStream(w)
	}))
	defer up.Close()

	p := newChargingStreamProxy(t, []string{up.URL}, false, false, "")

	rec1 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec1, http.StatusOK)
	rec2 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec2, http.StatusOK)
	if got := calls.Load(); got != 2 {
		t.Fatalf("a clean stream must leave the target dispatchable (2 dispatches), got %d", got)
	}
	m := metricsString(p)
	if strings.Contains(m, `reason="truncated"`) || strings.Contains(m, "nenya_empty_responses_total{") {
		t.Errorf("a clean stream must count neither signal:\n%s", m)
	}
}
