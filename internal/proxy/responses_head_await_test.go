package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/internal/testutil"
)

// Gateway Hardening II (work item e0b02d44): /v1/responses must await the
// first effective frame before the first client write. A pre-content failure
// (an error payload at the stream head) must re-enter the dispatch retry
// budget and charge only the guilty attempt — never reach the client as a
// poisoned 200 carrying the error frame.

func responsesSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, f := range frames {
		_, _ = fmt.Fprint(w, f)
	}
}

func responsesEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

// TestResponsesStreamHeadAwaitRecoversErrorHead pins the failover: the first
// upstream attempt opens with an error payload; the second attempt is
// healthy. The client must see ONLY the healthy stream — the error head is
// consumed by the retry budget, the 200 is committed after the first
// effective frame of the good attempt.
func TestResponsesStreamHeadAwaitRecoversErrorHead(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			responsesSSE(w,
				responsesEvent("error", `{"type":"error","code":"upstream_crash","message":"head failure"}`))
			return
		}
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_2"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`),
			responsesEvent("response.completed", `{"type":"response.completed","response":{"status":"completed"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (the error head must re-enter the retry budget)", got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if strings.Contains(out, "upstream_crash") {
		t.Fatalf("the error head leaked to the client as a poisoned 200:\n%s", out)
	}
	if !strings.Contains(out, `"hello"`) || !strings.Contains(out, "response.completed") {
		t.Fatalf("healthy stream incomplete:\n%s", out)
	}
}

// TestResponsesStreamHeadAwaitExhaustionSurfacesStructuredError pins the
// exhaustion: every attempt fails at the head, so the client gets a
// structured 502 — never a committed 200 carrying the error frame.
func TestResponsesStreamHeadAwaitExhaustionSurfacesStructuredError(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		responsesSSE(w,
			responsesEvent("error", `{"type":"error","code":"upstream_crash","message":"head failure"}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if got := hits.Load(); got < 2 {
		t.Fatalf("upstream hits = %d, want the retry budget consumed", got)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("poisoned 200 committed; body:\n%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "error_kind") {
		t.Fatalf("status %d without a structured error payload: %s", rec.Code, rec.Body.String())
	}
}

// TestResponsesStreamHeadAwaitReplaysBufferedHead pins byte integrity: a
// healthy stream commits after its first effective frame and the buffered
// head replays ahead of the live tail — the client sees the complete frame
// sequence, handshake first.
func TestResponsesStreamHeadAwaitReplaysBufferedHead(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responsesSSE(w,
			responsesEvent("response.created", `{"type":"response.created","response":{"id":"resp_3"}}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"first"}`),
			responsesEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":" second"}`),
			responsesEvent("response.completed", `{"type":"response.completed","response":{"status":"completed"}}`))
	}))
	defer upstream.Close()

	p := responsesTestProxy(t, upstream.URL, nil)
	body := `{"model":"test-agent","input":"hi","stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/responses", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	created := strings.Index(out, "response.created")
	delta := strings.Index(out, `"first"`)
	done := strings.Index(out, "response.completed")
	if created < 0 || delta < 0 || done < 0 || created >= delta || delta >= done {
		t.Fatalf("frame sequence broken (created=%d delta=%d done=%d):\n%s", created, delta, done, out)
	}
}
