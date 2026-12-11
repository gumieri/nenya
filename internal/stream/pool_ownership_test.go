package stream

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// TestPoolPostTerminalReadNeverServesRecycledBytes pins the pooled-buffer
// ownership invariant (508f0d09): once the terminal funnel
// (finishWithError) releases the retained line-copy buffer, the served
// slice r.buffer — which ALIASES that pooled array — must die with it.
// A post-terminal Read serves whatever r.buffer still aliases: if the
// buffer was returned to the process-wide pool, those bytes may already
// be recycled into another stream's line — silent cross-stream
// corruption, the exact close-vs-read hazard this audit exists for.
func TestPoolPostTerminalReadNeverServesRecycledBytes(t *testing.T) {
	r := NewSSETransformingReader(strings.NewReader("data: {\"partial line}\n\n"), nil, context.Background())
	// Serve part of the transformed line: r.buffer aliases the pooled
	// line-copy array with bytes outstanding.
	if _, err := r.Read(make([]byte, 8)); err != nil {
		t.Fatalf("pre-terminal read: %v", err)
	}
	if r.pos >= len(r.buffer) {
		t.Fatal("fixture: the reader is not mid-line (the pin needs outstanding alias bytes)")
	}

	// The terminal fires mid-line (the funnel the inner scan paths reach
	// after setting r.err — the real callers all do): the retained
	// buffer is released and the terminal error is stored, so every
	// later read short-circuits into the funnel.
	termErr := errors.New("terminal")
	r.err = termErr
	n, err := r.finishWithError(termErr)
	if n != 0 || !errors.Is(err, termErr) {
		t.Fatalf("terminal read = (%d, %v), want (0, terminal)", n, err)
	}

	// A post-terminal read must NOT serve pooled bytes: fill the target
	// with a sentinel — any write proves the recycled-array alias was
	// followed.
	p := bytes.Repeat([]byte{0xEE}, 64)
	n, err = r.Read(p)
	if n != 0 {
		t.Fatalf("post-terminal read served %d bytes from the released buffer (use-after-release): %q", n, p[:n])
	}
	if !errors.Is(err, termErr) {
		t.Fatalf("post-terminal read error = %v, want the terminal error", err)
	}
	for _, b := range p {
		if b != 0xEE {
			t.Fatal("the sentinel target was written by a recycled-buffer read")
		}
	}
	// And the pool must not hand the released buffer's contents to the
	// next taker as live line data: GetLineCopyBuffer resets len to 0 —
	// verified by taking one and checking it is empty.
	buf := GetLineCopyBuffer()
	if len(*buf) != 0 {
		t.Fatalf("a pooled line buffer came back non-empty: %d bytes", len(*buf))
	}
	PutLineCopyBuffer(buf)
}

// TestPoolMidLineResetPreservesBuffer pins the ResetCounters guard: a
// mid-line buffer (bytes outstanding) is NOT released to the pool — a
// counter reset must not recycle a buffer the served slice still
// aliases. The subsequent reads must serve the ORIGINAL content.
func TestPoolMidLineResetPreservesBuffer(t *testing.T) {
	r := NewSSETransformingReader(strings.NewReader("data: {\"line one}\n\ndata: {\"line two with padding padpadpadpadpadpadpadpadpadpadpadpadpadpad}\n\n"), nil, context.Background())
	// Consume the first line fully; the second line is mid-serving.
	first := make([]byte, 0, 256)
	p := make([]byte, 32)
	for {
		n, err := r.Read(p)
		first = append(first, p[:n]...)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if bytes.Contains(first, []byte("line two")) {
			break
		}
		if len(first) > 512 {
			t.Fatal("fixture: never reached the second line")
		}
	}
	if r.pos >= len(r.buffer) {
		t.Fatal("fixture: the reader is not mid-line")
	}
	snapshot := append([]byte{}, r.buffer[r.pos:]...)

	r.ResetCounters()

	// The aliased bytes must be untouched and still served verbatim.
	if !bytes.Equal(r.buffer[r.pos:], snapshot) {
		t.Fatal("a counter reset recycled the mid-line buffer (the served slice aliases it)")
	}
	got, err := r.Read(p)
	if err != nil {
		t.Fatalf("post-reset read: %v", err)
	}
	if got > 0 && !bytes.Contains(snapshot, p[:got]) {
		t.Fatalf("post-reset read served non-original bytes: %q", p[:got])
	}
}
