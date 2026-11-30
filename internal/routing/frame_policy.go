package routing

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/nenya/config"
)

// ErrFramePolicyViolation is the sentinel applyRequestFramePolicy
// returns in block mode; the dispatch funnel maps it to a terminal
// structured 400 (no failover — every target would refuse the same
// frame) instead of the transform-failure fallback that would dispatch
// the original body.
var ErrFramePolicyViolation = errors.New("request frame violates the field policy")

// maxFramePolicyFields caps the field list in errors and logs so a
// hostile body cannot flood either.
const maxFramePolicyFields = 16

// frameViolation carries the policy verdict for one request frame.
type frameViolation struct {
	unknown []string // fields no format path consumes and not allow-listed
	denied  []string // operator-forbidden fields
}

// empty reports whether anything violated the policy.
func (v frameViolation) empty() bool {
	return len(v.unknown) == 0 && len(v.denied) == 0
}

// allNames returns the sorted, capped union of violating field names.
func (v frameViolation) allNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range append(append([]string{}, v.unknown...), v.denied...) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	if len(out) > maxFramePolicyFields {
		out = out[:maxFramePolicyFields]
	}
	return out
}

// requestFrameViolation evaluates the NENYA-365 request-frame field
// policy: unknown fields (not in the format-consumed set, not
// allow-listed) and operator-denied fields.
func requestFrameViolation(deps TransformDeps, payload map[string]interface{}) frameViolation {
	allow := deps.Config.Governance.EffectiveRequestFrameAllow()
	deny := deps.Config.Governance.EffectiveRequestFrameDeny()
	var v frameViolation
	for field := range payload {
		if _, forbidden := deny[field]; forbidden {
			v.denied = append(v.denied, field)
			continue
		}
		if _, known := knownRequestFields[field]; known {
			continue
		}
		if _, allowed := allow[field]; allowed {
			continue
		}
		v.unknown = append(v.unknown, field)
	}
	return v
}

// applyRequestFramePolicy is the NENYA-365 request-frame field policy,
// running at the top of TransformRequestForUpstream — before any
// gateway injection or format conversion reads the frame. Modes:
//
//   - audit (default): the NENYA-186 behavior — unknown fields counted
//     and logged by auditRequestFields downstream, body untouched;
//   - strip: violating fields DELETED from the payload before the
//     conversion (the shared failover payload is restored to the
//     client's shape between attempts, so a re-applied strip on the
//     next attempt is idempotent);
//   - block: the caller receives ErrFramePolicyViolation naming the
//     offending fields — a terminal refusal, never the
//     transform-failure fallback that would dispatch the original body.
//
// The verdict is logged once per logical request (the Telemetry gate);
// strip/block actions re-run per attempt — idempotent for strip,
// deterministic for block.
func applyRequestFramePolicy(deps TransformDeps, payload map[string]interface{}) error {
	mode := deps.Config.Governance.EffectiveRequestFrameMode()
	if deps.Config.Governance.RequestFrame == nil || mode == config.RequestFrameModeAudit {
		return nil
	}
	v := requestFrameViolation(deps, payload)
	if v.empty() {
		return nil
	}
	names := v.allNames()
	if mode == config.RequestFrameModeBlock {
		deps.Metrics.RecordFramePolicy("block")
		noteFramePolicy(deps, mode, names)
		return fmt.Errorf("%w: %s", ErrFramePolicyViolation, strings.Join(names, ", "))
	}
	for _, f := range v.unknown {
		delete(payload, f)
	}
	for _, f := range v.denied {
		delete(payload, f)
	}
	deps.Metrics.RecordFramePolicy("strip")
	noteFramePolicy(deps, mode, names)
	return nil
}

// noteFramePolicy warns once per logical request (the Telemetry gate);
// nil Telemetry keeps the per-attempt semantics for callers without
// request scope.
func noteFramePolicy(deps TransformDeps, mode string, names []string) {
	if deps.Telemetry != nil {
		if deps.Telemetry.FramePolicyLogged {
			return
		}
		deps.Telemetry.FramePolicyLogged = true
	}
	deps.log().Warn("request frame policy violation",
		"mode", mode,
		"fields", names)
}
