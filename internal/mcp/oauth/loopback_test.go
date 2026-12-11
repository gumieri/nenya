package oauth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLoopbackFlow(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/callback")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(l.RedirectURI(), "http://127.0.0.1:") {
		t.Fatalf("the ephemeral port must resolve into the redirect URI: %s", l.RedirectURI())
	}
	state, err := NewState()
	if err != nil {
		t.Fatal(err)
	}
	// A no-proxy client: a sandbox HTTP_PROXY would otherwise swallow
	// the loopback hop.
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	go func() {
		req, _ := http.NewRequest(http.MethodGet, l.RedirectURI()+"?code=the-code&state="+state, nil)
		resp, derr := client.Do(req)
		if derr != nil {
			t.Logf("browser-hop client error: %v", derr)
		}
		if derr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	code, err := l.AwaitCode(context.Background(), state, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if code != "the-code" {
		t.Fatalf("code = %q", code)
	}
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
	go func() {
		resp, derr := http.Get(l.RedirectURI() + "?code=c&state=evil")
		if derr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	if _, err := l.AwaitCode(context.Background(), "expected", 5*time.Second); err == nil || !strings.Contains(err.Error(), "state") {
		t.Fatalf("a mismatched state must fail (possible CSRF), err = %v", err)
	}
}

func TestLoopbackServerError(t *testing.T) {
	l, err := StartLoopbackRedirect("http://127.0.0.1:0/cb")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		resp, derr := http.Get(l.RedirectURI() + "?error=access_denied&error_description=nope")
		if derr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	if _, err := l.AwaitCode(context.Background(), "expected", 5*time.Second); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("an authorization-server error must surface, err = %v", err)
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
