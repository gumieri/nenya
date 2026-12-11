package oauth

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// browserHopAsync drives the browser leg of the flow against the
// loopback listener with a NO-PROXY client (a sandbox HTTP_PROXY would
// otherwise swallow the loopback hop). The goroutine's outcomes are
// collected through buffered channels so nothing touches t after the
// test completes; Cleanup drains a still-running hop.
func browserHopAsync(t *testing.T, target string) (statusCh <-chan int, errCh <-chan error) {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	sc := make(chan int, 1)
	ec := make(chan error, 1)
	go func() {
		resp, derr := client.Get(target)
		if derr != nil {
			ec <- derr
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		sc <- resp.StatusCode
	}()
	return sc, ec
}

func waitStatus(t *testing.T, sc <-chan int, ec <-chan error, want int) {
	t.Helper()
	select {
	case s := <-sc:
		if s != want {
			t.Errorf("browser status = %d, want %d", s, want)
		}
	case e := <-ec:
		t.Errorf("browser hop failed: %v", e)
	case <-time.After(2 * time.Second):
		t.Error("the browser hop did not complete")
	}
}

func TestLoopbackFlow(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/callback")
	if err != nil {
		t.Fatal(err)
	}
	// The ephemeral port RESOLVES: the redirect URI must carry the bound
	// port, not the configured 0 (round-1 disclosure: the unresolved :0
	// dialed a dead port).
	u, uerr := url.Parse(l.RedirectURI())
	if uerr != nil {
		t.Fatal(uerr)
	}
	if p := u.Port(); p == "" || p == "0" {
		t.Fatalf("the redirect URI must carry the bound port, got %s", l.RedirectURI())
	}
	state, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	sc, ec := browserHopAsync(t, l.RedirectURI()+"?code=the-code&state="+state)
	code, err := l.AwaitCode(context.Background(), state, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != "the-code" {
		t.Fatalf("code = %q", code)
	}
	waitStatus(t, sc, ec, http.StatusOK)
	// AwaitCode closes the listener (one redirect per flow).
	if _, err := l.AwaitCode(context.Background(), state, time.Second); err == nil {
		t.Fatal("a closed listener must not serve a second redirect")
	}
}

func TestLoopbackStateMismatch(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/cb")
	if err != nil {
		t.Fatal(err)
	}
	sc, ec := browserHopAsync(t, l.RedirectURI()+"?code=c&state=evil")
	if _, err := l.AwaitCode(context.Background(), "expected", 5*time.Second); err == nil || !strings.Contains(err.Error(), "state") {
		t.Fatalf("a mismatched state must fail (possible CSRF), err = %v", err)
	}
	waitStatus(t, sc, ec, http.StatusOK)
}

func TestLoopbackServerError(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/cb")
	if err != nil {
		t.Fatal(err)
	}
	sc, ec := browserHopAsync(t, l.RedirectURI()+"?error=access_denied&error_description=nope")
	if _, err := l.AwaitCode(context.Background(), "expected", 5*time.Second); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("an authorization-server error must surface, err = %v", err)
	}
	// A failed flow must not show the browser a success page.
	waitStatus(t, sc, ec, http.StatusBadRequest)
}

// TestLoopbackJunkDoesNotConsumeSlot pins the one-shot slot guard
// (round-1 M): junk on the loopback port (a favicon fetch) gets a 404
// and does NOT consume the redirect — the real hop still delivers.
func TestLoopbackJunkDoesNotConsumeSlot(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/cb")
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	// Junk first (sync): it must 404 without draining the slot.
	jsc, jec := browserHopAsync(t, l.RedirectURI()+"/favicon.ico")
	waitStatus(t, jsc, jec, http.StatusNotFound)
	// The real redirect still delivers.
	sc, ec := browserHopAsync(t, l.RedirectURI()+"?code=the-code&state="+state)
	code, err := l.AwaitCode(context.Background(), state, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != "the-code" {
		t.Fatalf("code = %q (the junk fetch consumed the slot)", code)
	}
	waitStatus(t, sc, ec, http.StatusOK)
}

func TestLoopbackFixedPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fixed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	uri := fmt.Sprintf("http://127.0.0.1:%d/cb", fixed)
	l, err := StartLoopbackRedirect(uri)
	if err != nil {
		t.Fatal(err)
	}
	if l.RedirectURI() != uri {
		t.Fatalf("a fixed port must be kept verbatim: %s vs %s", l.RedirectURI(), uri)
	}
}

func TestLoopbackIPv6(t *testing.T) {
	l, err := StartLoopbackRedirect("http://[::1]:0/cb")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(l.RedirectURI(), "http://[::1]:") {
		t.Fatalf("the IPv6 loopback must bind: %s", l.RedirectURI())
	}
}

func TestLoopbackRejectsNonLoopbackHost(t *testing.T) {
	if _, err := StartLoopbackRedirect("https://example.com/cb"); err == nil {
		t.Fatal("a non-loopback redirect host must be rejected")
	}
	if _, err := StartLoopbackRedirect("http://0.0.0.0/cb"); err == nil {
		t.Fatal("0.0.0.0 is not a loopback redirect host")
	}
}

func TestNewState(t *testing.T) {
	s1, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	if len(s1) != 64 || s1 == s2 {
		t.Fatalf("states must be 64 hex chars and unique: %q vs %q", s1, s2)
	}
}
