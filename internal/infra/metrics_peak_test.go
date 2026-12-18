package infra

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
)

// TestMetrics_RecordPeakRouting pins the peak-routing guard counter
// (NENYA-467): nenya_peak_routing_total{provider,action} counts every
// dispatch-time skip grouped per provider, and the recorder is nil-safe.
func TestMetrics_RecordPeakRouting(t *testing.T) {
	var nilM *Metrics
	nilM.RecordPeakRouting("zai-coding-plan", "skipped") // must not panic

	m := NewMetrics()
	m.RecordPeakRouting("zai-coding-plan", "skipped")
	m.RecordPeakRouting("zai-coding-plan", "skipped")
	m.RecordPeakRouting("deepseek", "skipped")

	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	values := map[string]float64{}
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.HasPrefix(line, "nenya_peak_routing_total{") {
			continue
		}
		idx := strings.LastIndex(line, "} ")
		if idx < 0 {
			t.Fatalf("malformed exposition line %q", line)
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(line[idx+2:]), 64)
		if err != nil {
			t.Fatalf("unparsable exposition line %q: %v", line, err)
		}
		values[line[len("nenya_peak_routing_total{"):idx]] = v
	}
	get := func(provider string) float64 {
		for labels, v := range values {
			if strings.Contains(labels, `provider="`+provider+`"`) && strings.Contains(labels, `action="skipped"`) {
				return v
			}
		}
		return -1
	}
	if got := get("zai-coding-plan"); got != 2 {
		t.Fatalf("nenya_peak_routing_total{provider=zai-coding-plan} = %v, want 2 (exposition: %s)", got, buf.String())
	}
	if got := get("deepseek"); got != 1 {
		t.Fatalf("nenya_peak_routing_total{provider=deepseek} = %v, want 1", got)
	}
}
