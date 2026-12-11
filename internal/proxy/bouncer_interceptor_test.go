package proxy

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
)

func TestBouncerInterceptorCanHandle(t *testing.T) {
	tests := []struct {
		name          string
		tokenCount    int
		softLimit     int
		ctxCanceled   bool
		enabled       *bool
		wantCanHandle bool
	}{
		{
			name:          "handles when tokens exceed soft_limit",
			tokenCount:    5000,
			softLimit:     4000,
			ctxCanceled:   false,
			enabled:       config.PtrTo(true),
			wantCanHandle: true,
		},
		{
			name:          "does not handle when tokens below soft_limit",
			tokenCount:    3000,
			softLimit:     4000,
			ctxCanceled:   false,
			enabled:       config.PtrTo(true),
			wantCanHandle: false,
		},
		{
			name:          "does not handle when soft_limit is zero (unknown MaxContext)",
			tokenCount:    5000,
			softLimit:     0,
			ctxCanceled:   false,
			enabled:       config.PtrTo(true),
			wantCanHandle: false,
		},
		{
			name:          "does not handle when context canceled",
			tokenCount:    5000,
			softLimit:     4000,
			ctxCanceled:   true,
			enabled:       config.PtrTo(true),
			wantCanHandle: false,
		},
		{
			name:          "handles when tokens equal soft_limit",
			tokenCount:    4000,
			softLimit:     4000,
			ctxCanceled:   false,
			enabled:       config.PtrTo(true),
			wantCanHandle: true,
		},
		{
			name:          "does not handle when bouncer explicitly disabled",
			tokenCount:    5000,
			softLimit:     4000,
			ctxCanceled:   false,
			enabled:       config.PtrTo(false),
			wantCanHandle: false,
		},
		{
			name:          "handles when enabled is unset (defaults to enabled)",
			tokenCount:    5000,
			softLimit:     4000,
			ctxCanceled:   false,
			wantCanHandle: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &gateway.NenyaGateway{
				Logger: slog.Default(),
				Config: config.Config{
					Bouncer: config.BouncerConfig{Enabled: tt.enabled},
				},
			}
			interceptor := NewBouncerInterceptor(gw, slog.Default())

			var ctx context.Context
			if tt.ctxCanceled {
				canceledCtx, cancel := context.WithCancel(context.Background())
				cancel()
				ctx = canceledCtx
			} else {
				ctx = context.Background()
			}

			req := &pipeline.InterceptRequest{
				TokenCount: tt.tokenCount,
				SoftLimit:  tt.softLimit,
			}
			got := interceptor.CanHandle(ctx, req)
			if got != tt.wantCanHandle {
				t.Errorf("CanHandle() = %v, want %v", got, tt.wantCanHandle)
			}
		})
	}
}

func TestResolvePostTrimMessage(t *testing.T) {
	t.Run("string content resolves", func(t *testing.T) {
		payload := map[string]any{
			"messages": []interface{}{
				map[string]any{"role": "user", "content": "trimmed text"},
			},
		}
		m, text, ok := resolvePostTrimMessage(payload)
		if !ok || text != "trimmed text" || m == nil {
			t.Fatalf("expected resolution, got ok=%v text=%q", ok, text)
		}
	})

	t.Run("null content skips", func(t *testing.T) {
		payload := map[string]any{
			"messages": []interface{}{
				map[string]any{"role": "assistant", "content": nil},
			},
		}
		if _, _, ok := resolvePostTrimMessage(payload); ok {
			t.Error("expected ok=false for null content")
		}
	})

	t.Run("system role skips", func(t *testing.T) {
		payload := map[string]any{
			"messages": []interface{}{
				map[string]any{"role": "system", "content": "the system prompt"},
			},
		}
		if _, _, ok := resolvePostTrimMessage(payload); ok {
			t.Error("expected ok=false for system-role last message")
		}
	})

	t.Run("non-map last message skips", func(t *testing.T) {
		payload := map[string]any{
			"messages": []interface{}{"not a map"},
		}
		if _, _, ok := resolvePostTrimMessage(payload); ok {
			t.Error("expected ok=false for non-map message")
		}
	})
}

func TestBouncerInterceptorFailClosed(t *testing.T) {
	newReq := func() *pipeline.InterceptRequest {
		return &pipeline.InterceptRequest{
			Payload: map[string]any{
				"messages": []any{map[string]any{"role": "user", "content": "very large payload"}},
			},
			Messages: []map[string]any{{"role": "user", "content": "very large payload"}},
		}
	}

	t.Run("fail_open disabled rejects with bouncer error", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{
				Bouncer: config.BouncerConfig{FailOpen: config.PtrTo(false)},
			},
		}
		interceptor := NewBouncerInterceptor(gw, gw.Logger)

		_, err := interceptor.Process(context.Background(), newReq())
		var reject *pipeline.RejectError
		if !errors.As(err, &reject) {
			t.Fatalf("Process() error = %v, want *RejectError", err)
		}
		if reject.Kind != infra.ErrorKindBouncerError {
			t.Errorf("Kind = %q, want %q", reject.Kind, infra.ErrorKindBouncerError)
		}
		if !strings.Contains(err.Error(), "fail_open is disabled") {
			t.Errorf("error text missing fail-closed reason: %v", err)
		}
	})

	t.Run("fail_open default skips on engine failure", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{
				Bouncer: config.BouncerConfig{FailOpen: config.PtrTo(true)},
			},
		}
		interceptor := NewBouncerInterceptor(gw, gw.Logger)

		result, err := interceptor.Process(context.Background(), newReq())
		if err != nil {
			t.Fatalf("Process() error = %v, want skip", err)
		}
		if !result.Skip {
			t.Error("expected Skip=true under fail-open")
		}
	})

	t.Run("EffectiveFailOpen nil defaults true", func(t *testing.T) {
		cfg := config.BouncerConfig{}
		if !cfg.EffectiveFailOpen() {
			t.Error("nil FailOpen must resolve to fail-open")
		}
	})
}

func TestBouncerInterceptorFailClosedSkipPaths(t *testing.T) {
	failClosedGW := func() *gateway.NenyaGateway {
		return &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{
				Bouncer: config.BouncerConfig{FailOpen: config.PtrTo(false)},
			},
		}
	}

	t.Run("null content skips even fail-closed", func(t *testing.T) {
		interceptor := NewBouncerInterceptor(failClosedGW(), slog.New(slog.DiscardHandler))
		req := &pipeline.InterceptRequest{
			Payload:  map[string]any{"messages": []any{}},
			Messages: []map[string]any{{"role": "assistant", "content": nil, "tool_calls": []any{}}},
		}
		res, err := interceptor.Process(context.Background(), req)
		if err != nil {
			t.Fatalf("Process() error = %v, want skip", err)
		}
		if !res.Skip {
			t.Error("null content must skip")
		}
	})

	t.Run("empty string content skips even fail-closed", func(t *testing.T) {
		interceptor := NewBouncerInterceptor(failClosedGW(), slog.New(slog.DiscardHandler))
		req := &pipeline.InterceptRequest{
			Payload:  map[string]any{"messages": []any{}},
			Messages: []map[string]any{{"role": "user", "content": ""}},
		}
		res, err := interceptor.Process(context.Background(), req)
		if err != nil {
			t.Fatalf("Process() error = %v, want skip", err)
		}
		if !res.Skip {
			t.Error("empty string content must skip")
		}
	})

	t.Run("rich content rejects under fail-closed", func(t *testing.T) {
		interceptor := NewBouncerInterceptor(failClosedGW(), slog.New(slog.DiscardHandler))
		req := &pipeline.InterceptRequest{
			Payload: map[string]any{"messages": []any{}},
			Messages: []map[string]any{{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "very large rich payload"},
			}}},
		}
		_, err := interceptor.Process(context.Background(), req)
		var reject *pipeline.RejectError
		if !errors.As(err, &reject) {
			t.Fatalf("Process() error = %v, want *RejectError for rich content", err)
		}
		if reject.Kind != infra.ErrorKindBouncerError {
			t.Errorf("Kind = %q, want %q", reject.Kind, infra.ErrorKindBouncerError)
		}
	})

	t.Run("rich content skips under fail-open", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{Bouncer: config.BouncerConfig{FailOpen: config.PtrTo(true)}},
		}
		interceptor := NewBouncerInterceptor(gw, gw.Logger)
		req := &pipeline.InterceptRequest{
			Payload:  map[string]any{"messages": []any{}},
			Messages: []map[string]any{{"role": "user", "content": []any{map[string]any{"type": "text", "text": "x"}}}},
		}
		res, err := interceptor.Process(context.Background(), req)
		if err != nil {
			t.Fatalf("Process() error = %v, want skip", err)
		}
		if !res.Skip {
			t.Error("rich content must skip under fail-open")
		}
	})

	t.Run("disabled bouncer skips", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{Bouncer: config.BouncerConfig{Enabled: config.PtrTo(false)}},
		}
		interceptor := NewBouncerInterceptor(gw, gw.Logger)
		req := &pipeline.InterceptRequest{
			Payload:  map[string]any{"messages": []any{}},
			Messages: []map[string]any{{"role": "user", "content": "x"}},
		}
		if interceptor.CanHandle(context.Background(), req) {
			t.Error("disabled bouncer must not handle")
		}
	})
}

// Gateway Hardening II (work item 7db825aa, round 1): the trailing-system
// guard covers the whole SYSTEM-CLASS set — a trim that drops the newest
// oversized unit whole can leave a developer-role message LAST (it
// relocates to the head on trim), and overwriting the developer
// persona/guidance with the engine summary would corrupt it exactly like a
// system prompt.
func TestResolvePostTrimMessageRefusesTrailingSystemClass(t *testing.T) {
	// The corruption shape: a trim that drops the newest oversized unit
	// whole can leave a system-class message LAST — the guard must refuse
	// to overwrite it.
	payload := map[string]any{
		"messages": []interface{}{
			map[string]any{"role": "assistant", "content": "x"},
			map[string]any{"role": "developer", "content": "developer persona"},
		},
	}
	if _, _, ok := resolvePostTrimMessage(payload); ok {
		t.Fatalf("a trailing developer persona must be refused (overwrite would corrupt it)")
	}
	payload2 := map[string]any{
		"messages": []interface{}{
			map[string]any{"role": "assistant", "content": "x"},
			map[string]any{"role": "system", "content": "system persona"},
		},
	}
	if _, _, ok := resolvePostTrimMessage(payload2); ok {
		t.Fatalf("a trailing system persona must be refused")
	}
}

// Gateway Hardening II (work item 7db825aa, round 2): the two bouncer
// enforcement-gap shapes — a system-class persona tail is not a
// summarization target, and an unavailable post-trim target must honor
// fail-closed and REPORT the trim under fail-open.
func TestBouncerSystemClassTailAndPostTrimRefusal(t *testing.T) {
	newGW := func(failOpen bool) *gateway.NenyaGateway {
		return &gateway.NenyaGateway{
			Logger: slog.New(slog.DiscardHandler),
			Config: config.Config{
				Bouncer: config.BouncerConfig{FailOpen: config.PtrTo(failOpen)},
			},
		}
	}

	t.Run("system-class persona tail skips without overwrite", func(t *testing.T) {
		// The persona EXCEEDS the hard limit so the guard-removed flow
		// would run the trim → M2 refusal → Truncated/Reason set; the M1
		// guard's bare skip (no trim markers) is therefore the UNIQUE
		// observable of the branch this subtest pins.
		payload := map[string]any{
			"messages": []any{map[string]any{"role": "developer", "content": strings.Repeat("persona guidance ", 200)}},
		}
		req := &pipeline.InterceptRequest{
			Payload:    payload,
			Messages:   []map[string]any{{"role": "developer", "content": strings.Repeat("persona guidance ", 200)}},
			SoftLimit:  10,
			HardLimit:  10,
			TokenCount: 4000,
		}
		gw := newGW(true)
		b := NewBouncerInterceptor(gw, gw.Logger)
		res, err := b.Process(context.Background(), req)
		if err != nil {
			t.Fatalf("system-class tail must skip (not reject): %v", err)
		}
		if !res.Skip {
			t.Fatalf("expected a skip for a system-class tail: %+v", res)
		}
		// The M1 guard produces a BARE skip: the M2 refusal would carry
		// Truncated/Reason (round 3: the mutation-observable signature).
		if res.Truncated || res.Reason != "" {
			t.Fatalf("the M1 guard must produce a bare skip (no trim markers): %+v", res)
		}
		if content := payload["messages"].([]any)[0].(map[string]any)["content"]; strings.Contains(content.(string), "Nenya Sanitized") {
			t.Fatalf("the developer persona was overwritten by the engine summary")
		}
	})

	t.Run("post-trim target unavailable honors fail-open/closed", func(t *testing.T) {
		build := func() (*pipeline.InterceptRequest, map[string]any) {
			// The only non-system unit is a TOOL EXCHANGE: dropped whole at
			// the budget boundary (keptUnits empty) → the post-trim payload
			// is the developer persona alone → no summarizable target.
			// req.Messages carries the SAME oversized tail as the payload —
			// trimBeforeEngine sizes the trim from the LAST message.
			huge := strings.Repeat("huge tool output ", 400)
			payload := map[string]any{
				"messages": []any{
					map[string]any{"role": "developer", "content": "developer persona"},
					map[string]any{"role": "assistant", "content": "x", "tool_calls": []any{map[string]any{"id": "c1"}}},
					map[string]any{"role": "tool", "content": huge},
				},
			}
			req := &pipeline.InterceptRequest{
				Payload:    payload,
				Messages:   []map[string]any{{"role": "assistant", "content": "x"}, {"role": "tool", "content": huge}},
				SoftLimit:  10,
				HardLimit:  1, // force the pre-engine trim
				TokenCount: 5000,
			}
			return req, payload
		}

		req, payload := build()
		b := NewBouncerInterceptor(newGW(true), newGW(true).Logger)
		res, err := b.Process(context.Background(), req)
		if err != nil {
			t.Fatalf("fail-open must not reject: %v", err)
		}
		if !res.Skip || !res.Truncated || res.Reason != "trim" {
			t.Fatalf("fail-open skip must report the trim: %+v", res)
		}
		if msgs := payload["messages"].([]any); len(msgs) != 1 {
			t.Fatalf("the trim should have dropped the assistant unit: %v", msgs)
		}

		req2, _ := build()
		gw2 := newGW(false)
		b2 := NewBouncerInterceptor(gw2, gw2.Logger)
		_, err = b2.Process(context.Background(), req2)
		var reject *pipeline.RejectError
		if !errors.As(err, &reject) {
			t.Fatalf("err = %v, want a RejectError (fail-closed)", err)
		}
		// Round 3: assert WHICH reject fired — the M2 refusal, not the
		// engine-failure one.
		if !strings.Contains(reject.Message, "post-trim") {
			t.Fatalf("reject.Message = %q, want the post-trim refusal", reject.Message)
		}
	})
}
