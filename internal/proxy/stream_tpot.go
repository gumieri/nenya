package proxy

import (
	"sync"
	"time"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
)

// streamDecodeClock carries the first-effective-output instant from the TTFT
// hook to the TPOT flush at stream end (NENYA-492). One PER STREAMING ATTEMPT
// (allocated in the attempt loop, review r1): the clock marks at the first
// effective output and is taken once at a clean stream end; a continuation
// attempt (zero dispatch instant) never marks, so a cut-then-continued stream
// records nothing and decode time never spans a re-dispatch gap or
// attributes to the wrong target.
type streamDecodeClock struct {
	mu      sync.Mutex
	started bool
	firstAt time.Time
	tpot    time.Duration
	valid   bool
}

func newStreamDecodeClock() *streamDecodeClock {
	return &streamDecodeClock{}
}

// mark records the first-effective-output instant (idempotent: the first
// mark wins, later frames never re-arm the window).
func (c *streamDecodeClock) mark() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return
	}
	c.started = true
	c.firstAt = time.Now()
}

// observe refreshes the decode-time-per-output-token estimate with the
// accumulated completion count from a usage chunk (NENYA-492): the LAST
// observation before the flush wins, so multi-chunk usage reporters
// (Anthropic message_delta) converge instead of double-counting. Needs at
// least two tokens for a per-token division; fewer → no observation (no
// fabrication).
func (c *streamDecodeClock) observe(completion int) {
	if c == nil || completion < 2 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		return
	}
	c.tpot = time.Since(c.firstAt) / time.Duration(completion-1)
	c.valid = true
}

// take reads and invalidates the pending observation (the flush is
// single-shot; a second call reports nothing).
func (c *streamDecodeClock) take() (time.Duration, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid {
		return 0, false
	}
	c.valid = false
	return c.tpot, true
}

// flushStreamTPOT records the decode-time-per-output-token observation
// (NENYA-492) for a COMPLETED attempt — continuation re-dispatches (the
// isStreamCut paths), transport-error/client-disconnect aborts, and
// buffered requests are not measured, mirroring the TTFT rules. A stream
// that reported no usage observes nothing: no estimates are fabricated.
func flushStreamTPOT(gw *gateway.NenyaGateway, clock *streamDecodeClock, target routing.UpstreamTarget, agentName string) {
	if gw == nil {
		return
	}
	d, ok := clock.take()
	if !ok {
		return
	}
	if gw.LatencyTracker != nil {
		gw.LatencyTracker.RecordTPOT(target.Model, target.Provider, d)
	}
	gw.Metrics.RecordTPOT(target.Model, agentName, target.Provider, d)
	if gw.Logger != nil {
		gw.Logger.Debug("recorded decode time per output token",
			"model", target.Model, "provider", target.Provider, "tpot_ms", d.Milliseconds())
	}
}

// flushTPOTIfCompleted flushes the TPOT observation only when this attempt
// completed cleanly — no continuation cut, no transport error (copyErr ==
// nil; a client-disconnect or upstream-error abort does not measure, review
// r1), and no error-terminal truncation: a stream that saw content but ended
// on the reader's injected gateway_error (clean EOF mid-generation with no
// finish_reason/[DONE], NENYA-484) is NOT a completed attempt either
// (review r2) — extracted so the attempt loop stays under the complexity
// gate.
func (p *Proxy) flushTPOTIfCompleted(gw *gateway.NenyaGateway, cont *streamContinuation, r *stream.SSETransformingReader, copyErr error, clock *streamDecodeClock, target routing.UpstreamTarget, agentName string) {
	if copyErr != nil || r.EndedOnErrorTerminal() || r.InjectedError() || isStreamCut(cont, r, copyErr) {
		return
	}
	flushStreamTPOT(gw, clock, target, agentName)
}
