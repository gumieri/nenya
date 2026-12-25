package util

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// NENYA-488 pin (a): permanent TLS failures must exhaust no retries.
// Certificate verification (unknown authority, expired, constraint
// violations) and hostname mismatches are deterministic — a same-config
// retry re-fails and only burns the attempt budget, exactly like a 4xx.

func TestDoWithRetryPermanentTLSError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"certificate verification", &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}},
		{"hostname mismatch", x509.HostnameError{Host: "api.example.com"}},
		{"certificate invalid", x509.CertificateInvalidError{Reason: x509.Expired, Detail: "expired"}},
		{"unknown authority", x509.UnknownAuthorityError{}},
		{"name constraint violation", x509.ConstraintViolationError{}},
		{"plaintext on TLS port", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}},
		{"wrapped verification", fmt.Errorf("dispatch: %w", &tls.CertificateVerificationError{Err: errors.New("bad cert")})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			err := DoWithRetry(context.Background(), 5, func() error {
				attempts++
				return tc.err
			})
			if attempts != 1 {
				t.Fatalf("a permanent TLS failure must exhaust no retries, got %d attempts", attempts)
			}
			var perm *PermanentError
			if !errors.As(err, &perm) {
				t.Fatalf("the error must surface as a PermanentError, got %T", err)
			}
			if !errors.Is(perm.Err, tc.err) {
				t.Fatalf("the TLS cause must remain reachable through the wrap, got %v", perm.Err)
			}
		})
	}
}

func TestDoWithRetryRespPermanentTLSError(t *testing.T) {
	t.Parallel()
	attempts := 0
	resp, err := DoWithRetryResp(context.Background(), 5, func() (*http.Response, error) {
		attempts++
		return nil, &tls.CertificateVerificationError{Err: errors.New("bad cert")}
	})
	if attempts != 1 {
		t.Fatalf("a permanent TLS failure must exhaust no retries, got %d attempts", attempts)
	}
	if resp != nil {
		t.Fatal("the response must be nil on a permanent TLS failure")
	}
	var perm *PermanentError
	if !errors.As(err, &perm) {
		t.Fatalf("the error must surface as a PermanentError, got %T", err)
	}
}

// TestDoWithRetryTransientStillRetries is the control: a plain network
// error must still consume the attempt budget.
func TestDoWithRetryTransientStillRetries(t *testing.T) {
	t.Parallel()
	attempts := 0
	_ = DoWithRetry(context.Background(), 3, func() error {
		attempts++
		return errors.New("connection reset by peer")
	})
	if attempts != 3 {
		t.Fatalf("a transient error must still be retried, got %d attempts", attempts)
	}
}
