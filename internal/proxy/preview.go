package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
)

// previewMaxBodyBytes caps a pipeline preview request. The preview runs
// security stages over the body and echoes the result back to the
// caller — a cap an order of magnitude under the dispatch limit keeps
// even that echo bounded.
const previewMaxBodyBytes = 1 << 20

// previewStage is one per-stage entry of the preview report.
type previewStage struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"` // modified | skipped | would_reject
	Detail  string `json:"detail,omitempty"`
}

// chainPipelinePreview registers the admin-only pipeline preview route.
func (p *Proxy) chainPipelinePreview(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request) {
	p.chainEndpoint(http.MethodPost, "/v1/pipeline/preview", true, func(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
		p.handlePipelinePreview(gw, w, r, apiKey)
	})(gw, w, r)
}

// isAdminKey reports whether the authenticated key carries the admin
// role. The primary token authenticates as the synthetic admin key, so
// operator deployments get the preview by default.
func isAdminKey(apiKey *config.ApiKey) bool {
	if apiKey == nil {
		return false
	}
	for _, role := range apiKey.Roles {
		if role == "admin" {
			return true
		}
	}
	return false
}

// handlePipelinePreview implements /v1/pipeline/preview (NENYA-364):
// an admin-only, no-upstream-call dry run of the deterministic security
// pipeline — redact, tier-1 injection, entropy, in production priority
// order — over a caller-supplied chat-completions-shaped body. The
// response reports each stage's outcome and the payload that WOULD be
// dispatched. Nothing is routed, no provider is contacted, and no
// engine (bouncer/TF-IDF/tier-2 escalation) is invoked: the preview is
// deterministic by design. Simulated redactions never touch the
// production audit log or the production redaction counters — the
// stages here run on fresh, sink-less instances.
func (p *Proxy) handlePipelinePreview(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, apiKey *config.ApiKey) {
	if !isAdminKey(apiKey) {
		keyName := "(anonymous)"
		if apiKey != nil {
			keyName = apiKey.Name
		}
		gw.Metrics.IncAuthDenials(keyName, "admin_required")
		gw.Metrics.RecordPipelinePreview("denied")
		writeStructuredError(w, http.StatusForbidden, infra.ErrorKindAuthFailed,
			"the pipeline preview requires an admin key")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, previewMaxBodyBytes)
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		gw.Metrics.RecordPipelinePreview("error")
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeStructuredError(w, http.StatusRequestEntityTooLarge, infra.ErrorKindPayloadTooLarge,
				"preview body exceeds the 1 MiB cap")
			return
		}
		writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest,
			"preview body must be a JSON object (chat-completions shape)")
		return
	}
	if len(payload) == 0 {
		gw.Metrics.RecordPipelinePreview("error")
		writeStructuredError(w, http.StatusBadRequest, infra.ErrorKindInvalidRequest,
			"preview body is empty")
		return
	}
	messages, _ := payload["messages"].([]any)
	model, _ := payload["model"].(string)
	identity := model
	if identity == "" {
		identity = "preview"
	}
	req := &pipeline.InterceptRequest{
		Payload:   payload,
		Messages:  messagesToMaps(messages),
		AgentName: identity,
	}

	stages, previewErr := p.runPreviewStages(gw, req)
	if previewErr != nil {
		gw.Metrics.RecordPipelinePreview("error")
		writeStructuredError(w, http.StatusServiceUnavailable, infra.ErrorKindInternal,
			"preview pipeline operational failure")
		return
	}
	gw.Metrics.RecordPipelinePreview("ok")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":               model,
		"stages":              stages,
		"payload":             req.Payload,
		"upstream_dispatched": false,
	})
}

// runPreviewStages executes the deterministic security stages in
// production priority order over the request, reporting per-stage
// outcomes. Fresh interceptor instances are used — nil metrics, no
// audit sink — so a preview never pollutes production counters or the
// tamper-evident log. A strict enforcement decision (RejectError)
// STOPS the preview at that stage — exactly what production would do —
// and is reported as would_reject; an operational failure returns an
// error (the handler renders it as a 503, mirroring strict-mode
// fail-closed semantics).
func (p *Proxy) runPreviewStages(gw *gateway.NenyaGateway, req *pipeline.InterceptRequest) ([]previewStage, error) {
	var stages []previewStage

	// Redact (priority 10).
	if len(gw.SecretPatterns) > 0 {
		redact := pipeline.NewRedactInterceptor(true, gw.SecretPatterns, gw.Config.Bouncer.RedactionLabel, nil)
		stage, err := runPreviewStage("redact", redact, req)
		if err != nil {
			return nil, err
		}
		stages = append(stages, stage)
		if stage.Outcome == "would_reject" {
			return stages, nil
		}
	}

	// Injection (priority 15), tier-1 deterministic only — escalation is
	// stripped from the preview config because the preview never invokes
	// an engine.
	injection, err := pipeline.NewInjectionInterceptor(previewInjectionConfig(gw), gw.Config.Agents, nil, &pipeline.InjectionEscalationDeps{Logger: gw.Logger})
	if err != nil {
		return nil, err
	}
	// Preview parity: the preview must classify the gateway's own canary
	// marker identically to the live chain, so it derives the matcher
	// from the same live configuration and FAILS CLOSED on derivation
	// error (503 via the handler), exactly like the serving chain build —
	// a degraded preview would report classifications (exemptions) the
	// live gateway can never have. Unreachable post-validation.
	markerRe, markerErr := pipeline.CanaryMarkerMatcher(gw.Config.Governance.Canary.EffectivePrefix(), gw.Config.Governance.Canary.EffectiveTemplate())
	if markerErr != nil {
		return nil, fmt.Errorf("canary marker matcher: %w", markerErr)
	}
	injection.SetGatewayMarkerMatcher(markerRe)
	stage, procErr := runPreviewStage("injection", injection, req)
	if procErr != nil {
		return nil, procErr
	}
	stages = append(stages, stage)
	if stage.Outcome == "would_reject" {
		return stages, nil
	}

	// Entropy (priority 20).
	if gw.Config.Bouncer.EntropyEnabled {
		filter := pipeline.NewEntropyFilter(gw.Config.Bouncer.EntropyThreshold, gw.Config.Bouncer.EntropyMinToken)
		entropy := pipeline.NewEntropyInterceptor(filter, gw.Config.Bouncer.RedactionLabel, nil)
		stage, procErr := runPreviewStage("entropy", entropy, req)
		if procErr != nil {
			return nil, procErr
		}
		stages = append(stages, stage)
	}

	return stages, nil
}

// runPreviewStage runs one interceptor over the request and maps the
// outcome. A RejectError (strict enforcement decision) is REPORTED —
// the whole point of the preview is showing what the pipeline would do
// — not turned into a client error.
func runPreviewStage(name string, interceptor pipeline.Interceptor, req *pipeline.InterceptRequest) (previewStage, error) {
	before, snapErr := json.Marshal(req.Payload)
	if snapErr != nil {
		return previewStage{Name: name, Outcome: "modified", Detail: "snapshot unavailable"}, nil
	}
	res, err := interceptor.Process(context.Background(), req)
	if err != nil {
		var reject *pipeline.RejectError
		if errors.As(err, &reject) {
			return previewStage{Name: name, Outcome: "would_reject", Detail: reject.Message}, nil
		}
		return previewStage{}, err
	}
	if res != nil && res.Skip {
		return previewStage{Name: name, Outcome: "skipped", Detail: res.Reason}, nil
	}
	after, snapErr := json.Marshal(req.Payload)
	if snapErr != nil {
		return previewStage{Name: name, Outcome: "modified", Detail: res.Reason}, nil
	}
	if !bytes.Equal(before, after) {
		return previewStage{Name: name, Outcome: "modified", Detail: res.Reason}, nil
	}
	return previewStage{Name: name, Outcome: "skipped", Detail: res.Reason}, nil
}

// previewInjectionConfig copies the governance injection section with
// tier-2 escalation stripped: the preview is deterministic-only and
// never invokes an engine.
func previewInjectionConfig(gw *gateway.NenyaGateway) *config.InjectionConfig {
	if gw.Config.Governance.Injection == nil {
		return &config.InjectionConfig{}
	}
	c := *gw.Config.Governance.Injection
	c.Escalation = nil
	return &c
}

// messagesToMaps converts the decoded []any messages to the pipeline's
// map shape; non-object entries are dropped (the pipeline skips them).
func messagesToMaps(messages []any) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		if mm, ok := m.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}
