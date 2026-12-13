package proxy

// Pins NENYA-434 (mid-stream terminal polish):
//
//  1. writeGatewayStreamError hoists the structured error_kind to the
//     payload's TOP level, joining NENYA-406's in-band terminal
//     convention (every other in-band writer — the reader's injected
//     gateway_error frames, the stall/timeout frames — carries the kind
//     there, and clients parse one shape). The nested error.error_kind
//     STAYS: it is the shipped shape existing clients and pins read;
//     the hoist is additive by design.
//  2. End to end: an upstream SSE line beyond the scanner's maximum
//     buffer terminates the client stream with a gateway_error frame
//     blaming provider_error (an upstream pathology — the provider
//     emitted a pathological line), not internal_error.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/internal/stream"
)

func TestWriteGatewayStreamErrorHoistsErrorKind(t *testing.T) {
	tests := []struct {
		name     string
		errType  ErrorType
		wantKind string
	}{
		{"gateway maps to network_error", ErrorTypeGateway, "network_error"},
		{"provider maps to provider_error", ErrorTypeProvider, "provider_error"},
		{"rate_limit maps to rate_limited", ErrorTypeRateLimit, "rate_limited"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeGatewayStreamError(rec, http.StatusBadGateway, tt.errType, "terminal message")
			first := strings.SplitN(rec.Body.String(), "\n", 2)[0]
			if !strings.HasPrefix(first, "data: ") {
				t.Fatalf("expected an SSE data frame, got %q", first)
			}
			var top struct {
				ErrorKind string `json:"error_kind"`
				Error     struct {
					ErrorKind string `json:"error_kind"`
					Type      string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(first, "data: ")), &top); err != nil {
				t.Fatalf("failed to unmarshal the terminal frame: %v", err)
			}
			if top.ErrorKind != tt.wantKind {
				// RED pre-fix: the kind rides nested-only, violating the
				// NENYA-406 in-band terminal convention.
				t.Errorf("TOP-level error_kind = %q, want %q (NENYA-406 hoist)", top.ErrorKind, tt.wantKind)
			}
			if top.Error.ErrorKind != tt.wantKind {
				t.Errorf("nested error.error_kind = %q, want %q (the shipped shape must stay)", top.Error.ErrorKind, tt.wantKind)
			}
			if top.Error.Type != string(tt.errType) {
				t.Errorf("error.type = %q, want %q", top.Error.Type, string(tt.errType))
			}
			if !strings.Contains(rec.Body.String(), "data: [DONE]") {
				t.Errorf("the terminal must end with [DONE]:\n%.300s", rec.Body.String())
			}
		})
	}
}

// streamChatRequest sends a streaming chat request as the primary token
// (the fixture's key-a user key); the response body carries the relayed
// SSE frames verbatim.
func streamChatRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	payload := `{"model":"test-agent","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+chargingToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func TestStreamTerminalErrTooLongKindEndToEnd(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = fmt.Fprint(w, strings.Repeat("x", stream.SSEScannerMaxBuf+16)+"\n\n")
	}))
	defer up.Close()
	p := newChargingStreamProxy(t, []string{up.URL}, false, false, "")
	rec := streamChatRequest(t, p)
	if hits.Load() < 1 {
		t.Fatalf("request 1 must dispatch (hits=%d)", hits.Load())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"error_kind":"provider_error"`) {
		t.Fatalf("the ErrTooLong terminal must blame provider_error end to end:\n%.600s", body)
	}
	if strings.Contains(body, `"error_kind":"internal_error"`) {
		t.Fatalf("the ErrTooLong terminal must not blame the gateway end to end (internal_error):\n%.600s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("the terminal must end with [DONE]:\n%.600s", body)
	}
}
