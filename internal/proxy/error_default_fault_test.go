package proxy

import (
	"net/http"
	"testing"

	"github.com/nenya/internal/infra"
)

// NENYA-488 pin (b): upstream 408s classify as the client-fault
// user_request_timeout kind, and the built-in request-fault default
// matchers catch Cloudflare's edge blocks (a 403 wearing "error code:
// 1010", and 405 method refusals) without provider-configured rules.

func TestParseProviderError408(t *testing.T) {
	t.Parallel()
	gwErr := ParseProviderError("cloudflare-test", http.StatusRequestTimeout, []byte(`{"error":"request timed out"}`), nil)
	if gwErr == nil {
		t.Fatal("a 408 must classify")
	}
	if gwErr.Type != ErrorTypeUserRequestTimeout {
		t.Fatalf("type = %q, want %q", gwErr.Type, ErrorTypeUserRequestTimeout)
	}
	if mapErrorKind(gwErr.Type) != infra.ErrorKindUserRequestTimeout {
		t.Fatalf("mapped kind = %v, want user_request_timeout", mapErrorKind(gwErr.Type))
	}
}

func TestDefaultRequestFaultMatchers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"cloudflare 1010 ban", http.StatusForbidden, "error code: 1010", true},
		{"cloudflare 1010 mixed case", http.StatusForbidden, "Error Code: 1010", true},
		{"method not allowed", http.StatusMethodNotAllowed, `{"error":"method not allowed"}`, true},
		// Controls: the matcher must NOT widen provider-fault classes.
		{"plain 403", http.StatusForbidden, `{"error":"forbidden"}`, false},
		{"1010 body on 5xx stays provider-fault", http.StatusBadGateway, "error code: 1010", false},
		{"500 stays provider-fault", http.StatusInternalServerError, "boom", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := defaultRequestFaultReason(tc.status, []byte(tc.body))
			if (reason != "") != tc.want {
				t.Fatalf("defaultRequestFaultReason(%d, %q) = %q, want fault=%v", tc.status, tc.body, reason, tc.want)
			}
		})
	}
}
