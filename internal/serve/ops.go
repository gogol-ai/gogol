//go:build unix

package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/proc"
)

// Operations: one directory per idempotency key under <state>/serve/ops,
// holding what the server launched and what became of it.
// The files are the truth; nothing about an operation is kept only in
// memory but whether this server's own child still runs.

const (
	opsSubdir   = "serve/ops"
	requestName = "request.json"
	ackName     = "ack.json"
	pidName     = "pid"
	exitName    = "exit"
	outputName  = "output.log"
	// opKeep is how long an operation is kept after its process's end was
	// recorded; its idempotency key is valid as long.
	opKeep = 7 * 24 * time.Hour
	// maxTail is how much of the end of a resume's output an answer shows.
	maxTail = 4 << 10
)

// Decision states and process states of an operation.
const (
	DecisionPending  = "pending"
	DecisionAccepted = "accepted"
	DecisionRefused  = "refused"
	DecisionUnknown  = "unknown"

	ProcessRunning = "running"
	ProcessExited  = "exited"
	ProcessUnknown = "unknown"
)

// ackWait is how long the resume endpoint waits for the acknowledgement
// before it answers pending (a variable for the tests).
var ackWait = 15 * time.Second

var opIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// errIdempotencyConflict: the key was used for another request.
var errIdempotencyConflict = errors.New("idempotency key used for another request")

// opRequest is request.json: what was asked, stored before the launch.
type opRequest struct {
	Key       string    `json:"idempotency_key"`
	Hash      string    `json:"request_sha256"`
	RunID     string    `json:"run_id"`
	Args      []string  `json:"args"`
	Launch    string    `json:"launch"`
	CreatedAt time.Time `json:"created_at"`
}

// opPID is the pid file: the child and its start fingerprint.
type opPID struct {
	PID       int       `json:"pid"`
	Start     string    `json:"start"`
	StartedAt time.Time `json:"started_at"`
}

// opExit is the exit file, written by the server that waited for the child.
type opExit struct {
	Code int       `json:"code"`
	At   time.Time `json:"at"`
}

// Operation is what the API says about an operation.
type Operation struct {
	SchemaVersion int    `json:"schema_version"`
	Error         string `json:"error,omitempty"`
	Message       string `json:"message,omitempty"`
	Operation     string `json:"operation"`
	RunID         string `json:"run_id"`
	DecisionState string `json:"decision_state"`
	// RefusalReason is the acknowledgement's reason when refused.
	RefusalReason string `json:"refusal_reason,omitempty"`
	// JournalSeq and JournalHead are the acknowledgement's: the last
	// decision's event when accepted, the run's head when refused.
	JournalSeq   int64     `json:"journal_seq,omitempty"`
	JournalHead  string    `json:"journal_head,omitempty"`
	ProcessState string    `json:"process_state"`
	ExitCode     *int      `json:"exit_code,omitempty"`
	Args         []string  `json:"args"`
	OutputTail   string    `json:"output_tail"`
	CreatedAt    time.Time `json:"created_at"`
	// ackMessage is the acknowledgement's message.
	ackMessage string
}

// reaping counts the goroutines that wait for a resume's child and record
// its exit, in every server of this process. They outlive the request and
// the server that started them (a child outlives both); tests wait for
// them before removing the state directory they write to.
var reaping sync.WaitGroup

// ops launches gogol resume and reports what became of it.
type ops struct {
	dir      string
	stateDir string
	exe      string
	log      *slog.Logger

	// mu serializes reservations and launches: one server serves a state
	// directory (D6), so this orders every launch of it.
	mu sync.Mutex
	// running holds the operations whose child this server started and
	// has not yet seen end.
	running map[string]bool
	// durable: the directories down to ops/ were created and their
	// entries synced by this process.
	durable bool
}

func newOps(stateDir, exe string, log *slog.Logger) *ops {
	return &ops{dir: filepath.Join(stateDir, filepath.FromSlash(opsSubdir)), stateDir: stateDir, exe: exe, log: log, running: map[string]bool{}}
}

// makeDurable creates ops/ and the directories above it, and syncs every
// directory from ops/ up to the state directory's parent, so the entries
// that lead to an operation survive a power loss before any child starts:
// a launch is at most once only if its reservation is durable (D3). Done
// once per process, also for directories an earlier server made.
func (o *ops) makeDurable() error {
	if o.durable {
		return nil
	}
	if err := os.MkdirAll(o.dir, 0o700); err != nil {
		return err
	}
	top := filepath.Dir(filepath.Clean(o.stateDir))
	for d := o.dir; ; d = filepath.Dir(d) {
		if err := syncDir(d); err != nil {
			return err
		}
		if d == top || d == filepath.Dir(d) {
			break
		}
	}
	o.durable = true
	return nil
}

// OpID is the operation of an idempotency key.
func OpID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:32]
}

// requestHash covers the method, the run and the canonical body: one key
// with one body for two runs is two requests.
func requestHash(runID string, r ResumeRequest) string {
	sum := sha256.Sum256([]byte("POST\n" + runID + "\n" + string(r.canonical())))
	return hex.EncodeToString(sum[:])
}

// validKey reports whether an Idempotency-Key is 1-128 printable ASCII.
func validKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x20 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

// launch starts gogol resume for the request at most once per key: the
// key's directory is reserved (mkdir), the request stored durably, and
// only then the child started. A key used before with the same request
// returns its operation without starting anything; with another request,
// errIdempotencyConflict.
func (o *ops) launch(runID, key string, req ResumeRequest) (string, error) {
	op, hash := OpID(key), requestHash(runID, req)
	d := filepath.Join(o.dir, op)
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.makeDurable(); err != nil {
		return "", err
	}
	if err := os.Mkdir(d, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		stored, err := readJSON[opRequest](filepath.Join(d, requestName))
		switch {
		case err == nil && stored.Hash == hash:
			return op, nil // whatever its state: never launched again
		case err == nil:
			return op, errIdempotencyConflict
		case !errors.Is(err, os.ErrNotExist):
			return "", err
		}
		// Reserved, but the request was never stored: nothing was started
		// (a child starts only after a durable request.json). Taken over.
		if err := clearDir(d); err != nil {
			return "", err
		}
	}
	hook.At("serve:reserved")
	args := ResumeArgs(runID, o.stateDir, d, req)
	if err := writeAssumptionFiles(d, req); err != nil {
		return "", err
	}
	stored := opRequest{Key: key, Hash: hash, RunID: runID, Args: args, Launch: "reserved", CreatedAt: time.Now().UTC()}
	if err := writeJSONDurable(filepath.Join(d, requestName), stored); err != nil {
		return "", err
	}
	// The directory made by mkdir survives a power loss too.
	if err := syncDir(o.dir); err != nil {
		return "", err
	}
	hook.At("serve:stored")
	out, err := os.OpenFile(filepath.Join(d, outputName), os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return "", err
	}
	cmd := exec.Command(o.exe, args...)
	cmd.Stdout, cmd.Stderr = out, out
	// Its own session: it outlives the server and no signal to the
	// server's group reaches it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		out.Close()
		// Nothing started: the reservation goes, so the key can be used
		// again.
		os.RemoveAll(d)
		return "", fmt.Errorf("start gogol resume: %w", err)
	}
	o.running[op] = true
	pid := opPID{PID: cmd.Process.Pid, Start: proc.StartTime(cmd.Process.Pid), StartedAt: time.Now().UTC()}
	hook.At("serve:started")
	if err := writeJSONDurable(filepath.Join(d, pidName), pid); err != nil {
		o.log.Warn("serve: record the resume's process", "operation", op, "err", err)
	}
	reaping.Add(1)
	go func() {
		defer reaping.Done()
		err := cmd.Wait()
		out.Close()
		code := 0
		if err != nil {
			code = -1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
		}
		if err := writeJSONDurable(filepath.Join(d, exitName), opExit{Code: code, At: time.Now().UTC()}); err != nil {
			o.log.Warn("serve: record the resume's exit", "operation", op, "err", err)
		}
		o.mu.Lock()
		delete(o.running, op)
		o.mu.Unlock()
	}()
	return op, nil
}

// view reads an operation; os.ErrNotExist when there is none.
func (o *ops) view(op string) (Operation, error) {
	d := filepath.Join(o.dir, op)
	stored, err := readJSON[opRequest](filepath.Join(d, requestName))
	if err != nil {
		return Operation{}, err
	}
	v := Operation{SchemaVersion: 1, Operation: op, RunID: stored.RunID, Args: stored.Args, CreatedAt: stored.CreatedAt}
	// The process first: an acknowledgement read after it is at least as
	// new, so a child seen running without one is pending, never unknown.
	v.ProcessState, v.ExitCode = o.processState(op, d)
	ack, ok, err := ReadAck(filepath.Join(d, ackName))
	switch {
	case err != nil:
		o.log.Warn("serve: read an acknowledgement", "operation", op, "err", err)
		v.DecisionState = DecisionUnknown
	case ok && ack.Decision == AckAccepted:
		v.DecisionState = DecisionAccepted
		v.JournalSeq, v.JournalHead = ack.JournalSeq, ack.JournalHead
	case ok:
		v.DecisionState, v.RefusalReason, v.ackMessage = DecisionRefused, ack.Reason, ack.Message
		v.JournalSeq, v.JournalHead = ack.JournalSeq, ack.JournalHead
	case v.ProcessState == ProcessRunning:
		v.DecisionState = DecisionPending
	default:
		v.DecisionState = DecisionUnknown
	}
	v.OutputTail = tail(filepath.Join(d, outputName), maxTail)
	return v, nil
}

// processState: exited when the exit was recorded, running when this
// server's child has not ended or the recorded process still runs with its
// start time, else unknown (never recorded, or gone without a recorded
// exit).
func (o *ops) processState(op, d string) (string, *int) {
	if e, err := readJSON[opExit](filepath.Join(d, exitName)); err == nil {
		return ProcessExited, &e.Code
	}
	o.mu.Lock()
	mine := o.running[op]
	o.mu.Unlock()
	if mine {
		return ProcessRunning, nil
	}
	p, err := readJSON[opPID](filepath.Join(d, pidName))
	if err != nil || p.PID <= 1 || p.Start == "" {
		return ProcessUnknown, nil
	}
	if proc.Classify(p.PID, p.Start, "") == proc.Ours {
		return ProcessRunning, nil
	}
	return ProcessUnknown, nil
}

// wait returns the operation once its decision state is final, after
// ackWait, or when ctx ends, whichever is first.
func (o *ops) wait(ctx context.Context, op string) (Operation, error) {
	deadline := time.NewTimer(ackWait)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		v, err := o.view(op)
		if err != nil || v.DecisionState != DecisionPending {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, nil
		case <-deadline.C:
			return v, nil
		case <-tick.C:
		}
	}
}

// prune removes, at start, the operations whose process's end was recorded
// more than opKeep ago. An operation without a recorded exit is kept,
// whatever its age: its child may still run.
func (o *ops) prune(now time.Time) {
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !opIDPattern.MatchString(e.Name()) {
			continue
		}
		ex, err := readJSON[opExit](filepath.Join(o.dir, e.Name(), exitName))
		if err != nil || now.Sub(ex.At) <= opKeep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(o.dir, e.Name())); err != nil {
			o.log.Warn("serve: remove an old operation", "operation", e.Name(), "err", err)
		}
	}
}

func readJSON[T any](path string) (T, error) {
	var v T
	b, err := os.ReadFile(path)
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

func writeJSONDurable(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeDurable(path, append(b, '\n'))
}

// clearDir removes everything in dir.
func clearDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// tail is the last n bytes of a file, "" when it cannot be read.
func tail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := max(fi.Size()-n, 0)
	b, err := io.ReadAll(io.NewSectionReader(f, off, fi.Size()-off))
	if err != nil {
		return ""
	}
	return string(b)
}
