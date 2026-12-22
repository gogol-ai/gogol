//go:build unix

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

// Source is everything the server reads. The CLI implements it over a
// read-only store with the functions its own commands print with, so the
// API and the CLI share one representation. It has no method
// that changes anything.
type Source interface {
	// Runs is the JSON of gogol list --json (status "" for all). An unknown
	// status is an error wrapping ErrBadRequest.
	Runs(ctx context.Context, status string) ([]byte, error)
	// Run is the JSON of gogol status --json; ErrNotFound for no such run.
	Run(ctx context.Context, id string) ([]byte, error)
	// Report is the Markdown of gogol report.
	Report(ctx context.Context, id string) (string, error)
	// Journal is the stored journal summary of a run, as JSON; with verify,
	// also the chain recomputed as gogol journal checks it.
	Journal(ctx context.Context, id string, verify bool) ([]byte, error)
	// Graph is a run's task graph from its stored workflow, as JSON, its
	// tasks in the order gogol graph prints them.
	Graph(ctx context.Context, id string) ([]byte, error)
	// Groups is the groups of the state directory, as JSON.
	Groups(ctx context.Context) ([]byte, error)
	// Group is gogol group status of one group, as JSON; ErrNotFound for no
	// such group.
	Group(ctx context.Context, id string) ([]byte, error)
	// Log locates the stored log of an attempt's stream (stdout, stderr,
	// check/<name>/stdout, check/<name>/stderr, review/stdout,
	// review/stderr, probe/stdout, probe/stderr).
	Log(ctx context.Context, run, task string, attempt int, stream string) (LogRef, error)
	// EventsAfter is at most limit journal events of the run with a
	// sequence number above after, in order.
	EventsAfter(ctx context.Context, run string, after int64, limit int) ([]Event, error)
	// Changed reports whether the database changed since its last call (the
	// first call reports true). Called from one goroutine only.
	Changed(ctx context.Context) (bool, error)
}

// LogRef is where an attempt's log is and what is known about it.
type LogRef struct {
	// Rel is the stored path, relative to the state directory.
	Rel string
	// Truncated: the log cap cut the stream.
	Truncated bool
	// Running: the attempt has not finished; its log may still grow.
	Running bool
}

// Event is one journal event as the stream sends it.
type Event struct {
	Seq     int64           `json:"seq"`
	Type    string          `json:"type"`
	TaskID  string          `json:"task_id,omitempty"`
	At      time.Time       `json:"at"`
	Payload json.RawMessage `json:"payload"`
	Hash    string          `json:"hash,omitempty"`
}

// Errors a Source returns, mapped to HTTP answers.
var (
	ErrNotFound   = errors.New("not found")
	ErrBadRequest = errors.New("bad request")
)

// idPattern is gogol's identifier pattern (run, task ids).
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidID reports whether s is a run or task id gogol could have made.
func ValidID(s string) bool { return idPattern.MatchString(s) }
