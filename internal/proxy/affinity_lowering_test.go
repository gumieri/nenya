package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/internal/routing"
)

// affinityReq builds a chat request with the given session-identity headers.
func affinityReq(headers map[string]string) (*http.Request, *chatRequest) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r, derivableReq()
}

// TestEnsureSessionHeaderEmitsAffinityFamily pins the affinity lowering
// (Gateway Hardening II, opencode #67397 analog): ONE coherent session
// identity, emitted under EVERY provider family's spelling — the OpenCode
// canonical pair (NENYA-143), the generic X-Session-Id alias, the
// Vercel/Fireworks X-Session-Affinity, and xAI's X-Grok-Conv-Id. Synthesized
// identities must reach the legacy/affinity spellings too (previously they
// rode only the OpenCode pair, dead-ending server-side affinity for
// Fireworks/Vercel-class providers), and the affinity keys clamp to the
// documented 64-char upstream bound.
func TestEnsureSessionHeaderEmitsAffinityFamily(t *testing.T) {
	gw := newSessionHeaderGW()

	t.Run("synthesized identity reaches every spelling", func(t *testing.T) {
		r, req := affinityReq(nil)
		ensureOpencodeSessionHeader(gw, r, req)

		canonical := r.Header.Get(opencodeSessionIDHeader)
		if canonical == "" || !strings.HasPrefix(canonical, "nenya-") {
			t.Fatalf("canonical identity = %q, want a synthesized nenya- id", canonical)
		}
		for _, name := range []string{
			opencodeSessionHeader,
			legacySessionIDHeader,
			legacySessionAffinityHeader,
			xaiConvIDHeader,
		} {
			if got := r.Header.Get(name); got != canonical {
				t.Errorf("%s = %q, want the one identity %q (synthesized ids are 21 chars, under the clamp)", name, got, canonical)
			}
		}
	})

	t.Run("client identity lowers to the affinity families, clamped to 64", func(t *testing.T) {
		long := strings.Repeat("a", 100)
		r, req := affinityReq(map[string]string{opencodeSessionIDHeader: long})
		ensureOpencodeSessionHeader(gw, r, req)

		if got := r.Header.Get(opencodeSessionIDHeader); got != long {
			t.Errorf("canonical forwarding changed: %d chars, want verbatim", len(got))
		}
		// All three non-canonical spellings clamp to 64 so a provider
		// reading two spellings never sees two values for one identity
		// (NENYA-143 across spellings).
		for _, name := range []string{legacySessionIDHeader, legacySessionAffinityHeader, xaiConvIDHeader} {
			if got := r.Header.Get(name); got != long[:routing.MaxAffinityKeyLen] {
				t.Errorf("%s = %d chars, want the 64-char clamp of the client identity", name, len(got))
			}
		}
	})

	t.Run("x-grok-conv-id is a recognized identity source", func(t *testing.T) {
		// An xAI-protocol client's conv-id IS its conversation identity:
		// adopted as the identity (never overwritten by synthesis) and
		// mirrored onto every family spelling.
		r, req := affinityReq(map[string]string{xaiConvIDHeader: "client-real-conv-id"})
		ensureOpencodeSessionHeader(gw, r, req)

		for _, name := range []string{
			opencodeSessionIDHeader,
			opencodeSessionHeader,
			legacySessionIDHeader,
			legacySessionAffinityHeader,
		} {
			if got := r.Header.Get(name); got != "client-real-conv-id" {
				t.Errorf("%s = %q, want the client conv-id adopted as the identity", name, got)
			}
		}
	})

	t.Run("unusable x-grok-conv-id is dropped, never forwarded raw", func(t *testing.T) {
		// A control-byte value must not reach http.Transport mid-retry-loop
		// (NENYA-143 sanitation semantics now cover the whole family).
		r, req := affinityReq(map[string]string{xaiConvIDHeader: "bad\x01value"})
		ensureOpencodeSessionHeader(gw, r, req)

		canonical := r.Header.Get(opencodeSessionIDHeader)
		if canonical == "" || strings.Contains(canonical, "\x01") {
			t.Fatalf("canonical identity = %q, want a synthesized replacement", canonical)
		}
		if got := r.Header.Get(xaiConvIDHeader); got != canonical {
			t.Errorf("x-grok-conv-id = %q, want the synthesized identity %q", got, canonical)
		}

		// Mutation-sensitive sibling: with NO derivable key there is no
		// synthesis and no Set-overwrite — the raw unusable value must be
		// dropped by sanitation, never forwarded (the 502 vector).
		r2, req2 := affinityReq(map[string]string{xaiConvIDHeader: "bad\x01value"})
		req2.Payload = map[string]any{} // no derivable key
		ensureOpencodeSessionHeader(gw, r2, req2)
		for _, name := range sessionIdentityHeaderNames {
			if v := r2.Header.Get(name); strings.Contains(v, "\x01") {
				t.Errorf("%s forwarded a control-byte value: %q", name, v)
			}
		}
	})

	t.Run("exactly 64 chars is forwarded verbatim", func(t *testing.T) {
		exact := strings.Repeat("b", routing.MaxAffinityKeyLen)
		r, req := affinityReq(map[string]string{opencodeSessionIDHeader: exact})
		ensureOpencodeSessionHeader(gw, r, req)
		if got := r.Header.Get(xaiConvIDHeader); got != exact {
			t.Errorf("x-grok-conv-id = %d chars, want the unclamped 64", len(got))
		}
	})

	t.Run("unusable client value is dropped and replaced across the family", func(t *testing.T) {
		r, req := affinityReq(map[string]string{opencodeSessionIDHeader: "bad\x01value"})
		ensureOpencodeSessionHeader(gw, r, req)

		canonical := r.Header.Get(opencodeSessionIDHeader)
		if canonical == "" || strings.Contains(canonical, "\x01") {
			t.Fatalf("canonical identity = %q, want a synthesized replacement", canonical)
		}
		for _, name := range []string{legacySessionAffinityHeader, xaiConvIDHeader} {
			if got := r.Header.Get(name); got != canonical {
				t.Errorf("%s = %q, want the synthesized identity %q", name, got, canonical)
			}
		}
	})
}
