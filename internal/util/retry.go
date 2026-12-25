// Package util provides shared utility functions for common operations
// including retry logic with exponential backoff, integer overflow
// protection, and string formatting.
//
// The retry helper (DoWithRetry) is used throughout the codebase
// to handle transient network errors and server-side failures.
package util

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/rand"
	"net/http"
	"time"
)

const (
	defaultMaxRetryAttempts  = 3
	exponentialBackoffMax    = 8 * time.Second
	exponentialBackoffBase   = 500 * time.Millisecond
	exponentialBackoffJitter = 750 * time.Millisecond
)

// CalculateBackoff returns the backoff duration for the given attempt number
// (0-indexed). Uses exponential backoff with jitter, capped at 8s.
//
// The jitter prevents thundering herd when multiple retries are scheduled
// simultaneously.
func CalculateBackoff(attempt int) time.Duration {
	delay := exponentialBackoffBase
	for range attempt {
		delay *= 2
		if delay >= exponentialBackoffMax {
			delay = exponentialBackoffMax
			break
		}
	}
	jitter := time.Duration(rand.Int63n(int64(exponentialBackoffJitter)))
	return delay + jitter
}

// DoWithRetry calls fn up to maxAttempts times. Returns nil on the first
// successful call (fn returns nil). Returns the last error if all attempts
// fail. Respects ctx cancellation during backoff waits.
//
// If maxAttempts <= 1, fn is called once with no retry.
//
// The function uses exponential backoff with jitter for retries:
// - Attempt 0: no delay (immediate)
// - Attempt 1: 500-1250ms
// - Attempt 2: 1000-2500ms
// - Attempt 3+: 2000-2750ms (capped at 8s)
//
// Context cancellation immediately stops retry attempts and returns ctx.Err().
// PermanentError marks an error that must not be retried. DoWithRetry and
// DoWithRetryResp return it immediately without backoff, letting call sites
// classify deterministic failures (e.g. non-retryable HTTP 4xx per
// AGENTS.md §8) at their own layer.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string { return e.Err.Error() }

func (e *PermanentError) Unwrap() error { return e.Err }

// isPermanentTLSError reports whether err is (or wraps) a TLS handshake
// failure no retry can fix (NENYA-488): certificate verification (unknown
// authority, expired, constraint violations) and hostname mismatches are
// deterministic — a same-config retry re-fails and only burns the attempt
// budget, exactly like a non-retryable 4xx.
func isPermanentTLSError(err error) bool {
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) {
		return true
	}
	var hostname x509.HostnameError
	if errors.As(err, &hostname) {
		return true
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) {
		return true
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return true
	}
	// NENYA-488 round 1: two deterministic classes the four core checks
	// miss — a name-constraint violation is its own type (not a
	// CertificateInvalidError), and plaintext/garbage on a TLS port is a
	// RecordHeaderError; both re-fail identically on a same-config retry.
	var constraint x509.ConstraintViolationError
	if errors.As(err, &constraint) {
		return true
	}
	var recordHeader tls.RecordHeaderError
	return errors.As(err, &recordHeader)
}

// asPermanentClassifies one failed attempt for the retry loops: an
// already-classified PermanentError passes through, a permanent TLS
// failure (NENYA-488a) is wrapped into one, and everything else returns
// nil (keep retrying).
func asPermanent(err error) error {
	var perm *PermanentError
	if errors.As(err, &perm) {
		return err
	}
	if isPermanentTLSError(err) {
		return &PermanentError{Err: err}
	}
	return nil
}

func DoWithRetry(ctx context.Context, maxAttempts int, fn func() error) error {
	if maxAttempts <= 1 {
		return fn()
	}

	var lastErr error
	for attempt := range maxAttempts {
		if err := fn(); err != nil {
			if permErr := asPermanent(err); permErr != nil {
				return permErr
			}
			lastErr = err
			if attempt == maxAttempts-1 {
				return lastErr
			}
			backoff := CalculateBackoff(attempt)
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
			continue
		}
		return nil
	}
	return lastErr
}

// DefaultMaxRetryAttempts returns the default maximum retry attempts.
func DefaultMaxRetryAttempts() int {
	return defaultMaxRetryAttempts
}

// DoWithRetryResp is like DoWithRetry but for HTTP request functions that
// return (*http.Response, error). The fn callback MUST close the response body
// on error paths (network error, 5xx) and return the response on success.
// The returned response's body is NOT closed — the caller must close it.
//
// This satisfies the bodyclose linter because the callback returns the
// response on success paths, showing ownership is transferred.
func DoWithRetryResp(ctx context.Context, maxAttempts int, fn func() (*http.Response, error)) (*http.Response, error) {
	if maxAttempts <= 1 {
		return fn()
	}

	var lastErr error
	for attempt := range maxAttempts {
		resp, err := fn()
		if err != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			if permErr := asPermanent(err); permErr != nil {
				return nil, permErr
			}
			lastErr = err
			if attempt == maxAttempts-1 {
				return nil, lastErr
			}
			backoff := CalculateBackoff(attempt)
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}
