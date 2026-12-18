package stream

import (
	"context"
	"errors"
	"io"
	"testing"
)

// errInjectedLiveness is the recorded Dec-12 OOM repro shape (NENYA-442):
// a reader-injected "liveness" signal delivered as a sentinel error —
// the root cause fed exactly this through the Scanner into r.err, every
// Read returned non-blocking, and the copy loop spun the client buffer
// to ~10.9 GB.
var errInjectedLiveness = errors.New("injected liveness sentinel")

// livenessSource delivers one valid SSE frame fully (looping over its
// buffer so the frame never truncates regardless of the funnel's read
// size), then returns the sentinel forever — a source that keeps
// "signaling" after its sentinel, the pathological shape the rule must
// survive.
type livenessSource struct {
	data string
	done bool
}

func (s *livenessSource) Read(p []byte) (int, error) {
	if s.done {
		return 0, errInjectedLiveness
	}
	if len(s.data) == 0 {
		s.done = true
		return 0, errInjectedLiveness
	}
	n := copy(p, s.data)
	s.data = s.data[n:]
	return n, nil
}

// spinDetector wraps a Reader and records runs of consecutive
// non-progress reads ((0, nil)) — the OOM spin signature. A well-behaved
// reader delivers data, delivers buffered bytes, or returns a terminal
// error; it never spins non-blocking.
type spinDetector struct {
	r         io.Reader
	consec    int
	maxConsec int
	total     int
}

func (d *spinDetector) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	if n == 0 && err == nil {
		d.consec++
		if d.consec > d.maxConsec {
			d.maxConsec = d.consec
		}
	} else {
		d.consec = 0
	}
	d.total++
	return n, err
}

// TestReaderInjectedSentinelTerminates pins the NENYA-442 liveness
// invariant: a reader-injected signal delivered as a sentinel error must
// surface as a TERMINAL error return with bounded consumption — the
// copy loop terminates with the injected sentinel, never spins. The
// rule it guards: reader-injected liveness is DATA, never a sentinel
// error — any future liveness mechanism must surface through the buffer
// as bytes, never through the error channel as a signal. The current
// funnel (scanner error -> r.err -> finishWithError's (0, err)) already
// satisfies this; the pin is behavior-preservation against a regression
// to the non-blocking spin shape.
func TestReaderInjectedSentinelTerminates(t *testing.T) {
	reader := NewSSETransformingReader(&livenessSource{
		data: "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n",
	}, nil, context.Background())
	detector := &spinDetector{r: reader}

	// Bounded consumption: a regression to the unbounded spin hangs
	// io.Copy (the CI -timeout converts it into a failure); the
	// counters bound the still-returning wrong shapes — bounded
	// non-blocking runs and read amplification.
	n, err := io.Copy(io.Discard, detector)
	if !errors.Is(err, errInjectedLiveness) {
		t.Fatalf("copy err = %v, want the injected sentinel (n=%d)", err, n)
	}
	if detector.maxConsec > 2 {
		t.Fatalf("non-blocking spin detected: %d consecutive (0,nil) reads (the OOM signature)", detector.maxConsec)
	}
	if detector.total > 1000 {
		t.Fatalf("unbounded consumption: %d reads for a 2-read source", detector.total)
	}

	// Post-terminal reads stay terminal: never a non-blocking (0, nil).
	for i := 0; i < 50; i++ {
		b := make([]byte, 64)
		m, rerr := reader.Read(b)
		if rerr == nil && m == 0 {
			t.Fatalf("post-terminal read %d returned non-blocking (0,nil)", i)
		}
	}
}
