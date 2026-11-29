package routing

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
)

// NENYA-365 pins: the request-frame field policy. Audit (default)
// changes nothing; strip deletes unknown and denied fields before the
// conversion; block returns the typed sentinel the funnel maps to a
// terminal 400. Allowed unknown fields are exempt; the verdict is
// logged once per logical request.

func framePolicyGW(mode string, allow, deny []string) TransformDeps {
	cfg := config.Config{}
	cfg.Governance.RequestFrame = &config.RequestFrameConfig{Mode: mode, Allow: allow, Deny: deny}
	return TransformDeps{
		Config:  &cfg,
		Metrics: infra.NewMetrics(),
	}
}

func framePayload(t *testing.T, deps TransformDeps, payload map[string]interface{}) (map[string]interface{}, error) {
	t.Helper()
	err := applyRequestFramePolicy(deps, payload)
	return payload, err
}

func TestFramePolicyAuditModeUntouched(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeAudit, nil, nil)
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"weird_client_field": 1,
	}
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("audit mode errored: %v", err)
	}
	if _, ok := payload["weird_client_field"]; !ok {
		t.Fatal("audit mode stripped a field")
	}
}

func TestFramePolicyStripRemovesUnknownAndDenied(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeStrip,
		[]string{"operator_extension"}, // allowed unknown
		[]string{"metadata"})           // denied KNOWN field
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"weird_client_field": 1,                                  // unknown → stripped
		"operator_extension": "keep",                             // allowed → kept
		"metadata":           map[string]any{"user_id": "alice"}, // denied → stripped
		"temperature":        0.5,                                // known, not denied → kept
	}
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("strip errored: %v", err)
	}
	if _, ok := payload["weird_client_field"]; ok {
		t.Fatal("unknown field survived strip")
	}
	if _, ok := payload["metadata"]; ok {
		t.Fatal("denied field survived strip")
	}
	if _, ok := payload["operator_extension"]; !ok {
		t.Fatal("allowed field was stripped")
	}
	if _, ok := payload["temperature"]; !ok {
		t.Fatal("known field was stripped")
	}
	var buf bytes.Buffer
	deps.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_request_frame_policy_total{action="strip"} 1`) {
		t.Fatalf("strip metric missing: %s", buf.String())
	}
}

func TestFramePolicyBlockReturnsSentinel(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeBlock, nil, nil)
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"weird_client_field": 1,
		"another_oddity":     true,
	}
	_, err := framePayload(t, deps, payload)
	if !errors.Is(err, ErrFramePolicyViolation) {
		t.Fatalf("err = %v, want ErrFramePolicyViolation", err)
	}
	// The sentinel names the offending fields (sorted, capped).
	if !strings.Contains(err.Error(), "another_oddity") || !strings.Contains(err.Error(), "weird_client_field") {
		t.Fatalf("sentinel does not name fields: %v", err)
	}
	// Block mode does NOT strip — the payload is the caller's problem
	// (the request is refused; there is nothing to redact).
	if _, ok := payload["weird_client_field"]; !ok {
		t.Fatal("block mode stripped fields (it must refuse, not edit)")
	}
	var buf bytes.Buffer
	deps.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_request_frame_policy_total{action="block"} 1`) {
		t.Fatalf("block metric missing: %s", buf.String())
	}
}

func TestFramePolicyBlockCleanFrameNil(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeBlock, nil, []string{"metadata"})
	payload := map[string]interface{}{
		"model": "m", "messages": []any{}, "temperature": 0.5,
	}
	out, err := framePayload(t, deps, payload)
	if err != nil {
		t.Fatalf("clean frame blocked: %v", err)
	}
	if out == nil {
		t.Fatal("payload lost")
	}
}

func TestFramePolicyDenyListedKnownFieldStrippedEvenInAuditLikeConfig(t *testing.T) {
	// The metadata privacy case: a deny-listed KNOWN field is stripped
	// while audit-mode unknown handling is untouched (deny always
	// applies in non-audit modes).
	deps := framePolicyGW(config.RequestFrameModeStrip, nil, []string{"metadata"})
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"metadata": map[string]any{"user_id": "alice"},
	}
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("strip errored: %v", err)
	}
	if _, ok := payload["metadata"]; ok {
		t.Fatal("deny-listed metadata survived")
	}
}

func TestFramePolicyStripIdempotentAcrossAttempts(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeStrip, nil, nil)
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"weird_client_field": 1,
	}
	// Attempt 1 strips; the failover restore does NOT resurrect the
	// field in this scenario (already-stripped shape re-checked).
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if _, ok := payload["weird_client_field"]; ok {
		t.Fatal("field survived two attempts")
	}
}

func TestFramePolicyLogOncePerRequest(t *testing.T) {
	deps := framePolicyGW(config.RequestFrameModeStrip, nil, nil)
	telemetry := &RequestTelemetry{}
	deps.Telemetry = telemetry
	payload := map[string]interface{}{
		"model": "m", "messages": []any{},
		"weird_client_field": 1,
	}
	if _, err := framePayload(t, deps, payload); err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	if !telemetry.FramePolicyLogged {
		t.Fatal("gate not set on first violation")
	}
	// The once-gate is what makes the warn once-per-request; the pin
	// asserts the flag flips and stays (the strip action still ran —
	// idempotence asserted in the test above).
}
