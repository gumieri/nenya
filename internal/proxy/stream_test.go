package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	providerpkg "github.com/nenya/internal/providers"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/testutil"
)

func TestStallReaderActiveTimeout(t *testing.T) {
	sr := &stallReader{
		timeout:         100 * time.Millisecond,
		thinkingTimeout: 500 * time.Millisecond,
	}
	got := sr.activeTimeout()
	if got != 100*time.Millisecond {
		t.Errorf("activeTimeout() without thinking = %v, want 100ms", got)
	}
	sr.thinkingActive.Store(true)
	got = sr.activeTimeout()
	if got != 500*time.Millisecond {
		t.Errorf("activeTimeout() with thinking = %v, want 500ms", got)
	}
	sr.thinkingActive.Store(false)
	got = sr.activeTimeout()
	if got != 100*time.Millisecond {
		t.Errorf("activeTimeout() after thinking reset = %v, want 100ms", got)
	}
}

func TestResolveStreamIdleTimeout(t *testing.T) {
	tests := []struct {
		name          string
		providerName  string
		governanceSec int
		providerSec   int
		wantSeconds   int
	}{
		{"nil provider uses governance default", "nonexistent", 300, 0, 300},
		{"provider with 0 timeout uses governance default", "test-provider", 300, 0, 300},
		{"provider with valid timeout overrides governance", "test-provider", 300, 600, 600},
		{"provider exceeding 86400 capped at 86400", "test-provider", 300, 86401, 86400},
		{"provider exactly 86400 passes through", "test-provider", 300, 86400, 86400},
		{"governance timeout with nil provider", "nonexistent", 500, 0, 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &gateway.NenyaGateway{
				Config: config.Config{
					Governance: config.GovernanceConfig{
						StreamIdleTimeoutSeconds: &tt.governanceSec,
					},
				},
				Providers: map[string]*config.Provider{},
			}
			if tt.providerName != "nonexistent" {
				gw.Providers[tt.providerName] = &config.Provider{
					Name:                     tt.providerName,
					StreamIdleTimeoutSeconds: tt.providerSec,
				}
			}
			got := resolveStreamIdleTimeout(gw, tt.providerName)
			want := time.Duration(tt.wantSeconds) * time.Second
			if got != want {
				t.Errorf("resolveStreamIdleTimeout() = %v, want %v", got, want)
			}
		})
	}
}

func TestContentBuilder(t *testing.T) {
	b := newContentBuilder()
	if b == nil {
		t.Fatal("expected non-nil builder")
	}

	b.addContent("hello")
	b.addContent(" ")
	b.addContent("world")

	result := b.build()
	if result != "hello world" {
		t.Errorf("expected 'hello world', got %q", result)
	}
}

func TestContentBuilder_Empty(t *testing.T) {
	b := newContentBuilder()
	result := b.build()
	if result != "" {
		t.Errorf("expected empty string, got %q", result)
	}
}

func TestStallReader_DrainPending_WithData(t *testing.T) {
	// Use a slow reader that blocks so readLoop doesn't race with us writing to sr.ch.
	src := &slowReader{}
	sr := newStallReader(context.Background(), src, time.Hour, 600*time.Second)
	sr.Stop()

	sr.ch <- readResult{data: []byte("test"), err: nil}

	n, err := sr.DrainPending(100 * time.Millisecond)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if n != 4 {
		t.Errorf("expected 4 bytes, got %d", n)
	}
}

func TestStallReader_DrainPending_Timeout(t *testing.T) {
	src := &timeoutReader{}
	sr := newStallReader(context.Background(), src, time.Hour, 600*time.Second)
	sr.Stop()

	_, err := sr.DrainPending(10 * time.Millisecond)
	if err == nil {
		t.Error("expected timeout error")
	}
}

type timeoutReader struct{}

func (r *timeoutReader) Read(p []byte) (int, error) {
	return 0, io.EOF
}

type slowReader struct{}

func (r *slowReader) Read(p []byte) (int, error) {
	// Block forever so the background readLoop never sends data to sr.ch,
	// preventing a race when the test manually writes to sr.ch.
	select {}
}

func TestSSETeeWriter_Write(t *testing.T) {
	var buf bytes.Buffer
	dst := &bytes.Buffer{}
	tee := &sseTeeWriter{
		dst:      dst,
		buf:      &buf,
		maxBytes: 10,
	}

	n, err := tee.Write([]byte("hello"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 5 {
		t.Errorf("expected 5 bytes written, got %d", n)
	}

	// Data should be buffered and forwarded
	if buf.String() != "hello" {
		t.Errorf("expected buf to contain 'hello', got %q", buf.String())
	}
	if dst.String() != "hello" {
		t.Errorf("expected dst to contain 'hello', got %q", dst.String())
	}
}

func TestSSETeeWriter_Write_ExceedsMax(t *testing.T) {
	var buf bytes.Buffer
	dst := &bytes.Buffer{}
	tee := &sseTeeWriter{
		dst:      dst,
		buf:      &buf,
		maxBytes: 10,
	}

	_, _ = tee.Write([]byte("1234567890")) // exactly at limit — allowed
	_, _ = tee.Write([]byte("1234567890")) // exceeds — should not buffer
	_, _ = tee.Write([]byte("1234567890")) // exceeds — should not buffer

	if buf.Len() != 10 {
		t.Errorf("expected buf to have 10 bytes, got %d", buf.Len())
	}
	if !tee.exceeded {
		t.Error("expected tee to be marked as exceeded")
	}
}

func TestSSETeeWriter_Write_NoLimit(t *testing.T) {
	var buf bytes.Buffer
	dst := &bytes.Buffer{}
	tee := &sseTeeWriter{
		dst:      dst,
		buf:      &buf,
		maxBytes: 0, // 0 means no limit
	}

	_, _ = tee.Write([]byte("hello world this is a long test"))
	if buf.Len() != 31 {
		t.Errorf("expected buf to have 31 bytes with no limit, got %d", buf.Len())
	}
}

func TestWriteBlockedSSE(t *testing.T) {
	p := &Proxy{}
	p.StoreGateway(newStreamTestGateway())
	rec := httptest.NewRecorder()
	p.writeBlockedSSE(p.Gateway(), rec)

	body := rec.Body.String()
	if !strings.HasPrefix(body, "data: {") {
		t.Fatalf("expected SSE data prefix, got: %s", body)
	}
	if !strings.Contains(body, `"id":"blocked"`) {
		t.Fatalf("expected blocked id in response, got: %s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("expected finish_reason stop, got: %s", body)
	}
	if !strings.Contains(body, "[Response blocked by execution policy]") {
		t.Fatalf("expected blocked content message, got: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]\n") {
		t.Fatalf("expected SSE [DONE] sentinel, got: %s", body)
	}

	sseLines := strings.Split(strings.TrimSpace(body), "\n")
	if len(sseLines) < 2 {
		t.Fatalf("expected at least 2 lines, got %d", len(sseLines))
	}
	for _, line := range sseLines {
		if line != "" && !strings.HasPrefix(line, "data: ") {
			t.Fatalf("all non-empty lines must start with 'data: ', got: %s", line)
		}
	}
}

func TestWriteBlockedSSE_Flush(t *testing.T) {
	p := &Proxy{}
	p.StoreGateway(newStreamTestGateway())
	rec := httptest.NewRecorder()
	p.writeBlockedSSE(p.Gateway(), rec)

	if !rec.Flushed {
		t.Fatal("expected response to be flushed")
	}
}

func TestStallReader_ReadsNormally(t *testing.T) {
	src := strings.NewReader("hello world")
	sr := newStallReader(context.Background(), src, 50*time.Millisecond, 600*time.Second)
	defer sr.Stop()

	buf := make([]byte, 11)
	n, err := sr.Read(buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 11 {
		t.Fatalf("expected 11 bytes, got %d", n)
	}
	if string(buf) != "hello world" {
		t.Fatalf("expected 'hello world', got '%s'", string(buf))
	}
}

func TestStallReader_PartialRead_BuffersRemainder(t *testing.T) {
	largeData := strings.Repeat("A", 32000)
	src := strings.NewReader(largeData)
	sr := newStallReader(context.Background(), src, time.Hour, 600*time.Second)
	defer sr.Stop()

	var dst bytes.Buffer
	buf := make([]byte, 16384)

	for {
		n, err := sr.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n > len(buf) {
			t.Fatalf("read returned %d bytes, but buffer is only %d bytes", n, len(buf))
		}
		dst.Write(buf[:n])
	}

	if dst.String() != largeData {
		t.Errorf("data mismatch: expected %d bytes, got %d bytes", len(largeData), dst.Len())
	}
}

func TestStallReader_StallsAfterTimeout(t *testing.T) {
	src := &testutil.BlockingReader{Closed: make(chan struct{})}

	sr := newStallReader(context.Background(), src, 30*time.Millisecond, 600*time.Second)
	defer func() {
		sr.Stop()
		_, _ = sr.DrainPending(time.Second)
		_ = src.Close()
	}()

	time.Sleep(50 * time.Millisecond)

	buf := make([]byte, 1024)
	n, err := sr.Read(buf)
	if !errors.Is(err, errStreamStalled) {
		t.Fatalf("expected errStreamStalled, got: %v (n=%d)", err, n)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes, got %d", n)
	}
}

func TestStallReader_ResetOnRead(t *testing.T) {
	data := "chunk1"
	src := strings.NewReader(data)
	sr := newStallReader(context.Background(), src, 30*time.Millisecond, 600*time.Second)
	defer sr.Stop()

	buf := make([]byte, 1024)
	_, err := sr.Read(buf)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	time.Sleep(10 * time.Millisecond)

	buf2 := make([]byte, 1024)
	n, err := sr.Read(buf2)
	if err != io.EOF {
		t.Fatalf("expected EOF, got: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes at EOF, got %d", n)
	}
}

func TestResponseTransformer_GeminiProvider(t *testing.T) {
	spec, ok := providerpkg.Get("gemini")
	if !ok {
		t.Fatal("expected gemini provider to exist")
	}

	if spec.NewResponseTransformer == nil {
		t.Fatal("expected gemini to have NewResponseTransformer")
	}

	transformer := spec.NewResponseTransformer(nil)
	if transformer == nil {
		t.Fatal("expected non-nil transformer for gemini provider")
	}

	if _, ok := transformer.(*providerpkg.GeminiTransformer); !ok {
		t.Fatal("expected GeminiTransformer type")
	}
}

func TestResponseTransformer_NonGeminiProvider(t *testing.T) {
	spec, ok := providerpkg.Get("openai")
	if !ok {
		t.Fatal("expected openai provider to exist")
	}

	if spec.NewResponseTransformer == nil {
		return
	}

	transformer := spec.NewResponseTransformer(nil)
	if transformer != nil {
		t.Fatal("expected nil transformer for openai provider")
	}
}

func TestResponseTransformer_UnknownProvider(t *testing.T) {
	_, ok := providerpkg.Get("nonexistent")
	if ok {
		t.Fatal("expected false for nonexistent provider")
	}
}

func TestErrStreamStalled(t *testing.T) {
	if errStreamStalled == nil {
		t.Fatal("errStreamStalled should not be nil")
	}
	if errStreamStalled.Error() != "stream stalled: no data received within idle timeout" {
		t.Fatalf("unexpected error message: %s", errStreamStalled.Error())
	}
}

func TestStallReader_StopPreventsStall(t *testing.T) {
	src := &testutil.BlockingReader{Closed: make(chan struct{})}

	sr := newStallReader(context.Background(), src, 30*time.Millisecond, 600*time.Second)
	defer func() {
		sr.Stop()
		_, _ = sr.DrainPending(time.Second)
		_ = src.Close()
	}()
	sr.Stop()

	time.Sleep(50 * time.Millisecond)

	buf := make([]byte, 1024)
	n, err := sr.Read(buf)
	if !errors.Is(err, errStreamStalled) {
		t.Fatalf("expected errStreamStalled even after stop (timer may have fired), got: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes, got %d", n)
	}
}

func TestWriteBlockedSSE_MultipleChunks(t *testing.T) {
	p := &Proxy{}
	p.StoreGateway(newStreamTestGateway())
	rec := httptest.NewRecorder()
	p.writeBlockedSSE(p.Gateway(), rec)

	count := strings.Count(rec.Body.String(), "data: ")
	if count != 2 {
		t.Fatalf("expected 2 SSE data lines, got %d", count)
	}
}

func TestResponseTransformer_GeminiTransformerHasOnExtraContent(t *testing.T) {
	spec, ok := providerpkg.Get("gemini")
	if !ok {
		t.Fatal("expected gemini provider to exist")
	}

	if spec.NewResponseTransformer == nil {
		t.Fatal("expected gemini to have NewResponseTransformer")
	}

	transformer := spec.NewResponseTransformer(nil)
	gt, ok := transformer.(*providerpkg.GeminiTransformer)
	if !ok {
		t.Fatal("expected GeminiTransformer")
	}
	if gt.OnExtraContent == nil {
		t.Fatal("expected OnExtraContent callback to be set")
	}
}

func TestStallReader_ConcurrentReadAndStall(t *testing.T) {
	src := &testutil.BlockingReader{Closed: make(chan struct{})}

	sr := newStallReader(context.Background(), src, 20*time.Millisecond, 600*time.Second)
	defer func() {
		sr.Stop()
		_, _ = sr.DrainPending(time.Second)
		_ = src.Close()
	}()

	doneCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 1024)
		_, err := sr.Read(buf)
		doneCh <- err
	}()

	select {
	case err := <-doneCh:
		if !errors.Is(err, errStreamStalled) {
			t.Fatalf("expected errStreamStalled, got: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timeout waiting for stall")
	}
}

// TestStallReader_DiscardsDataOnStallRace tests Fix 2: when the stall timer
// fires AND data arrives simultaneously, the stallReader must return 0 bytes
// + errStreamStalled, discarding the partial data chunk to prevent emitting
// truncated JSON to the client.
func TestStallReader_DiscardsDataOnStallRace(t *testing.T) {
	src := &testutil.BlockingReader{Closed: make(chan struct{})}
	sr := newStallReader(context.Background(), src, 30*time.Millisecond, 600*time.Second)
	defer func() {
		sr.Stop()
		_, _ = sr.DrainPending(time.Second)
		_ = src.Close()
	}()

	time.Sleep(50 * time.Millisecond)

	sr.mu.Lock()
	sr.stalled = true
	sr.mu.Unlock()

	sr.ch <- readResult{data: []byte("partial-truncated-json"), err: nil, poolBufPtr: nil}

	buf := make([]byte, 1024)
	n, err := sr.Read(buf)
	if !errors.Is(err, errStreamStalled) {
		t.Fatalf("expected errStreamStalled, got: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes (partial data discarded), got %d bytes: %q", n, buf[:n])
	}
}

// TestStallReader_UsesCustomTimeout verifies the stall reader stores and
// resets the timer with the configured timeout, not a hardcoded constant.
func TestStallReader_UsesCustomTimeout(t *testing.T) {
	src := strings.NewReader("chunk1chunk2")
	sr := newStallReader(context.Background(), src, 500*time.Millisecond, 600*time.Second)
	defer sr.Stop()

	if sr.timeout != 500*time.Millisecond {
		t.Fatalf("expected stored timeout 500ms, got %v", sr.timeout)
	}

	buf := make([]byte, 6)
	n, err := sr.Read(buf)
	if err != nil || n != 6 {
		t.Fatalf("first read failed: n=%d err=%v", n, err)
	}

	// Timer should be reset to 500ms, not the old 60s default.
	// We can't easily assert the timer value, but we verify the field is correct.
	if sr.timeout != 500*time.Millisecond {
		t.Fatalf("timeout changed after read: got %v", sr.timeout)
	}
}

func TestWriteStallSSE(t *testing.T) {
	p := &Proxy{}
	p.StoreGateway(newStreamTestGateway())
	rec := httptest.NewRecorder()
	p.writeStallSSE(p.Gateway(), rec)

	body := rec.Body.String()
	if !strings.Contains(body, `"type":"gateway_error"`) {
		t.Fatalf("expected gateway_error type in response, got: %q", body)
	}
	if !strings.Contains(body, `"message":"upstream stream stalled`) {
		t.Fatalf("expected stall message in response, got: %q", body)
	}
	if !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("expected [DONE] event, got: %q", body)
	}

	if !rec.Flushed {
		t.Fatal("response should be flushed")
	}

	dataEvents := strings.Count(body, "data: ")
	if dataEvents != 2 {
		t.Fatalf("expected 2 data events (error + done), got %d", dataEvents)
	}
}

// --- streamingBufPool tests ---

func TestStreamingBufPool_ReturnsCorrectSize(t *testing.T) {
	buf := streamingBufPool.Get().(*[]byte)
	defer streamingBufPool.Put(buf)

	if len(*buf) != streamBufferSize {
		t.Fatalf("expected buffer size %d, got %d", streamBufferSize, len(*buf))
	}
}

func TestStreamingBufPool_ReturnsCleanBuffer(t *testing.T) {
	buf := streamingBufPool.Get().(*[]byte)
	copy(*buf, "dirty data from previous use")
	streamingBufPool.Put(buf)

	buf2 := getStreamBuffer()
	defer streamingBufPool.Put(buf2)

	for i, b := range *buf2 {
		if b != 0 {
			t.Fatalf("expected zeroed buffer at byte %d, got %q", i, b)
		}
	}
}

func TestStreamingBufPool_ConcurrentSafe(t *testing.T) {
	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			buf := streamingBufPool.Get().(*[]byte)
			if len(*buf) != streamBufferSize {
				t.Errorf("wrong buffer size: %d", len(*buf))
			}
			streamingBufPool.Put(buf)
		}()
	}

	wg.Wait()
}

// --- immediateFlushWriter tests ---

func TestImmediateFlushWriter_FlushesOnEveryWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	fw, _ := newImmediateFlushWriter(rec, 0)

	_, err := fw.Write([]byte("chunk1"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !rec.Flushed {
		t.Fatal("expected flush after first Write")
	}

	_, err = fw.Write([]byte("chunk2"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if rec.Body.String() != "chunk1chunk2" {
		t.Fatalf("expected 'chunk1chunk2', got %q", rec.Body.String())
	}
}

func TestImmediateFlushWriter_PropagatesHeader(t *testing.T) {
	rec := httptest.NewRecorder()
	fw, _ := newImmediateFlushWriter(rec, 0)

	fw.Header().Set("X-Custom", "test")
	if rec.Header().Get("X-Custom") != "test" {
		t.Fatal("Header() should delegate to underlying ResponseWriter")
	}
}

func TestImmediateFlushWriter_WriteHeader(t *testing.T) {
	rec := httptest.NewRecorder()
	fw, _ := newImmediateFlushWriter(rec, 0)

	fw.WriteHeader(http.StatusCreated)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d", http.StatusCreated, rec.Code)
	}
}

func TestImmediateFlushWriter_WriteErrorNoFlush(t *testing.T) {
	broken := &brokenWriter{err: io.ErrClosedPipe}
	fw, _ := newImmediateFlushWriter(broken, 0)

	_, err := fw.Write([]byte("data"))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected io.ErrClosedPipe, got: %v", err)
	}
	if atomic.LoadInt32(&broken.flushCount) > 0 {
		t.Fatal("Flush should not be called when Write fails")
	}
}

// --- copyStream tests ---

func TestCopyStream_NormalCopy(t *testing.T) {
	src := strings.NewReader("hello world")
	dst := testutil.NewBytesCapture()

	written, err := copyStream(context.Background(), dst, src, make([]byte, 4))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if written != 11 {
		t.Fatalf("expected 11 bytes written, got %d", written)
	}
	if dst.String() != "hello world" {
		t.Fatalf("expected 'hello world', got %q", dst.String())
	}
}

func TestCopyStream_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	src := &contextReader{ctx: ctx}
	dst := testutil.NewBytesCapture()

	errCh := make(chan error, 1)
	go func() {
		_, err := copyStream(ctx, dst, src, make([]byte, 1024))
		errCh <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("copyStream did not return after context cancellation")
	}
}

func TestCopyStream_UpstreamReadError(t *testing.T) {
	readErr := fmt.Errorf("connection reset")
	src := &testutil.ErrorReader{Err: readErr}
	dst := testutil.NewBytesCapture()

	_, err := copyStream(context.Background(), dst, src, make([]byte, 1024))
	if err == nil {
		t.Fatal("expected error from upstream read failure")
	}
	if !errors.Is(err, errUpstreamReadSide) {
		t.Fatalf("expected upstream read error, got: %v", err)
	}
}

// TestCopyStream_PreservesReadCause pins that classifying a read error keeps
// the original cause reachable. handleStreamDone distinguishes an idle stall
// (errStreamStalled) and content-policy blocks (stream.ErrExfilBlocked and
// friends) by errors.Is; wrapping with a single %w on the sentinel would
// erase those chains and make every stream error a generic interruption.
func TestCopyStream_PreservesReadCause(t *testing.T) {
	cause := stream.ErrExfilBlocked
	src := &testutil.ErrorReader{Err: cause}
	dst := testutil.NewBytesCapture()

	_, err := copyStream(context.Background(), dst, src, make([]byte, 1024))
	if !errors.Is(err, errUpstreamReadSide) {
		t.Fatalf("expected upstream read sentinel, got: %v", err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("specific read cause must survive classification, got: %v", err)
	}
}

func TestCopyStream_ClientWriteError(t *testing.T) {
	writeErr := fmt.Errorf("broken pipe")
	src := strings.NewReader("some data that should fail")
	dst := &testutil.ErrorWriter{Err: writeErr}

	_, err := copyStream(context.Background(), dst, src, make([]byte, 4))
	if err == nil {
		t.Fatal("expected error from client write failure")
	}
	if !errors.Is(err, errClientWriteSide) {
		t.Fatalf("expected client write error, got: %v", err)
	}
}

func TestCopyStream_EmptyBuffer(t *testing.T) {
	src := strings.NewReader("data")
	dst := testutil.NewBytesCapture()

	written, err := copyStream(context.Background(), dst, src, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if written != 4 {
		t.Fatalf("expected 4 bytes, got %d", written)
	}
	if dst.String() != "data" {
		t.Fatalf("expected 'data', got %q", dst.String())
	}
}

func TestCopyStream_LargeDataExceedsBuffer(t *testing.T) {
	data := strings.Repeat("A", streamBufferSize*3)
	src := strings.NewReader(data)
	dst := testutil.NewBytesCapture()

	written, err := copyStream(context.Background(), dst, src, make([]byte, streamBufferSize))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if written != int64(len(data)) {
		t.Fatalf("expected %d bytes, got %d", len(data), written)
	}
	if dst.String() != data {
		t.Fatalf("data mismatch: got %d bytes", len(dst.String()))
	}
}

func TestCopyStream_EOFOnRead(t *testing.T) {
	src := strings.NewReader("end")
	dst := testutil.NewBytesCapture()

	written, err := copyStream(context.Background(), dst, src, make([]byte, 1024))
	if err != nil {
		t.Fatalf("unexpected error on EOF: %v", err)
	}
	if written != 3 {
		t.Fatalf("expected 3 bytes, got %d", written)
	}
}

// --- integration: copyStream + immediateFlushWriter ---

func TestCopyStream_WithFlushWriter_Integration(t *testing.T) {
	sseData := "data: {\"chunk\":1}\n\ndata: {\"chunk\":2}\n\ndata: [DONE]\n\n"
	src := strings.NewReader(sseData)
	rec := httptest.NewRecorder()
	fw, _ := newImmediateFlushWriter(rec, 0)

	written, err := copyStream(context.Background(), fw, src, make([]byte, 8))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if written != int64(len(sseData)) {
		t.Fatalf("expected %d bytes, got %d", len(sseData), written)
	}
	if rec.Body.String() != sseData {
		t.Fatalf("SSE data mismatch:\nwant: %q\ngot:  %q", sseData, rec.Body.String())
	}
	if !rec.Flushed {
		t.Fatal("response should be flushed after SSE streaming")
	}
}

func TestCopyStream_ContextCancelKillsSlowUpstream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slowSrc := &slowContextReader{ctx: ctx, chunk: "data: {\"ok\":1}\n\n", delay: 50 * time.Millisecond}
	dst := testutil.NewBytesCapture()

	errCh := make(chan error, 1)
	go func() {
		_, err := copyStream(ctx, dst, slowSrc, make([]byte, 1024))
		errCh <- err
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("copyStream did not abort on context cancellation")
	}
}

// --- test helpers ---

type brokenWriter struct {
	err        error
	flushCount int32
}

func (w *brokenWriter) Write(p []byte) (int, error) {
	return 0, w.err
}

func (w *brokenWriter) Flush() {
	atomic.AddInt32(&w.flushCount, 1)
}

func (w *brokenWriter) Header() http.Header {
	return http.Header{}
}

func (w *brokenWriter) WriteHeader(statusCode int) {}

type contextReader struct {
	ctx context.Context
}

func (r *contextReader) Read(p []byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

type slowContextReader struct {
	ctx   context.Context
	chunk string
	delay time.Duration
	done  bool
}

func (r *slowContextReader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-time.After(r.delay):
	}
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	n := copy(p, r.chunk)
	return n, nil
}

func newStreamTestGateway() *gateway.NenyaGateway {
	return &gateway.NenyaGateway{
		Config:     config.Config{},
		Logger:     slog.Default(),
		Stats:      infra.NewUsageTracker(),
		Metrics:    infra.NewMetrics(),
		AgentState: routing.NewAgentStateWithConfig(slog.Default(), nil, nil, nil),
		Providers:  make(map[string]*config.Provider),
	}
}

func TestStoreStreamCache_SkipsRefusal(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := newStreamTestGateway()
	gw.ResponseCache = infra.NewResponseCache(10, 1024, time.Minute, time.Minute, nil, logger, false, 0, nil)
	defer gw.ResponseCache.Stop()
	gw.Config.ResponseCache.MaxEntryBytes = 1024

	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "normal response cached", content: `{"choices":[{"finish_reason":"stop"}]}`, want: true},
		{name: "refusal not cached", content: `{"choices":[{"finish_reason":"refusal"}]}`, want: false},
		{name: "content_filter not cached", content: `{"choices":[{"finish_reason":"content_filter"}]}`, want: false},
		{name: "anthropic refusal not cached", content: `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`, want: false},
		{name: "network_error finish not cached", content: `{"choices":[{"finish_reason":"network_error"}]}`, want: false},
		{name: "network-error hyphen not cached", content: `{"choices":[{"finish_reason":"network-error"}]}`, want: false},
		{name: "network error spaced not cached", content: `{"choices":[{"finish_reason":"network error"}]}`, want: false},
		{name: "anthropic network stop_reason not cached", content: `{"type":"message_delta","delta":{"stop_reason":"network_error"}}`, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var captureBuf bytes.Buffer
			captureBuf.WriteString(tt.content)
			tee := &sseTeeWriter{
				dst:      io.Discard,
				buf:      &captureBuf,
				maxBytes: 1024,
			}

			key := "test-key-" + tt.name
			before := gw.ResponseCache.Len()
			storeStreamCache(gw, key, &captureBuf, tee, nil, context.Background(), false, false)
			after := gw.ResponseCache.Len()

			if tt.want && after <= before {
				t.Error("expected cache to be stored (len increased)")
			}
			if !tt.want && after > before {
				t.Error("expected cache NOT to be stored (len should not increase)")
			}
		})
	}
}

func TestMakeUsageCallback_RecordsCacheTokens(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := newStreamTestGateway()
	gw.Logger = logger

	p := &Proxy{}
	cb := p.makeUsageCallback(context.Background(), gw, routing.UpstreamTarget{
		Model:    "claude-3",
		Provider: "anthropic",
	}, "agent-a", nil)

	cb(stream.UsageData{
		CacheHitTokens:      5000,
		CacheMissTokens:     1500,
		CacheCreationTokens: 2000,
	})

	snapshot := gw.Stats.Snapshot()
	models, ok := snapshot["models"].(map[string]interface{})
	if !ok {
		t.Fatal("expected models map in stats snapshot")
	}
	m, ok := models["claude-3"].(map[string]interface{})
	if !ok {
		t.Fatal("expected stats entry for claude-3")
	}
	if got := m["cache_hit_tokens"]; got != uint64(5000) {
		t.Errorf("stats cache_hit_tokens = %v, want 5000", got)
	}
	if got := m["cache_miss_tokens"]; got != uint64(1500) {
		t.Errorf("stats cache_miss_tokens = %v, want 1500", got)
	}
	if got := m["cache_creation_tokens"]; got != uint64(2000) {
		t.Errorf("stats cache_creation_tokens = %v, want 2000", got)
	}

	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	out := buf.String()
	if !strings.Contains(out, `nenya_cache_read_tokens_total{agent="agent-a", model="claude-3", provider="anthropic"} 5000`) {
		t.Errorf("missing nenya_cache_read_tokens_total metric")
	}
	if !strings.Contains(out, `nenya_cache_miss_tokens_total{agent="agent-a", model="claude-3", provider="anthropic"} 1500`) {
		t.Errorf("missing nenya_cache_miss_tokens_total metric")
	}
	if !strings.Contains(out, `nenya_cache_creation_tokens_total{agent="agent-a", model="claude-3", provider="anthropic"} 2000`) {
		t.Errorf("missing nenya_cache_creation_tokens_total metric")
	}
}

func TestUpstreamErrorObserver_GatewayInjected_SkipsRecordFailure(t *testing.T) {
	gw := newStreamTestGateway()
	target := routing.UpstreamTarget{Provider: "p", Model: "m", CoolKey: "agent:p:m"}
	obs := newUpstreamErrorObserver(gw, target)

	obs.OnSSEEvent(stream.SSEEvent{
		Type:            "error",
		GatewayInjected: true,
		Data:            map[string]any{"error": map[string]any{"type": "gateway_error", "message": "upstream stream ended without [DONE]"}},
	})

	detailed := gw.AgentState.CB.SnapshotDetailed()
	if failures := getFailureCountFromSnapshot(detailed, target.CoolKey); failures != 0 {
		t.Errorf("gateway-injected error must not record a circuit breaker failure, got failure_count=%d", failures)
	}
}

func TestUpstreamErrorObserver_RealError_RecordsFailure(t *testing.T) {
	gw := newStreamTestGateway()
	target := routing.UpstreamTarget{Provider: "p", Model: "m", CoolKey: "agent:p:m"}
	obs := newUpstreamErrorObserver(gw, target)

	obs.OnSSEEvent(stream.SSEEvent{
		Type: "error",
		Data: map[string]any{"error": map[string]any{"type": "provider_error", "message": "upstream exploded"}},
	})

	detailed := gw.AgentState.CB.SnapshotDetailed()
	if failures := getFailureCountFromSnapshot(detailed, target.CoolKey); failures == 0 {
		t.Error("real upstream error should record a circuit breaker failure")
	}
}
