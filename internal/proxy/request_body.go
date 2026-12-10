package proxy

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
)

// Transparent request decompression (work item f52630ed): clients compress
// large request bodies (Content-Encoding: gzip / x-gzip). Body reads
// transparently decompress so every downstream payload cap (MaxBodyBytes)
// bounds the DECOMPRESSED size — compression cannot bypass the cap — and a
// bomb (a tiny wire body expanding hugely) is refused.
//
// Ordering: decode happens inside authenticateAndAuthorize AFTER
// authentication and RBAC endpoint checks — Bearer auth is header-based,
// so an unauthenticated gzip bomb 401s without decompressing a single
// byte (LiteLLM #47418 / GoModel #1259), and decode runs BEFORE the
// body-scoping read so agent scoping bounds the decoded size.
//
// Bomb protection: the decoded stream is capped at the wire size times
// maxDecompressionRatio, and at maxDecodedHardBytes absolute — either
// breach surfaces as *http.MaxBytesError, which the existing error paths
// map to 413 payload_too_large. A process-wide decoded-bytes budget
// (decodedBudgetMultiplier × MaxBodyBytes per concurrent decompressed
// request) backs pressure off with 503 when decompression concurrency
// would exceed it.
//
// zstd is intentionally NOT implemented: the standard library has no zstd
// decoder and the dependency policy forbids third-party packages without
// explicit human authorization — zstd requests receive 415 until that
// authorization lands.
const (
	maxDecompressionRatio = 200
	maxDecodedHardBytes   = int64(50) << 20
)

// decodedBudgetMultiplier is the decoded-bytes budget multiplier (x
// MaxBodyBytes per concurrent decompressed request); a var so the
// backpressure pin can zero it (f52630ed).
var decodedBudgetMultiplier = int64(4)

// decodedInFlight tracks reserved decoded-bytes budget across concurrent
// decompressed requests.
var decodedInFlight atomic.Int64

// wireCountingReader counts compressed bytes pulled from the wire.
type wireCountingReader struct {
	r     io.Reader
	count *int64
}

func (w *wireCountingReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	*w.count += int64(n)
	return n, err
}

// decodedAccountingReader wraps the decompressed stream: it counts decoded
// bytes, enforces the ratio/hard-cap bomb guard as a *http.MaxBytesError
// (the existing 413 mapping), and mirrors the decoded count for budget
// release accounting.
type decodedAccountingReader struct {
	decoded   io.Reader // the gzip stream
	wireCount *int64
	decodedN  int64
	hardCap   int64
	metrics   *infra.Metrics
	encoding  string
}

func (a *decodedAccountingReader) Read(p []byte) (int, error) {
	n, err := a.decoded.Read(p)
	a.decodedN += int64(n)
	// The effective decoded cap is the tighter of the wire-ratio guard
	// (a tiny wire expanding hugely is a bomb) and the absolute hard cap.
	cap := *a.wireCount * maxDecompressionRatio
	if cap > a.hardCap {
		cap = a.hardCap
	}
	if *a.wireCount > 0 && a.decodedN > cap {
		a.metrics.RecordRequestCompression(a.encoding, "bomb_rejected")
		return n, &http.MaxBytesError{Limit: cap}
	}
	return n, err
}

// releaseCloser releases the budget reservation on Close.
type releaseCloser struct {
	rc        io.ReadCloser
	inFlight  *atomic.Int64
	_reserved int64
}

func (r *releaseCloser) Read(p []byte) (int, error) { return r.rc.Read(p) }
func (r *releaseCloser) Close() error {
	r.inFlight.Add(-r._reserved)
	return r.rc.Close()
}

// decodeRequestEnvelope transparently decompresses a gzip/x-gzip request
// body in place: r.Body is replaced with the decoded stream (bounded by
// wireLimit and the bomb guard), the Content-Encoding and Content-Length
// headers are dropped, and a decoded-bytes budget reservation is taken
// (released when the returned body is closed). A nil error means the
// downstream reads decoded bytes through their existing caps.
func (p *Proxy) decodeRequestEnvelope(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, maxBodyBytes int64) *httpError {
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if encoding == "" || encoding == "identity" {
		return nil
	}
	if encoding != "gzip" && encoding != "x-gzip" {
		gw.Metrics.RecordRequestCompression(encoding, "unsupported")
		return &httpError{
			Code:    http.StatusUnsupportedMediaType,
			Message: "unsupported Content-Encoding",
			Kind:    infra.ErrorKindInvalidRequest,
		}
	}

	// Budget reservation before any decompression work: at most
	// decodedBudgetMultiplier concurrent decompressed requests of this
	// gateway's body cap; backpressure with 503 beyond it. A zeroed
	// multiplier makes the budget zero, so every reservation exceeds it —
	// decompression is refused entirely (fail closed).
	if maxBodyBytes > 0 {
		if reserved := decodedInFlight.Load() + maxBodyBytes; reserved > maxBodyBytes*decodedBudgetMultiplier {
			gw.Metrics.RecordRequestCompression(encoding, "budget_rejected")
			return &httpError{
				Code:    http.StatusServiceUnavailable,
				Message: "decoded request budget exhausted",
				Kind:    infra.ErrorKindRateLimited,
			}
		}
		decodedInFlight.Add(maxBodyBytes)
	}

	if r.Body == nil {
		return nil
	}

	var wireN int64
	wire := &wireCountingReader{r: r.Body, count: &wireN}
	decoded, gzErr := gzip.NewReader(wire)
	if gzErr != nil {
		decodedInFlight.Add(-maxBodyBytes)
		gw.Metrics.RecordRequestCompression(encoding, "corrupt")
		return &httpError{
			Code:    http.StatusBadRequest,
			Message: "request body is not valid gzip",
			Kind:    infra.ErrorKindInvalidRequest,
		}
	}

	accounting := &decodedAccountingReader{
		decoded:   decoded,
		wireCount: wire.count,
		hardCap:   maxDecodedHardBytes,
		metrics:   gw.Metrics,
		encoding:  encoding,
	}
	r.Body = &releaseCloser{
		rc:        io.NopCloser(accounting),
		inFlight:  &decodedInFlight,
		_reserved: maxBodyBytes,
	}
	// The downstream now sees decoded bytes: the transport framing headers
	// no longer describe it, and the declared length (the WIRE size) would
	// lie about the decoded size.
	r.Header.Del("Content-Encoding")
	r.Header.Del("Content-Length")
	r.ContentLength = -1
	gw.Metrics.RecordRequestCompression(encoding, "decoded")
	return nil
}
