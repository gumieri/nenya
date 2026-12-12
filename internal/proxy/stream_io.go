package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcpproxy "github.com/nenya/internal/proxy/mcp"
)

func getStreamBuffer() *[]byte {
	buf := streamingBufPool.Get().(*[]byte)
	clear(*buf)
	return buf
}

// putStreamBuffer returns a buffer to the pool after restoring its full length.
// The buffer pointer is modified to point to the full-capacity slice before pooling.
// Buffers with incorrect capacity are dropped with a Warn log to prevent pool pollution.
func putStreamBuffer(buf *[]byte) {
	if buf == nil || *buf == nil {
		return
	}
	if cap(*buf) != streamBufferSize {
		slog.Warn("dropping mis-sized buffer from pool", "expected_cap", streamBufferSize, "actual_cap", cap(*buf))
		return
	}
	*buf = (*buf)[:cap(*buf)]
	streamingBufPool.Put(buf)
}

// contentBuilder accumulates SSE content chunks for MCP auto-save.
type contentBuilder struct {
	buf strings.Builder
}

func newContentBuilder() *contentBuilder {
	return &contentBuilder{}
}

func (b *contentBuilder) addContent(s string) {
	b.buf.WriteString(s)
}

func (b *contentBuilder) build() string {
	return b.buf.String()
}

type readResult struct {
	data       []byte
	err        error
	poolBufPtr *[]byte // pool buffer to return after data is fully consumed
}

// stallReader wraps an io.Reader and detects stalls where no data is received
// within the configured timeout. It runs a background goroutine to read from
// the underlying source and signals stall detection via a channel. The stallReader
// supports thinking-aware timeout extension: when SetThinkingActive(true) is called
// (by the SSETransformingReader detecting reasoning content), the stall timeout
// automatically extends to thinkingTimeout instead of the base timeout.
type stallReader struct {
	mu              sync.Mutex
	timer           *time.Timer
	timeout         time.Duration
	thinkingTimeout time.Duration
	thinkingActive  atomic.Bool
	stalled         bool
	stallCh         chan struct{}
	closeOnce       sync.Once
	srcOnce         sync.Once
	srcCloser       io.Closer
	srcErr          error
	ch              chan readResult
	// ctx is the request-scoped context the reader was built with. Read
	// watches its Done so a blocked consumer wakes immediately on client
	// disconnect instead of parking until the stall deadline.
	ctx       context.Context
	remainBuf []byte
	remainPos int
	// pendingErr retains a terminal read error (EOF or transport failure) seen
	// by the background reader so it is returned only after buffered bytes have
	// been drained, never deadlocking or dropping the stream tail.
	pendingErr error
	// keepaliveC ticks at the client-keepalive interval when the client-
	// facing SSE keepalive is enabled (SetKeepaliveInterval): Read returns
	// the keepalive frame AS READ DATA per tick (never a sentinel), so the
	// frame flows to the client between upstream bytes; a tick longer than
	// the caller buffer stashes its tail in remainBuf. The ticker goroutine
	// terminates on keepaliveStop (Stop/Close/DrainBuffered) or
	// request-context cancellation.
	keepaliveC        <-chan time.Time
	keepaliveStop     chan struct{}
	keepaliveStopOnce sync.Once
	keepaliveOnce     sync.Once
	// keepaliveOn gates the tick→frame conversion: armed by
	// SetKeepaliveInterval, cleared at the first effective output
	// (DisableKeepalive, wired to the transforming reader's
	// first-effective-output signal) — emission stops at the first token.
	keepaliveOn atomic.Bool
}

// activeTimeout returns the appropriate timeout based on the current thinking state.
// Uses atomic read, safe to call without holding sr.mu.
func (sr *stallReader) activeTimeout() time.Duration {
	if sr.thinkingActive.Load() {
		return sr.thinkingTimeout
	}
	return sr.timeout
}

// SetThinkingActive atomically transitions the thinking state and resets the
// stall timer with the appropriate timeout. This method is thread-safe and can be
// called concurrently with Read(). If the state changes, the timer is reset to
// extend or contract the stall window based on the new state. When
// thinkingTimeout is 0 (disabled), this method is a no-op to avoid Reset(0)
// which fires immediately.
func (sr *stallReader) SetThinkingActive(active bool) {
	if sr.thinkingTimeout <= 0 {
		return
	}
	sr.mu.Lock()
	was := sr.thinkingActive.Swap(active)
	if was != active && !sr.stalled {
		sr.timer.Reset(sr.activeTimeout())
	}
	sr.mu.Unlock()
}

// SetKeepaliveInterval enables the client-facing SSE keepalive tick
// (issue 9ded4c57): once per interval, Read returns the keepalive frame AS
// READ DATA (never a sentinel — the frame flows through the transforming
// reader's scanner as an ordinary SSE comment). Idempotent and no-op for
// d <= 0 (the knob is off). The ticker goroutine terminates on
// keepaliveStop (Close/DrainBuffered) or request-context cancellation.
func (sr *stallReader) SetKeepaliveInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	sr.keepaliveOnce.Do(func() {
		sr.keepaliveOn.Store(true)
		stop := make(chan struct{})
		ticker := time.NewTicker(d)
		sr.keepaliveStop = stop
		sr.keepaliveC = ticker.C
		go func() {
			select {
			case <-stop:
			case <-sr.ctx.Done():
			}
			ticker.Stop()
		}()
	})
}

// DisableKeepalive stops the tick→frame conversion (the first effective
// output passed — the keepalive's "before first token" scope); later ticks
// fall back into Read's select and wait for real events. One-way by
// contract: emission is never re-armed mid-stream (review round 1).
func (sr *stallReader) DisableKeepalive() {
	sr.keepaliveOn.Store(false)
}

// stopKeepalive tears the keepalive ticker down; idempotent and safe before
// SetKeepaliveInterval (nil stop channel).
func (sr *stallReader) stopKeepalive() {
	sr.keepaliveStopOnce.Do(func() {
		if sr.keepaliveStop != nil {
			close(sr.keepaliveStop)
		}
	})
}

// newStallReader creates a stallReader that reads from src with the given
// base timeout and extended timeout for thinking phases. The context is used
// to cancel the background read goroutine on shutdown.
func newStallReader(ctx context.Context, src io.Reader, timeout, thinkingTimeout time.Duration) *stallReader {
	sr := &stallReader{
		timeout:         timeout,
		thinkingTimeout: thinkingTimeout,
		stallCh:         make(chan struct{}),
		ch:              make(chan readResult, 1),
		ctx:             ctx,
	}
	sr.timer = time.AfterFunc(sr.activeTimeout(), func() {
		sr.mu.Lock()
		sr.stalled = true
		sr.mu.Unlock()
		sr.closeOnce.Do(func() { close(sr.stallCh) })
	})
	if closer, ok := src.(io.Closer); ok {
		sr.srcCloser = closer
	}
	go sr.readLoop(ctx, src)
	return sr
}

// Close releases the upstream stream source. Idempotent and safe to call
// concurrently with Read; the background read goroutine observes the closed
// source and terminates on its next read. The stall signal is also fired so a
// Read blocked waiting on data wakes promptly. The srcCloser.Close() error is
// returned (first call wins).
func (sr *stallReader) Close() error {
	sr.stopKeepalive()
	sr.srcOnce.Do(func() {
		if sr.srcCloser != nil {
			sr.srcErr = sr.srcCloser.Close()
		}
	})
	sr.mu.Lock()
	if !sr.stalled {
		sr.stalled = true
	}
	sr.mu.Unlock()
	sr.closeOnce.Do(func() { close(sr.stallCh) })
	return sr.srcErr
}

// DrainBuffered releases pooled resources when a stream is abandoned
// (failover/abort) so neither a queued read-ahead result nor an unread tail is
// held until the request context cancels. Also drops any buffered remainder so
// its backing slice is eligible for collection.
//
// The abort paths close the upstream source before calling this, so the
// background reader's in-flight read is unblocked and its terminal result is
// imminent; a short bounded receive after the non-blocking sweep catches it and
// returns its pooled buffer instead of stranding it.
func (sr *stallReader) DrainBuffered() {
	sr.stopKeepalive()
	sr.mu.Lock()
	sr.remainBuf = nil
	sr.remainPos = 0
	sr.mu.Unlock()
	release := func(rr readResult) {
		if rr.poolBufPtr != nil {
			putStreamBuffer(rr.poolBufPtr)
		}
	}
	for {
		select {
		case rr := <-sr.ch:
			release(rr)
		default:
			goto swept
		}
	}
swept:
	t := time.NewTimer(50 * time.Millisecond)
	defer t.Stop()
	select {
	case rr := <-sr.ch:
		release(rr)
	case <-t.C:
	}
}

func (sr *stallReader) readLoop(ctx context.Context, src io.Reader) {
	var poolBufPtr *[]byte
	for {
		if poolBufPtr == nil {
			poolBufPtr = getStreamBuffer()
		}
		n, err := src.Read((*poolBufPtr)[:])
		var data []byte
		if n > 0 {
			*poolBufPtr = (*poolBufPtr)[:n]
			data = *poolBufPtr
		}
		select {
		case sr.ch <- readResult{data: data, err: err, poolBufPtr: poolBufPtr}:
		case <-ctx.Done():
			if poolBufPtr != nil {
				putStreamBuffer(poolBufPtr)
			}
			return
		}
		if err != nil {
			return
		}
		poolBufPtr = nil
	}
}

// Read reads data from the upstream source, buffering any excess bytes from a
// single readResult that do not fit in the caller's buffer. Buffered bytes are
// returned on subsequent Read calls before reading from the channel again.
//
// A terminal error delivered by the background reader (e.g. io.EOF) is retained
// and returned only after every buffered byte has been served, so a caller that
// consumes data and its terminating error from the same upstream read never
// loses the tail or deadlocks waiting for a second channel message.
func (sr *stallReader) Read(p []byte) (int, error) {
	sr.mu.Lock()
	if sr.stalled {
		sr.mu.Unlock()
		return 0, errStreamStalled
	}

	if sr.remainPos < len(sr.remainBuf) {
		n := copy(p, sr.remainBuf[sr.remainPos:])
		sr.remainPos += n
		if sr.remainPos >= len(sr.remainBuf) {
			sr.remainBuf = nil
			sr.remainPos = 0
		}
		// Serving a buffered tail is still stream activity; keep the idle
		// deadline coherent so a slow consumer trickling out a large remainder
		// is not spuriously classified as a stalled upstream.
		if !sr.stalled {
			sr.timer.Reset(sr.activeTimeout())
		}
		sr.mu.Unlock()
		return n, nil
	}

	if sr.pendingErr != nil {
		err := sr.pendingErr
		sr.mu.Unlock()
		return 0, err
	}
	sr.mu.Unlock()

	for {
		select {
		case <-sr.stallCh:
			return 0, errStreamStalled
		case <-sr.keepaliveC:
			// nil channel when the keepalive is disabled: this case never
			// fires (receive-from-nil blocks forever, so the select ignores
			// it — the idiomatic off-path). When enabled, the tick returns
			// the SSE comment frame AS DATA — progress-guaranteed,
			// scanner-safe (see keepaliveFrame), never a sentinel the
			// layers above could misinterpret. A disabled tick (first
			// effective output already passed) falls back into the select
			// and keeps waiting for real events. The tick does NOT reset
			// the stall timer: that clock keeps bounding upstream silence.
			sr.mu.Lock()
			if sr.stalled {
				// Teardown won the race against this buffered tick: report
				// the stall instead of one last frame (review round 1,
				// finding 10).
				sr.mu.Unlock()
				return 0, errStreamStalled
			}
			if sr.keepaliveOn.Load() {
				n := copy(p, keepaliveFrame)
				if n < len(keepaliveFrame) {
					// Caller buffer smaller than the frame: stash the tail
					// like serveResult — a truncated, unterminated comment
					// must never reach the wire (review round 1, finding 3).
					sr.remainBuf = []byte(keepaliveFrame[n:])
					sr.remainPos = 0
				}
				sr.mu.Unlock()
				return n, nil
			}
			sr.mu.Unlock()
			continue
		case <-sr.ctx.Done():
			// Request teardown (client disconnect, server shutdown) must
			// interrupt a blocked read immediately: leaving it parked lets
			// upstream inference (and billing) run on for a dead client.
			return 0, sr.ctx.Err()
		case rr := <-sr.ch:
			return sr.serveResult(p, rr)
		}
	}
}

// serveResult relays a readResult produced by the background reader, retaining
// a terminal error in pendingErr and re-buffering any head bytes that do not
// fit the caller's buffer. Shared tail state is updated under sr.mu so a
// concurrent DrainBuffered/DrainPending never observes a half-updated
// remainBuf.
func (sr *stallReader) serveResult(p []byte, rr readResult) (int, error) {
	if rr.poolBufPtr != nil {
		defer putStreamBuffer(rr.poolBufPtr)
	}
	sr.mu.Lock()
	stalled := sr.stalled
	if rr.err != nil {
		sr.pendingErr = rr.err
	}
	if !stalled && len(rr.data) > 0 {
		sr.timer.Reset(sr.activeTimeout())
	}
	if stalled {
		sr.mu.Unlock()
		return 0, errStreamStalled
	}
	n := copy(p, rr.data)
	remaining := len(rr.data) - n
	if remaining < 0 {
		remaining = 0
	}
	buffered := remaining > 0
	if buffered {
		sr.remainBuf = make([]byte, remaining)
		copy(sr.remainBuf, rr.data[n:])
		sr.remainPos = 0
	}
	sr.mu.Unlock()
	if buffered {
		// Tail buffered: serve it before reporting the terminal error.
		return n, nil
	}
	// Whole result fits the caller's buffer: report data and its terminal
	// error together (standard Read contract), with pendingErr as a backup
	// for callers that already consumed the stream head.
	return n, rr.err
}

// Stop stops the stall reader timer and marks the reader as stalled.
// Safe to call multiple times. The closeOnce.Do pattern ensures the channel
// is closed exactly once even when Stop races with the timer callback.
func (sr *stallReader) Stop() {
	// The normal completion path (handleStreamDone → DrainPending → Stop)
	// never reaches Close: tear the keepalive ticker down here too so it
	// does not outlive the response (review round 1, finding 4).
	sr.stopKeepalive()
	sr.mu.Lock()
	sr.timer.Stop()
	if !sr.stalled {
		sr.stalled = true
		sr.mu.Unlock()
		sr.closeOnce.Do(func() { close(sr.stallCh) })
	} else {
		sr.mu.Unlock()
	}
}

// DrainPending reads any remaining buffered data from the reader with the given timeout.
// Returns the number of bytes drained (including remainBuf and drained channel messages) and any error.
//
// DrainPending fully retires the reader: the stall timer is stopped
// (AUD-48 / NENYA-231) and the stall channel closed. Pre-fix only Stop()
// stopped the timer, so a caller that only drained (the continuation path's
// finishStreamAttempt) left it armed for up to a full stall timeout after
// the response finished — the armed callback pins the reader, and a late
// read-loop delivery re-arms it (stalled was never set, so serveResult
// happily Reset the timer). Callers that Stop first are unaffected: Stop is
// idempotent.
func (sr *stallReader) DrainPending(timeout time.Duration) (int, error) {
	sr.Stop()

	total := 0
	sr.mu.Lock()
	if sr.remainPos < len(sr.remainBuf) {
		total += len(sr.remainBuf) - sr.remainPos
		sr.remainBuf = nil
		sr.remainPos = 0
	}
	sr.mu.Unlock()

	// Block on first message (or timeout)
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case rr := <-sr.ch:
		if rr.poolBufPtr != nil {
			putStreamBuffer(rr.poolBufPtr)
		}
		total += len(rr.data)
		// Drain remaining messages without blocking to prevent pool buffer leaks
		for {
			select {
			case pending := <-sr.ch:
				if pending.poolBufPtr != nil {
					putStreamBuffer(pending.poolBufPtr)
				}
				total += len(pending.data)
			default:
				// No more pending messages
				return total, rr.err
			}
		}
	case <-t.C:
		return total, fmt.Errorf("stall reader drain timeout: drained %d bytes", total)
	}
}

var errStreamStalled = errors.New("stream stalled: no data received within idle timeout")

var (
	errClientWriteSide  = errors.New("client write")
	errUpstreamReadSide = errors.New("upstream read")
)

// errClientStalled marks a client write that failed on the NENYA-155 per-write
// deadline: the peer stopped reading. It wraps errClientWriteSide, so every
// existing client-side classification (no provider charge, upstream cancel)
// applies unchanged.
var errClientStalled = fmt.Errorf("%w: write deadline exceeded (client_stalled)", errClientWriteSide)

func isClientWriteError(err error) bool {
	return errors.Is(err, errClientWriteSide)
}

// isClientStalled reports whether a client-side write failure was the NENYA-155
// per-write deadline (a stuck reader) rather than an abrupt disconnect.
func isClientStalled(err error) bool {
	return errors.Is(err, errClientStalled)
}

// ArmClientWriteDeadline re-arms the per-write client-stall deadline
// (NENYA-155). Delegates to the moved implementation used by both the chat
// streaming path and the MCP subsystem.
func ArmClientWriteDeadline(w http.ResponseWriter, timeout time.Duration) {
	mcpproxy.ArmClientWriteDeadline(w, timeout)
}

// isWriteTimeout reports whether an error is a deadline/timeout from a write.
func isWriteTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// prefixedReadCloser wraps an io.Reader with a prefix buffer that is
// returned before delegating to the underlying reader. Used to prepend
// already-read bytes to a stream body.
type prefixedReadCloser struct {
	prefix []byte
	pos    int
	reader io.ReadCloser
}

func (p *prefixedReadCloser) Read(buf []byte) (int, error) {
	if p.pos < len(p.prefix) {
		n := copy(buf, p.prefix[p.pos:])
		p.pos += n
		return n, nil
	}
	return p.reader.Read(buf)
}

func (p *prefixedReadCloser) Close() error {
	return p.reader.Close()
}

// sseTeeWriter copies SSE output to a buffer while forwarding to the client,
// up to a configurable maximum to bound memory usage.
type sseTeeWriter struct {
	dst      io.Writer
	buf      *bytes.Buffer
	maxBytes int64
	exceeded bool
}

func (t *sseTeeWriter) Write(p []byte) (int, error) {
	if !t.exceeded {
		if t.maxBytes > 0 && int64(t.buf.Len()+len(p)) > t.maxBytes {
			t.exceeded = true
		} else {
			t.buf.Write(p)
		}
	}
	return t.dst.Write(p)
}

// copyStream copies data from src to dst using the provided buffer, respecting context cancellation.
// Returns the number of bytes copied and any error encountered. A reader
// keepaliveFrame is the client-facing SSE keepalive: an SSE comment line,
// which every parser ignores (no chunk semantics, no content). The stall
// reader's tick INJECTS it AS READ DATA (never a sentinel — the round-1
// leak: a sentinel through the transforming reader's scanner terminalized
// it and hot-spun copyStream into an unbounded ResponseRecorder, the
// deterministic proxy.test OOM of 2026-12-12): the bytes flow through the
// scanner as an ordinary comment line — the transformer already classifies
// keepalive comments and passes them verbatim (transformSSEData →
// notifySSEObserver "keepalive") — so the scanner never sees a non-data
// source error and the (0, nil) no-progress contract is never tested. A
// string constant: immutable, shared across requests without a mutable
// []byte (review round 1, finding 11).
const keepaliveFrame = ": keepalive\n\n"

// copyStream copies data from src to dst using the provided buffer,
// respecting context cancellation. Returns the number of bytes copied and
// any error encountered. A reader violating the io.Reader contract with
// repeated (0, nil) reads is cut off after maxConsecutiveZeroReads
// iterations (NENYA-332: the loop previously busy-spun on such a reader,
// bounded only by ctx cancellation).
func copyStream(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	if len(buf) == 0 {
		buf = make([]byte, streamBufferSize)
	}
	var written int64
	zeroReads := 0
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			zeroReads = 0
			var werr error
			written, werr = writeStreamChunk(ctx, dst, buf[:nr], written)
			if werr != nil {
				return written, werr
			}
		} else if rerr == nil {
			zeroReads++
			if zeroReads > maxConsecutiveZeroReads {
				// An internal invariant violation (a reader in OUR stack
				// returning (0, nil) forever) — NOT a provider fault: the
				// sentinel skips the provider cooldown/breaker charge in
				// recordStreamResult (NENYA-332 review: false failover
				// signal otherwise).
				return written, fmt.Errorf("%w: reader returned (0, nil) %d times",
					errReaderNoProgress, maxConsecutiveZeroReads)
			}
		}
		if rerr != nil {
			return written, classifyStreamReadErr(rerr)
		}
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
	}
}

// maxConsecutiveZeroReads bounds the (0, nil) busy-spin window: a well-fed
// SSE stream never hits it, a contract-violating reader terminates instead
// of spinning until ctx cancellation.
const maxConsecutiveZeroReads = 1024

// errReaderNoProgress marks the copyStream zero-read exhaustion: an internal
// reader-stack invariant violation, not a provider fault — recordStreamResult
// skips the provider cooldown/breaker charge for it (NENYA-332 review).
var errReaderNoProgress = errors.New("reader made no progress")

// writeStreamChunk writes a single read chunk to dst, folding client-side write
// failures into the client-side error sentinel and tracking progress.
func writeStreamChunk(ctx context.Context, dst io.Writer, chunk []byte, written int64) (int64, error) {
	nw, werr := dst.Write(chunk)
	if werr != nil {
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
		if isWriteTimeout(werr) {
			return written, fmt.Errorf("%w: %w", errClientStalled, werr)
		}
		return written, fmt.Errorf("%w: %w", errClientWriteSide, werr)
	}
	if len(chunk) != nw {
		// A short write from a client-facing writer is a client-side fault,
		// not a provider one — keep it out of the breaker.
		return written, fmt.Errorf("%w: %w", errClientWriteSide, io.ErrShortWrite)
	}
	return written + int64(nw), nil
}

// classifyStreamReadErr maps an upstream stream read error to its sentinel,
// translating io.EOF into a clean (nil) termination and preserving context
// cancellation as-is.
//
// The original error is preserved alongside the sentinel (multi-error
// wrapping) so callers can still classify the specific cause: handleStreamDone
// distinguishes an idle stall (errStreamStalled) from a content-policy block
// (stream.ErrExfilBlocked/ErrCanaryDetected/ErrStreamBlocked) by errors.Is, and
// those blocks must terminate the exchange instead of failing over onto bytes
// already written to the client.
func classifyStreamReadErr(rerr error) error {
	if rerr == io.EOF {
		return nil
	}
	if errors.Is(rerr, context.Canceled) || errors.Is(rerr, context.DeadlineExceeded) {
		return rerr
	}
	return fmt.Errorf("%w: %w", errUpstreamReadSide, rerr)
}
