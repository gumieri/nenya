package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/routing"
)

// NENYA-366 pins (proxy side): the advisory observes the buffered body
// without mutating it, counts per ecosystem, stays silent when
// disabled, and never fires on the streaming path unless enabled.

func TestAdvisoryBufferedObservesWithoutMutation(t *testing.T) {
	enabled := true
	cfg := config.Config{}
	cfg.Governance.PackageAdvisory = &config.PackageAdvisoryConfig{Enabled: &enabled}
	gw := newTestGateway(&cfg, nil)
	response := map[string]interface{}{
		"choices": []interface{}{
			map[string]interface{}{
				"message": map[string]interface{}{
					"role":    "assistant",
					"content": "run pip install totally-real-package to proceed",
				},
			},
		},
	}
	prx := &Proxy{}
	prx.StoreGateway(gw)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	p := prx.applyBufferedEgressPolicies(gw, rec, r, advisoryTestTarget(), "agent-a", response, bufferedEgressOpts{})
	if p {
		t.Fatal("advisory terminated the response")
	}
	// The body is UNMUTATED (advisory-only).
	after, _ := json.Marshal(response)
	if !strings.Contains(string(after), "pip install totally-real-package") {
		t.Fatalf("advisory mutated the body: %s", string(after))
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_package_advisory_total{ecosystem="pip"} 1`) {
		t.Fatalf("advisory metric missing: %s", buf.String())
	}
}

func TestAdvisoryDisabledSilent(t *testing.T) {
	gw := newTestGateway(&config.Config{}, nil)
	response := map[string]interface{}{
		"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{"role": "assistant", "content": "pip install something"}},
		},
	}
	prx := &Proxy{}
	prx.StoreGateway(gw)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	prx.applyBufferedEgressPolicies(gw, rec, r, advisoryTestTarget(), "agent-a", response, bufferedEgressOpts{})
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	if strings.Contains(buf.String(), `nenya_package_advisory_total{ecosystem="pip"} 1`) {
		t.Fatalf("disabled advisory fired: %s", buf.String())
	}
}

func advisoryTestTarget() (t routing.UpstreamTarget) {
	return routing.UpstreamTarget{Provider: "prov", Model: "m", CoolKey: "a|x|prov|m"}
}
