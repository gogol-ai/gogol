//go:build unix

package procrun

import (
	"crypto/sha256"
	"encoding/hex"
)

// EnvIdempotencyKey names the variable that carries a task's idempotency
// key.
const EnvIdempotencyKey = "GOGOL_IDEMPOTENCY_KEY"

// IdempotencyKey is the idempotency key of task taskID in run runID:
// "gogol-" and the first 32 hexadecimal digits of the SHA-256 of
// "gogol-idempotency-v1", NUL, the run id, NUL, the task id. It is the
// same for every attempt, iteration and retry of the task in the run and
// differs between runs, a replay included. Ids cannot hold NUL, so the
// input is unambiguous.
//
// The scheme is a contract, not an implementation detail: services hold
// keys a task sent, and a run started by one version of gogol may be
// resumed by another, so the value for a run and task never changes. A
// different scheme would need another variable; the "v1" in the input
// only keeps it apart from such a scheme.
func IdempotencyKey(runID, taskID string) string {
	sum := sha256.Sum256([]byte("gogol-idempotency-v1\x00" + runID + "\x00" + taskID))
	return "gogol-" + hex.EncodeToString(sum[:16])
}
