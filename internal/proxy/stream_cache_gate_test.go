package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/stream"
)

// NENYA-457 gap 2: the response cache had no canary gate — the lookup
// precedes injection and the replay is a raw copy, so a log-mode tripped
// stream was cached and later served WITH the echo and NO watcher armed.
// A tripped stream must never reach the cache.

func TestStoreStreamCache_SkipsCanaryTripped(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw := newStreamTestGateway()
	gw.ResponseCache = infra.NewResponseCache(10, 1024, time.Minute, time.Minute, nil, logger, false, 0, nil)
	defer gw.ResponseCache.Stop()
	gw.Config.ResponseCache.MaxEntryBytes = 1024

	build := func() (*bytes.Buffer, *sseTeeWriter) {
		var captureBuf bytes.Buffer
		captureBuf.WriteString(`{"choices":[{"finish_reason":"stop"}]}`)
		tee := &sseTeeWriter{dst: io.Discard, buf: &captureBuf, maxBytes: 1024}
		return &captureBuf, tee
	}

	// Control: a clean completion is cached.
	captureBuf, tee := build()
	before := gw.ResponseCache.Len()
	storeStreamCache(gw, "cache-gate-clean", captureBuf, tee, nil, context.Background(), false, false)
	if gw.ResponseCache.Len() <= before {
		t.Fatal("a clean completion must be cached")
	}

	// A canary-tripped stream (log mode completes normally with the
	// watcher tripped) must never be cached.
	trippedBuf, trippedTee := build()
	trippedBuf.WriteString(`{"choices":[{"delta":{"content":"echoed"}}]}`)
	before = gw.ResponseCache.Len()
	storeStreamCache(gw, "cache-gate-tripped", trippedBuf, trippedTee, nil, context.Background(), false, true)
	if gw.ResponseCache.Len() > before {
		t.Fatal("a canary-tripped stream must not be cached — a replay would serve the echo with no watcher armed")
	}
}

// The reader exposes the watcher's trip state so the terminal signals can
// gate the cache store.
func TestReaderCanaryTripped(t *testing.T) {
	canary := "NENYA-REQ-0123456789abcdef0123456789abcdef"
	upstream := "data: {\"choices\":[{\"delta\":{\"content\":\"" + canary + "\"}}]}\ndata: [DONE]\n\n"
	r := stream.NewSSETransformingReader(strings.NewReader(upstream), nil, context.Background())
	r.SetCanaryWatcher(stream.NewCanaryWatcher(canary, config.CanaryActionLog, "stream", nil, nil))
	if _, err := io.ReadAll(r); err != nil && err != io.EOF {
		t.Fatalf("log mode must complete the stream: %v", err)
	}
	if !r.CanaryTripped() {
		t.Fatal("the reader must report the watcher's trip state after a log-mode trip")
	}
}
