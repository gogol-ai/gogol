//go:build unix

package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Span kinds as they enter a span's identity (D8).
const (
	kindRun     = "run"
	kindTask    = "task"
	kindAttempt = "attempt"
	kindReview  = "review"
	kindLane    = "lane"
)

// TraceID is the trace id of run id (D8): the first 16 bytes of SHA-256
// over "gogol/trace/v1", a zero byte and the run id, as lowercase hex. It
// gives correlation across exports, not deduplication in a backend.
func TraceID(runID string) string {
	return digestID("gogol/trace/v1", 16, runID)
}

// SpanID is the span id of a span of run id (D8): the first 8 bytes of
// SHA-256 over "gogol/span/v1", a zero byte, the run id and the span's
// identity (kind, task id, attempt number or lane generation), each
// zero-separated, as lowercase hex.
func SpanID(runID, kind, task string, n int) string {
	return digestID("gogol/span/v1", 8, runID, kind, task, strconv.Itoa(n))
}

// digestID hashes the label and the parts, zero-separated, and keeps size
// bytes; an all-zero result, invalid in OTLP, has its last byte set to 1.
func digestID(label string, size int, parts ...string) string {
	h := sha256.New()
	h.Write([]byte(label))
	for _, p := range parts {
		h.Write([]byte{0})
		h.Write([]byte(p))
	}
	return hex.EncodeToString(validID(h.Sum(nil)[:size]))
}

// validID returns b, with its last byte set to 1 when every byte is zero.
func validID(b []byte) []byte {
	for _, c := range b {
		if c != 0 {
			return b
		}
	}
	b[len(b)-1] = 1
	return b
}
