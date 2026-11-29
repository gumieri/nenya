package infra

import (
	"strings"
	"testing"
)

// NENYA-357 pins: the pseudonym counters exist, are nil-safe, and export
// through the Prometheus writer.
func TestRecordPseudonymCounters(t *testing.T) {
	m := NewMetrics()
	m.RecordPseudonymTermsPatched(2)
	m.RecordPseudonymTermsPatched(1)
	m.RecordPseudonymRestored(3)
	buf := &strings.Builder{}
	m.WritePrometheus(buf)
	out := buf.String()
	if !strings.Contains(out, "nenya_pseudonym_terms_patched_total 3") {
		t.Fatalf("patched counter wrong in:\n%s", out)
	}
	if !strings.Contains(out, "nenya_pseudonym_restored_total 3") {
		t.Fatalf("restored counter wrong in:\n%s", out)
	}
}

// Nil receiver is a no-op (the nil-safe Metrics convention).
func TestRecordPseudonymCountersNilSafe(t *testing.T) {
	var m *Metrics
	m.RecordPseudonymTermsPatched(1)
	m.RecordPseudonymRestored(1)
}
