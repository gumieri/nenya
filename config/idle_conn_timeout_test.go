package config

import (
	"testing"
	"time"
)

// NENYA-488 pin (c): the transport idle-keep-alive default exposes 60s —
// Meta's edge closes idle connections at ~70s, so the previous 90s sat
// INSIDE a known provider horizon and pooled connections died as RSTs
// mid-reuse. (Pre-fix the constant was 90: this pin failed against it.)
func TestDefaultIdleConnTimeout(t *testing.T) {
	t.Parallel()
	if DefaultIdleConnTimeoutSeconds != 60 {
		t.Fatalf("DefaultIdleConnTimeoutSeconds = %d, want 60 (below Meta's ~70s edge close)", DefaultIdleConnTimeoutSeconds)
	}
	p := &Provider{}
	if got := p.EffectiveIdleConnTimeout(); got != 60*time.Second {
		t.Fatalf("EffectiveIdleConnTimeout default = %v, want 60s", got)
	}
}
