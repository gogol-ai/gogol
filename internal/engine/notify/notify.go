// Package notify delivers a run's notifications (execution.notify):
// while a command holds the run's lock, it reads the run's journal, runs the
// workflow's notify command for each transition the workflow asks for, and
// records each delivery in the journal (notify.started, notify.finished).
//
// It is a use case of the engine in a package of its own: it
// declares the ports it needs (Journal, Commands, Clock) and the engine
// supplies them; it does not import the engine.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Results of a notification command: the result of its notify.finished.
const (
	ResultOK      = "ok"      // exit status 0
	ResultFailed  = "failed"  // another exit status or a signal
	ResultTimeout = "timeout" // stopped at execution.notify.timeout
	ResultError   = "error"   // could not be started
	// ResultStopped is a command stopped when the run's command ran out of
	// its time for the notifications left (the drain budget).
	ResultStopped = "stopped"
	// ResultUnknown closes a notification whose command started in a
	// process that ended before recording its result; it is not run again.
	ResultUnknown = "unknown"
	// ResultNotRun closes a start whose command was never started because
	// the drain budget ended while the start was being journaled. It gives
	// the change back: a later run or resume notifies it.
	ResultNotRun = "not_run"
)

// notifyPoll is how often the notifier reads the journal for new
// transitions while the run's command holds it.
var notifyPoll = 200 * time.Millisecond

// notifyMaxBackoff bounds the wait before the start of a notification is
// journaled again after a failed write.
const notifyMaxBackoff = 5 * time.Second

// DefaultJournalGrace is how long, after the drain budget, the notifier may
// still read and write the journal, and how long the record of a result may
// take besides: a store that hangs keeps the run's lock held for at most the
// budget and twice this grace (when the last result is being recorded as
// the journal's grace runs out). Config.JournalGrace changes it.
const DefaultJournalGrace = 5 * time.Second

// notifyKillGrace is the grace a notification command gets between
// SIGTERM and SIGKILL when it runs out of time.
const notifyKillGrace = 2 * time.Second

// maxReason bounds GOGOL_REASON.
const maxReason = 1000

// DefaultBatch bounds the events one read of the journal takes in.
// Config.Batch changes it.
const DefaultBatch = 500

// setupOK is the result of a setup.finished whose setup succeeded (the
// engine's SetupOK).
const setupOK = "ok"

// Journal is the part of the store the notifier uses: it reads the run's
// journal as it grows and appends its own run-level events.
type Journal interface {
	// EventsAfter returns the run's first limit events with a sequence
	// number above after, by ascending sequence number. A batch shorter
	// than limit holds every such event.
	EventsAfter(ctx context.Context, runID string, after int64, limit int) ([]runmodel.EventRecord, error)
	// AppendRunEvent appends a run-level event in its own transaction.
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
}

// Commands runs a notification command as a check: within c.Timeout,
// stopped when ctx is cancelled. It never fails: a command that could not
// be run is a result with an outcome that says so.
type Commands interface {
	Run(ctx context.Context, c workflow.Check, req executor.Request) executor.Result
}

// Clock stamps the notifier's journal events. Its pacing (the poll, the
// budget, the backoff before it tries again to journal a start) is real
// elapsed time, not the clock's: it waits for the journal, and a test clock
// that stands still must not stop it.
type Clock interface {
	Now() time.Time
}

// Config is what the notifier of a run is given by the engine.
type Config struct {
	Journal  Journal
	Commands Commands
	// Environ is gogol's environment, which notify commands inherit.
	Environ  func() []string
	StateDir string
	Log      *slog.Logger
	Clock    Clock
	// JournalGrace and Batch change DefaultJournalGrace and DefaultBatch
	// when above zero (tests).
	JournalGrace time.Duration
	Batch        int
}

// notification is one transition to notify, as the journal records it.
type notification struct {
	seq      int64
	at       time.Time
	subject  string // workflow.NotifyTask or workflow.NotifyRun
	task     string
	state    string
	previous string
	reason   string
	attempt  int
}

// notifier delivers the notifications of one run while a command (run or
// resume) holds the run's lock. It reads the journal, never the engine's
// state, so it decides only from what is committed, and it runs in a
// goroutine of its own: a notification never delays or changes the run.
type notifier struct {
	// journal is the only part of the store the notifier uses; commands
	// runs the notify command, with gogol's environment (environ).
	journal  Journal
	commands Commands
	environ  func() []string
	stateDir string
	log      *slog.Logger
	clock    Clock
	grace    time.Duration // the journal's grace
	batch    int
	runID    string
	workDir  string
	wf       *workflow.Workflow
	cfg      *workflow.Notify

	after   int64          // the last event read
	sent    map[int64]bool // events whose notification started
	open    map[int64]bool // started without a recorded result
	tasks   map[string]string
	run     string // the run's status as last journaled
	pending []notification
	primed  bool // the whole journal was read once
	// setupFailed: the last setup of the run's own worktree did not
	// succeed (execution.setup).
	setupFailed bool

	// retryAt and backoff pace new attempts to journal a start after a
	// failed write: the notification waits at the head of the queue.
	retryAt time.Time
	backoff time.Duration

	// ctx bounds the commands: it is cancelled when the drain budget is
	// spent, which stops a command running then and starts no other. jctx
	// bounds the reads and writes of the journal: it is cancelled a grace
	// after the budget.
	ctx     context.Context
	cancel  context.CancelFunc
	jctx    context.Context
	jcancel context.CancelFunc
	stop    chan struct{}
	done    chan struct{}
}

// Start starts the notifications of a run whose snapshot sets
// execution.notify, and returns the function that delivers what is left
// and stops them. The caller must hold the run's lock, and call stop
// before giving it up. What is left gets one notification timeout in all
// (the drain budget): a notification not started by then is left to the
// next run or resume, which catches up, and one still running is stopped.
func Start(c Config, runID, workDir string, wf *workflow.Workflow) (stop func()) {
	if wf == nil || wf.Notify == nil {
		return func() {}
	}
	n := &notifier{journal: c.Journal, commands: c.Commands, environ: c.Environ, stateDir: c.StateDir, log: c.Log, clock: c.Clock,
		grace: DefaultJournalGrace, batch: DefaultBatch,
		runID: runID, workDir: workDir, wf: wf, cfg: wf.Notify,
		sent: map[int64]bool{}, open: map[int64]bool{}, tasks: map[string]string{},
		backoff: notifyPoll, stop: make(chan struct{}), done: make(chan struct{})}
	if c.JournalGrace > 0 {
		n.grace = c.JournalGrace
	}
	if c.Batch > 0 {
		n.batch = c.Batch
	}
	n.ctx, n.cancel = context.WithCancel(context.Background())
	n.jctx, n.jcancel = context.WithCancel(context.Background())
	go n.loop()
	return func() {
		close(n.stop)
		budget := time.AfterFunc(n.cfg.Timeout, n.cancel)
		journal := time.AfterFunc(n.cfg.Timeout+n.grace, n.jcancel)
		<-n.done
		budget.Stop()
		journal.Stop()
		n.cancel()
		n.jcancel()
	}
}

func (n *notifier) loop() {
	defer close(n.done)
	// The journal is read and written with a context of its own, which
	// outlives the drain budget by a grace: a record of what ran is not cut
	// short by the budget, and a hanging store cannot hold the run.
	j := n.jctx
	// Until the whole journal has been read once nothing is delivered: a
	// change could otherwise be notified that an earlier command did.
	prime := func() {
		if n.primed || !n.read(j) {
			return
		}
		n.primed = true
		// What the journal shows started and never finished was left by a
		// process that ended in between: closed, never run again.
		seqs := make([]int64, 0, len(n.open))
		for s := range n.open {
			seqs = append(seqs, s)
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		for _, s := range seqs {
			n.append(j, runmodel.EventNotifyFinished, map[string]any{"event": s, "result": ResultUnknown})
		}
	}
	prime()
	tick := time.NewTicker(notifyPoll)
	defer tick.Stop()
	for {
		if n.primed {
			n.deliver(j)
		}
		select {
		case <-n.stop:
			n.drain(j, prime)
			return
		case <-tick.C:
			if !n.primed {
				prime()
			} else {
				n.read(j)
			}
		}
	}
}

// drain delivers what is left once the run's command is done, until the
// queue is empty or the drain budget is spent. A journal that cannot be
// read leaves it all to the next run or resume.
func (n *notifier) drain(j context.Context, prime func()) {
	if !n.primed {
		if prime(); !n.primed {
			return
		}
	} else if !n.read(j) {
		return
	}
	for !n.deliver(j) {
		// A start could not be journaled: try again after the backoff,
		// within the budget.
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(time.Until(n.retryAt)):
		}
	}
}

// read takes in the events after the last one read; false when the journal
// could not be read.
func (n *notifier) read(ctx context.Context) bool {
	for {
		evs, err := n.journal.EventsAfter(ctx, n.runID, n.after, n.batch)
		if err != nil {
			n.log.Error("notifications: read the journal", "run", n.runID, "error", err)
			return false
		}
		for _, ev := range evs {
			n.after = ev.Seq
			n.take(ev)
		}
		if len(evs) < n.batch {
			return true
		}
	}
}

// take updates what the notifier knows from one event and queues the
// notification it calls for.
func (n *notifier) take(ev runmodel.EventRecord) {
	var p map[string]any
	_ = json.Unmarshal([]byte(ev.Payload), &p)
	switch {
	case ev.Type == runmodel.EventNotifyStarted:
		if s, ok := seqOf(p); ok {
			n.sent[s] = true
			n.open[s] = true
		}
		return
	case ev.Type == runmodel.EventNotifyFinished:
		if s, ok := seqOf(p); ok {
			delete(n.open, s)
			if p["result"] == ResultNotRun {
				// The start was given back: the change is notified again.
				delete(n.sent, s)
			}
		}
		return
	case ev.Type == runmodel.EventSetupFinished && ev.TaskID == "":
		// The setup of the run's own worktree: when it did not succeed, it
		// is why the run ends with every task pending.
		n.setupFailed = p["result"] != setupOK
		return
	case ev.TaskID != "":
		to, _ := p["to"].(string)
		if to == "" {
			return // an event that changes no state
		}
		from := n.tasks[ev.TaskID]
		if f, ok := p["from"].(string); ok {
			from = f
		}
		n.tasks[ev.TaskID] = to
		if !n.cfg.Wants(workflow.NotifyTask, to) {
			return
		}
		c := notification{seq: ev.Seq, at: ev.At, subject: workflow.NotifyTask, task: ev.TaskID,
			state: to, previous: from, reason: taskReason(p)}
		if a, ok := p["attempt"].(float64); ok {
			c.attempt = int(a)
		}
		n.pending = append(n.pending, c)
	case ev.Type == "run.created":
		n.run = string(runmodel.RunRunning)
	case strings.HasPrefix(ev.Type, "run."):
		status := runmodel.RunStatus(strings.TrimPrefix(ev.Type, "run."))
		switch status {
		case runmodel.RunRunning, runmodel.RunSucceeded, runmodel.RunFailed, runmodel.RunCancelled, runmodel.RunInterrupted, runmodel.RunNeedsHuman:
		default:
			return // run.created, run.limits and other run records
		}
		previous := n.run
		n.run = string(status)
		if !n.cfg.Wants(workflow.NotifyRun, string(status)) {
			return
		}
		n.pending = append(n.pending, notification{seq: ev.Seq, at: ev.At, subject: workflow.NotifyRun,
			state: string(status), previous: previous, reason: n.runReason(status)})
	}
}

// deliver runs the queued notifications in journal order, skipping those
// already started by this or an earlier command. It returns false when it
// stopped at a notification whose start could not be journaled (it stays
// at the head of the queue and is tried again after the backoff), true
// when the queue is empty or the drain budget is spent.
func (n *notifier) deliver(j context.Context) bool {
	for len(n.pending) > 0 {
		if n.ctx.Err() != nil {
			return true // left for the next run or resume
		}
		c := n.pending[0]
		if n.sent[c.seq] {
			n.pending = n.pending[1:]
			continue
		}
		if time.Now().Before(n.retryAt) {
			return false
		}
		if !n.notify(j, c) {
			n.retryAt = time.Now().Add(n.backoff)
			n.backoff = min(2*n.backoff, notifyMaxBackoff)
			return false
		}
		n.backoff = notifyPoll
		n.pending = n.pending[1:]
	}
	return true
}

// notify records the start of one notification, runs its command and
// records how it ended; false when the start could not be recorded. Without
// that record the command does not run: it could not be told apart from
// one that did.
func (n *notifier) notify(j context.Context, c notification) bool {
	detail := map[string]any{"event": c.seq, "subject": c.subject, "state": c.state}
	if c.task != "" {
		detail["task"] = c.task
	}
	if !n.append(j, runmodel.EventNotifyStarted, detail) {
		return false
	}
	n.sent[c.seq] = true
	// notify.started reserves the delivery; it does not say the command
	// ran. A budget that ended while the start was written leaves the
	// command unstarted: the reservation is given back, so that a later
	// run or resume notifies the change. If that record is lost too, the
	// start stays unfinished and the change is not notified (unknown).
	if n.ctx.Err() != nil {
		n.finish(map[string]any{"event": c.seq, "result": ResultNotRun})
		return true
	}
	outRel, errRel := notifyLogPaths(n.runID, c.seq)
	env := append(n.environ(),
		"GOGOL_WORKFLOW="+n.wf.Name,
		"GOGOL_SUBJECT="+c.subject,
		"GOGOL_STATE="+c.state,
		"GOGOL_PREVIOUS_STATE="+c.previous,
		"GOGOL_REASON="+envValue(c.reason),
		"GOGOL_EVENT_SEQ="+strconv.FormatInt(c.seq, 10),
		"GOGOL_EVENT_AT="+c.at.UTC().Format(time.RFC3339),
	)
	req := executor.Request{
		RunID: n.runID, TaskID: c.task, Attempt: c.attempt, WorkDir: n.workDir,
		Config:     map[string]string{workflow.ConfigCommand: n.cfg.Command},
		StdoutPath: filepath.Join(n.stateDir, outRel), StderrPath: filepath.Join(n.stateDir, errRel),
		KillGrace: notifyKillGrace, Environ: env,
		// A notification is not a program of its task: it is keyed by
		// GOGOL_RUN_ID and GOGOL_EVENT_SEQ, not by the task's key.
		OmitIdempotencyKey: true,
	}
	res := n.commands.Run(n.ctx, workflow.Check{Command: n.cfg.Command, Timeout: n.cfg.Timeout}, req)
	fin := map[string]any{"event": c.seq, "result": notifyResult(res), "stdout": outRel, "stderr": errRel,
		"duration_ms": res.FinishedAt.Sub(res.StartedAt).Milliseconds()}
	if res.ExitCode != nil {
		fin["exit_code"] = *res.ExitCode
	}
	if res.Error != "" {
		fin["error"] = res.Error
	}
	if fin["result"] != ResultOK {
		n.log.Warn("notification command did not succeed", "run", n.runID, "event", c.seq, "result", fin["result"], "error", res.Error)
	}
	n.finish(fin)
	return true
}

// finish journals how a notification ended, with a short time of its own:
// the end of the budget must not keep a result from being recorded, nor a
// hanging store keep the notifier from ending.
func (n *notifier) finish(detail map[string]any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(n.jctx), n.grace)
	defer cancel()
	n.append(ctx, runmodel.EventNotifyFinished, detail)
}

// append journals one notification event; false when it could not.
func (n *notifier) append(ctx context.Context, typ string, detail map[string]any) bool {
	if err := n.journal.AppendRunEvent(ctx, n.runID, typ, detail, n.clock.Now()); err != nil {
		n.log.Error("notifications: journal "+typ, "run", n.runID, "error", err)
		return false
	}
	return true
}

func notifyLogPaths(runID string, seq int64) (stdout, stderr string) {
	base := filepath.Join("runs", runID, "logs", fmt.Sprintf("notify.%d", seq))
	return base + ".stdout.log", base + ".stderr.log"
}

func notifyResult(res executor.Result) string {
	switch res.Outcome {
	case executor.OutcomeSucceeded:
		return ResultOK
	case executor.OutcomeTimeout:
		return ResultTimeout
	case executor.OutcomeFailed:
		return ResultFailed
	case executor.OutcomeCancelled:
		return ResultStopped
	}
	return ResultError
}

func seqOf(p map[string]any) (int64, bool) {
	f, ok := p["event"].(float64)
	return int64(f), ok
}

// taskReason is why a task reached its state, as its event says: the
// reason gogol gave, the cause of a wait, the error class or the verdict's
// reason, in that order, else how its attempt ended; "" for a plain
// success.
func taskReason(p map[string]any) string {
	for _, k := range []string{"reason", "cause", "error_class", "verdict_reason"} {
		if s, ok := p[k].(string); ok && s != "" {
			return s
		}
	}
	// An attempt that ended otherwise than it should, with nothing more
	// said: how it ended.
	o, _ := p["outcome"].(string)
	if o == "" || o == string(executor.OutcomeSucceeded) {
		return ""
	}
	if c, ok := p["exit_code"].(float64); ok {
		return fmt.Sprintf("%s (exit %d)", o, int(c))
	}
	return o
}

// runReason names the tasks that make the run's status, as the journal had
// them when the status was recorded.
func (n *notifier) runReason(status runmodel.RunStatus) string {
	var want []runmodel.TaskState
	switch status {
	case runmodel.RunNeedsHuman:
		want = []runmodel.TaskState{runmodel.NeedsHuman}
	case runmodel.RunInterrupted:
		want = []runmodel.TaskState{runmodel.Interrupted, runmodel.NeedsHuman}
	case runmodel.RunFailed:
		want = []runmodel.TaskState{runmodel.Failed, runmodel.Blocked}
	case runmodel.RunCancelled:
		want = []runmodel.TaskState{runmodel.Cancelled}
	default:
		return ""
	}
	var parts []string
	for _, s := range want {
		var ids []string
		for _, t := range n.wf.Tasks {
			if n.tasks[t.ID] == string(s) {
				ids = append(ids, t.ID)
			}
		}
		if len(ids) > 0 {
			parts = append(parts, string(s)+": "+strings.Join(ids, ", "))
		}
	}
	if len(parts) == 0 && n.setupFailed && (status == runmodel.RunFailed || status == runmodel.RunCancelled) {
		// No task made the status: the run ended in its setup.
		return string(executor.ClassSetupFailed)
	}
	return strings.Join(parts, "; ")
}

// envValue makes s fit an environment variable: no NUL, at most maxReason
// bytes in all, a cut one ending in "…" at a rune boundary.
func envValue(s string) string {
	const cut = "…"
	s = strings.ReplaceAll(s, "\x00", "")
	if len(s) <= maxReason {
		return s
	}
	s = s[:maxReason-len(cut)]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + cut
}
