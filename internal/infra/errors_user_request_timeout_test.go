package infra

import (
	"net/http"
	"testing"
)

// NENYA-488 pin (b): the 408 mapping — a new client-fault error kind,
// user_request_timeout, in the request-fault taxonomy (request-scoped,
// never retried, never failed over, surfaced to the client as 408).

func TestUserRequestTimeoutKind(t *testing.T) {
	t.Parallel()
	if ErrorKindUserRequestTimeout != ErrorKind("user_request_timeout") {
		t.Fatalf("kind spelling = %q, want user_request_timeout", ErrorKindUserRequestTimeout)
	}
	if got := ErrorKindUserRequestTimeout.Scope(); got != ScopeRequest {
		t.Fatalf("scope = %v, want request (the CLIENT sent the request too slowly)", got)
	}
	if got := ErrorKindUserRequestTimeout.HTTPStatus(); got != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408", got)
	}
	if ErrorKindUserRequestTimeout.Retryable() {
		t.Fatal("a 408 is deterministic for an identical retry — not retryable")
	}
	if ErrorKindUserRequestTimeout.ShouldFailover() {
		t.Fatal("a client-fault error must not charge failover rotation")
	}
}
