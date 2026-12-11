package oauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// LoopbackRedirect binds the loopback callback listener for the
// authorization-code flow (RFC 8252 §7): exactly one request — the
// authorization server's redirect — is served, and its code + state
// are delivered through a channel for validation.
type LoopbackRedirect struct {
	ln          net.Listener
	redirectURI string
	srv         *http.Server
	ch          chan loopbackResult
	closeOnce   sync.Once
	// drained marks the redirect as consumed: later fetches (a browser
	// reload, a prefetch) get Gone instead of a second confirmation.
	// Atomic: concurrent handler goroutines (a browser prefetch racing
	// the redirect) read/write it (AGENTS §14).
	drained atomic.Bool
}

// loopbackResult carries the redirect's query outcome to AwaitCode.
type loopbackResult struct {
	code  string
	state string
	err   error
}

// NewState generates the anti-CSRF state parameter: 32 random bytes,
// hex — 64 chars, unique per flow.
func NewState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating state: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// StartLoopbackRedirect binds the configured loopback redirect.
//
// OWNERSHIP (AGENTS §14): the listener + Serve goroutine leak if the
// flow abandons between Start and AwaitCode — EVERY path must reach
// AwaitCode (which closes on return) or call Close explicitly.
//
// A
// redirect with NO port (or port 0) binds an EPHEMERAL port (RFC 8252
// §7.3 port-variance) and the returned RedirectURI carries the bound
// port; a FIXED port must bind successfully (the configured
// redirect_uri must match what the authorization server registered).
// Only loopback hosts are allowed — the redirect is the channel a
// BROWSER completes, and a non-loopback host would publish the code
// carrier.
func StartLoopbackRedirect(redirectURI string) (*LoopbackRedirect, error) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return nil, fmt.Errorf("parsing redirect URI: %w", err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("the loopback redirect must be http, got %q", u.Scheme)
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("the redirect host must be loopback (127.0.0.1/localhost/::1), got %q", host)
	}
	port := u.Port()
	ephemeral := port == "" || port == "0"
	listenPort := port
	if ephemeral {
		listenPort = "0"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, listenPort))
	if err != nil {
		return nil, fmt.Errorf("binding the loopback listener: %w", err)
	}
	final := redirectURI
	if ephemeral {
		u.Host = net.JoinHostPort(host, fmt.Sprint(ln.Addr().(*net.TCPAddr).Port))
		final = u.String()
	}
	l := &LoopbackRedirect{
		ln:          ln,
		redirectURI: final,
		ch:          make(chan loopbackResult, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", l.handle)
	l.srv = &http.Server{
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  30 * time.Second,
	}
	go func() {
		// Serve returns ErrServerClosed on Close — expected at teardown.
		_ = l.srv.Serve(l.ln)
	}()
	return l, nil
}

// handle serves the single redirect request. The state is validated by
// AwaitCode (the caller holds the expected value); the handler only
// relays the query outcome so the browser gets its confirmation page
// immediately.
func (l *LoopbackRedirect) handle(w http.ResponseWriter, r *http.Request) {
	if l.drained.Load() {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte("<html><body><p>This authorization redirect has already been processed.</p></body></html>"))
		return
	}
	q := r.URL.Query()
	code := q.Get("code")
	state := q.Get("state")
	e := q.Get("error")
	desc := q.Get("error_description")
	if code == "" && e == "" {
		// Junk on the loopback port (a favicon fetch, a port probe) must
		// not consume the one-shot redirect slot (round-1 M).
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not the authorization redirect"))
		return
	}
	l.drained.Store(true)
	msg := ""
	status := http.StatusOK
	page := "<html><body><p>Authorization received — you can close this window.</p></body></html>"
	res := loopbackResult{code: code, state: state}
	if e != "" {
		msg = e
		if desc != "" {
			msg = e + ": " + desc
		}
		res.err = fmt.Errorf("authorization server error: %s", msg)
		status = http.StatusBadRequest
		page = "<html><body><p>Authorization failed: " + html.EscapeString(msg) + "</p></body></html>"
	}
	select {
	case l.ch <- res:
	default:
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(page))
}

// AwaitCode waits for the redirect and validates the anti-CSRF state
// (constant-time). Bounded by ctx and the timeout; the listener closes
// on return either way — one redirect per flow.
func (l *LoopbackRedirect) AwaitCode(ctx context.Context, expectedState string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		return "", errors.New("AwaitCode requires a positive timeout (the wait must be bounded)")
	}
	// Graceful teardown: the redirect handler may still be writing the
	// browser's confirmation page when the result lands in the channel —
	// a hard Close here would EOF the browser mid-response (pinned by
	// the race-mode flow test).
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = l.srv.Shutdown(shutdownCtx)
		_ = l.ln.Close()
	}()
	var timeoutCh <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	select {
	case res := <-l.ch:
		if res.err != nil {
			return "", res.err
		}
		if subtle.ConstantTimeCompare([]byte(res.state), []byte(expectedState)) != 1 {
			return "", errors.New("the redirect state does not match (possible CSRF)")
		}
		return res.code, nil
	case <-timeoutCh:
		return "", errors.New("timed out waiting for the authorization redirect")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Close shuts the listener down (idempotent).
func (l *LoopbackRedirect) Close() {
	l.closeOnce.Do(func() {
		_ = l.srv.Close()
	})
}

// RedirectURI returns the (port-resolved) redirect URI the
// authorization request must carry.
func (l *LoopbackRedirect) RedirectURI() string {
	return l.redirectURI
}
