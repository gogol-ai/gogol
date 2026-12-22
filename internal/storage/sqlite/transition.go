package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Transition implements engine.Store.
func (s *Store) Transition(ctx context.Context, t runmodel.Transition) (int64, error) {
	if !runmodel.CanTransition(t.From, t.To) {
		return 0, fmt.Errorf("task %s/%s: transition %s -> %s is not allowed", t.RunID, t.TaskID, t.From, t.To)
	}
	var attemptID int64
	err := s.inTx(ctx, func(tx *sql.Tx) (err error) {
		attemptID, err = s.transitionTx(ctx, tx, t)
		return err
	})
	if err != nil {
		return 0, err
	}
	return attemptID, nil
}

// transitionTx applies t inside tx: the state update, the attempt changes
// and the journal event. It returns the id of the attempt t started, if any.
func (s *Store) transitionTx(ctx context.Context, tx *sql.Tx, t runmodel.Transition) (int64, error) {
	tr := &transition{ctx: ctx, tx: tx, t: t}
	if err := tr.updateTask(); err != nil {
		return 0, err
	}
	var attemptID int64
	var started int
	if t.StartAttempt != nil {
		var err error
		if attemptID, started, err = tr.startAttempt(); err != nil {
			return 0, err
		}
	}
	var intent *intentOf
	if f := t.FinishAttempt; f != nil {
		var err error
		if intent, err = tr.finishAttempt(f); err != nil {
			return 0, err
		}
	}
	outcome, err := tr.amendAttempts()
	if err != nil {
		return 0, err
	}
	if err := s.insertEvent(ctx, tx, t.RunID, t.TaskID, t.Event, runmodel.TransitionDetail(t, started), t.At); err != nil {
		return 0, err
	}
	if intent != nil {
		// The intent's event follows the transition's; its sequence number
		// completes the record.
		if _, err := s.writeIntent(ctx, tx, t.RunID, t.TaskID, intent.id, intent.n, intent.rec, t.At); err != nil {
			return 0, err
		}
	}
	if outcome != nil {
		if err := s.writeOutcome(ctx, tx, t.RunID, t.TaskID, *outcome, t.At); err != nil {
			return 0, err
		}
	}
	return attemptID, nil
}

// transition is one transition being applied inside tx.
type transition struct {
	ctx context.Context
	tx  *sql.Tx
	t   runmodel.Transition
}

// exec runs a statement inside the transition's transaction.
func (tr *transition) exec(query string, args ...any) (sql.Result, error) {
	return tr.tx.ExecContext(tr.ctx, query, args...)
}

// attemptID is the id of the task's attempt n.
func (tr *transition) attemptID(n int) (int64, error) {
	var id int64
	err := tr.tx.QueryRowContext(tr.ctx, `SELECT id FROM task_attempts WHERE run_id = ? AND task_id = ? AND n = ?`,
		tr.t.RunID, tr.t.TaskID, n).Scan(&id)
	return id, err
}

// updateTask moves the task's row from t.From to t.To, failing with
// runmodel.ErrStateConflict if it is not in t.From, and sets what t says of
// the task: a refusal (or none), the next retry, an attempt started, the
// time waited for rate limits and its max_attempts.
func (tr *transition) updateTask() error {
	t := tr.t
	inc := 0
	if t.StartAttempt != nil {
		inc = 1
	}
	var refusal any // NULL: cleared with any transition without one
	if t.Task.Refusal != nil {
		b, err := json.Marshal(t.Task.Refusal)
		if err != nil {
			return err
		}
		refusal = string(b)
	}
	res, err := tr.exec(
		`UPDATE task_runs SET state = ?, attempts = attempts + ?, next_retry_at = ?, refusal = ?
		 WHERE run_id = ? AND task_id = ? AND state = ?`,
		string(t.To), inc, tsPtr(t.Task.NextRetryAt), refusal, t.RunID, t.TaskID, string(t.From))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("task %s/%s not in state %s: %w", t.RunID, t.TaskID, t.From, runmodel.ErrStateConflict)
	}
	if t.Task.ResetRateLimitWait || t.Task.RateLimitWaited != 0 {
		base := "rate_limit_waited_ms"
		if t.Task.ResetRateLimitWait {
			base = "0"
		}
		if _, err := tr.exec(`UPDATE task_runs SET rate_limit_waited_ms = `+base+` + ? WHERE run_id = ? AND task_id = ?`,
			t.Task.RateLimitWaited.Milliseconds(), t.RunID, t.TaskID); err != nil {
			return err
		}
	}
	if t.Task.MaxAttempts != nil {
		if _, err := tr.exec(`UPDATE task_runs SET max_attempts = ? WHERE run_id = ? AND task_id = ?`,
			*t.Task.MaxAttempts, t.RunID, t.TaskID); err != nil {
			return err
		}
	}
	return nil
}

// startAttempt inserts the attempt t starts, numbered by the task's
// attempts counter updateTask raised, with its inputs, and returns its id
// and number.
func (tr *transition) startAttempt() (id int64, n int, err error) {
	t, sa := tr.t, tr.t.StartAttempt
	if err := tr.tx.QueryRowContext(tr.ctx, `SELECT attempts FROM task_runs WHERE run_id = ? AND task_id = ?`, t.RunID, t.TaskID).Scan(&n); err != nil {
		return 0, 0, err
	}
	r, err := tr.exec(
		`INSERT INTO task_attempts(run_id, task_id, n, started_at, stdout_path, stderr_path, iteration, continued_session) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.RunID, t.TaskID, n, ts(t.At), sa.StdoutPath, sa.StderrPath, iteration(sa.Iteration),
		nullString(sa.ContinuedSession))
	if err != nil {
		return 0, 0, err
	}
	if id, err = r.LastInsertId(); err != nil {
		return 0, 0, err
	}
	if sa.RollbackEligible {
		// Written only when set, like the attempt's other optional
		// columns: NULL is not eligible, as for every attempt of an
		// older binary.
		if _, err := tr.exec(`UPDATE task_attempts SET rollback_eligible = 1 WHERE id = ?`, id); err != nil {
			return 0, 0, err
		}
	}
	if sa.RollbackFrom > 0 {
		// Written only when set, like the attempt's other optional
		// columns.
		if _, err := tr.exec(`UPDATE task_attempts SET rollback_from = ? WHERE id = ?`,
			sa.RollbackFrom, id); err != nil {
			return 0, 0, err
		}
	}
	for _, in := range sa.Inputs {
		if _, err := tr.exec(
			`INSERT INTO task_inputs(attempt_id, name, producer_attempt_id) VALUES (?, ?, ?)`,
			id, in.Name, in.ProducerAttemptID); err != nil {
			return 0, 0, err
		}
	}
	return id, n, nil
}

// finishAttempt records how attempt f.N ended, failing if it is not in
// progress, with what it left: its review, assumptions, artifacts and
// checks. It returns the interrupted attempt's rollback intent to write
// after the event, if any.
func (tr *transition) finishAttempt(f *runmodel.AttemptFinish) (*intentOf, error) {
	t := tr.t
	cols, err := finishColumns(f)
	if err != nil {
		return nil, err
	}
	res, err := tr.exec(
		`UPDATE task_attempts SET outcome = ?, exit_code = ?, finished_at = ?, error = ?, truncated = ?,
		 session_id = ?, cost_usd = ?, error_class = ?, verdict = ?, verdict_reason = ?, permission_denials = ?,
		 left_running = ?, write_violations = ?, result_check = ?, rate_limit_reset_at = ?, rate_limit_wait_until = ?,
		 tree_sha256 = ?, commit_sha = ?, commit_new = ?, usage = ?, cost_estimate_micros = ?
		 WHERE run_id = ? AND task_id = ? AND n = ? AND outcome IS NULL`,
		string(f.Outcome), cols.code, ts(t.At), f.Error, cols.trunc, cols.session, cols.cost, cols.class, cols.verdict, cols.reason,
		cols.denials, cols.left, cols.violations, cols.resultCheck,
		tsPtr(f.ResetAt), tsPtr(f.WaitUntil), nullString(f.TreeSHA256), nullString(f.CommitSHA), commitNew(f.CommitSHA, f.CommitNew),
		cols.usage, cols.estimate, t.RunID, t.TaskID, f.N)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, fmt.Errorf("attempt %s/%s#%d is not in progress", t.RunID, t.TaskID, f.N)
	}
	id, err := tr.attemptID(f.N)
	if err != nil {
		return nil, err
	}
	if cols.rollback != nil {
		if _, err := tr.exec(`UPDATE task_attempts SET rollback = ? WHERE id = ?`, cols.rollback, id); err != nil {
			return nil, err
		}
	}
	var intent *intentOf
	if r := f.InterruptedRollback; r != nil {
		intent = &intentOf{id: id, n: f.N, rec: *r}
	}
	if f.NotStarted {
		// Written only when set, like the attempt's other optional
		// columns.
		if _, err := tr.exec(`UPDATE task_attempts SET not_started = 1 WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	if f.Review != nil {
		if err := insertReview(tr.ctx, tr.tx, id, f.Review); err != nil {
			return nil, err
		}
	}
	if err := finishAssumptions(tr.ctx, tr.tx, t, id); err != nil {
		return nil, err
	}
	for _, a := range f.Artifacts {
		if _, err := tr.exec(`INSERT INTO artifacts(attempt_id, kind, path, size) VALUES (?, ?, ?, ?)`,
			id, a.Kind, a.Path, a.Size); err != nil {
			return nil, err
		}
	}
	if err := tr.insertChecks(id, f.Checks); err != nil {
		return nil, err
	}
	return intent, nil
}

// attemptCols are the column values of a finished attempt that are not
// written as they are.
type attemptCols struct {
	code, session, cost, class, verdict, reason, denials, violations, resultCheck, rollback any
	trunc, left                                                                             int
	usage, estimate                                                                         any
}

// finishColumns encodes f's columns.
func finishColumns(f *runmodel.AttemptFinish) (attemptCols, error) {
	var c attemptCols
	if f.ExitCode != nil {
		c.code = *f.ExitCode
	}
	if f.Truncated {
		c.trunc = 1
	}
	if f.LeftRunning {
		c.left = 1
	}
	if f.Rollback != nil {
		b, err := json.Marshal(f.Rollback)
		if err != nil {
			return c, err
		}
		c.rollback = string(b)
	}
	if f.ResultCheck != nil {
		b, err := json.Marshal(f.ResultCheck)
		if err != nil {
			return c, err
		}
		c.resultCheck = string(b)
	}
	if len(f.Violations) > 0 {
		b, err := json.Marshal(f.Violations)
		if err != nil {
			return c, err
		}
		c.violations = string(b)
	}
	if len(f.Denials) > 0 {
		b, err := json.Marshal(f.Denials)
		if err != nil {
			return c, err
		}
		c.denials = string(b)
	}
	if f.ErrorClass != "" {
		c.class = string(f.ErrorClass)
	}
	if f.Verdict != "" {
		c.verdict, c.reason = string(f.Verdict), f.VerdictReason
	}
	if f.SessionID != "" {
		c.session = f.SessionID
	}
	if f.CostUSD != nil {
		c.cost = *f.CostUSD
	}
	var err error
	c.usage, c.estimate, err = usageColumns(f.Usage, f.CostEstimateMicros)
	return c, err
}

// insertChecks stores the checks of attempt id.
func (tr *transition) insertChecks(id int64, cs []runmodel.CheckRecord) error {
	for _, c := range cs {
		var exit any
		if c.ExitCode != nil {
			exit = *c.ExitCode
		}
		if _, err := tr.exec(
			`INSERT INTO attempt_checks(attempt_id, n, name, command, outcome, exit_code, started_at, finished_at,
			 error, stdout_path, stderr_path) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, c.N, c.Name, c.Command, string(c.Outcome), exit, ts(c.StartedAt), ts(c.FinishedAt),
			c.Error, c.StdoutPath, c.StderrPath); err != nil {
			return err
		}
	}
	return nil
}

// amendAttempts applies what t changes of finished attempts: an anchor,
// outputs, an error class, a done_if probe, undecided assumptions and an
// interrupted attempt's rollback outcome, which it returns to write after
// the event.
func (tr *transition) amendAttempts() (*outcomeOf, error) {
	t := tr.t
	if a := t.Attempts.Anchor; a != nil {
		res, err := tr.exec(
			`UPDATE task_attempts SET commit_sha = COALESCE(?, commit_sha), commit_new = COALESCE(?, commit_new),
			 approved_tree_sha256 = COALESCE(?, approved_tree_sha256)
			 WHERE run_id = ? AND task_id = ? AND n = ? AND outcome IS NOT NULL`,
			nullString(a.CommitSHA), commitNew(a.CommitSHA, a.CommitNew), nullString(a.ApprovedTree), t.RunID, t.TaskID, a.N)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, fmt.Errorf("attempt %s/%s#%d is not finished", t.RunID, t.TaskID, a.N)
		}
	}
	if o := t.Attempts.Outputs; o != nil {
		if err := tr.insertOutputs(o); err != nil {
			return nil, err
		}
	}
	if c := t.Attempts.Class; c != nil {
		res, err := tr.exec(
			`UPDATE task_attempts SET error_class = ? WHERE run_id = ? AND task_id = ? AND n = ? AND outcome IS NOT NULL`,
			string(c.Class), t.RunID, t.TaskID, c.N)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, fmt.Errorf("attempt %s/%s#%d is not finished", t.RunID, t.TaskID, c.N)
		}
	}
	if p := t.Attempts.Probe; p != nil {
		if err := setProbe(tr.ctx, tr.tx, t.RunID, t.TaskID, *p); err != nil {
			return nil, err
		}
	}
	if t.Task.UndecideAssumptions {
		if _, err := tr.exec(
			`UPDATE task_assumptions SET state = ? WHERE run_id = ? AND task_id = ? AND state = ?`,
			string(runmodel.AssumptionUndecided), t.RunID, t.TaskID, string(runmodel.AssumptionOpen)); err != nil {
			return nil, err
		}
	}
	if o := t.Attempts.RollbackOutcome; o != nil {
		stored, id, err := interruptedRollback(tr.ctx, tr.tx, t.RunID, t.TaskID, o.N)
		if err != nil {
			return nil, err
		}
		return &outcomeOf{id: id, o: *o, stored: stored}, nil
	}
	return nil, nil
}

// insertOutputs stores the outputs of attempt o.N.
func (tr *transition) insertOutputs(o *runmodel.AttemptOutputs) error {
	t := tr.t
	id, err := tr.attemptID(o.N)
	if err != nil {
		return fmt.Errorf("outputs of attempt %s/%s#%d: %w", t.RunID, t.TaskID, o.N, err)
	}
	for _, r := range o.Records {
		var js any
		if r.JSON != "" {
			js = r.JSON
		}
		if _, err := tr.exec(
			`INSERT INTO task_outputs(attempt_id, name, kind, path, size, sha256, json) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, r.Name, r.Kind, r.Path, r.Size, r.SHA256, js); err != nil {
			return err
		}
	}
	return nil
}

// insertReview stores the review of attempt id within tx.
func insertReview(ctx context.Context, tx *sql.Tx, id int64, r *runmodel.ReviewRecord) error {
	var exit, class, verdict, cost, finished, violations any
	if r.ExitCode != nil {
		exit = *r.ExitCode
	}
	if r.ErrorClass != "" {
		class = string(r.ErrorClass)
	}
	if r.Verdict != "" {
		verdict = string(r.Verdict)
	}
	if r.CostUSD != nil {
		cost = *r.CostUSD
	}
	if !r.FinishedAt.IsZero() {
		finished = ts(r.FinishedAt)
	}
	if len(r.Violations) > 0 {
		b, err := json.Marshal(r.Violations)
		if err != nil {
			return err
		}
		violations = string(b)
	}
	// A record without a base keeps the base columns NULL.
	var baseAttempt, baseTree, attemptChanged, between any
	if r.BaseAttempt > 0 {
		baseAttempt, baseTree, attemptChanged = r.BaseAttempt, r.BaseTreeSHA256, r.AttemptChangedPaths
		if r.BetweenChangedPaths != nil {
			between = *r.BetweenChangedPaths
		}
	}
	usage, estimate, err := usageColumns(r.Usage, r.CostEstimateMicros)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO attempt_reviews(attempt_id, runner, model, outcome, exit_code, error, error_class, verdict, reason,
		 session_id, cost_usd, started_at, finished_at, tree_sha256, diff_path, diff_bytes, changed_paths, prompt_path,
		 stdout_path, stderr_path, reply_path, violations, base_attempt, base_tree_sha256, attempt_changed_paths,
		 between_changed_paths, usage, cost_estimate_micros) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, r.Runner, nullString(r.Model), string(r.Outcome), exit, r.Error, class, verdict, nullString(r.Reason),
		nullString(r.SessionID), cost, ts(r.StartedAt), finished, r.TreeSHA256, nullString(r.DiffPath), r.DiffBytes,
		r.ChangedPaths, nullString(r.PromptPath), nullString(r.StdoutPath), nullString(r.StderrPath),
		nullString(r.ReplyPath), violations, baseAttempt, baseTree, attemptChanged, between, usage, estimate); err != nil {
		return fmt.Errorf("store review: %w", err)
	}
	return nil
}

// intentOf and outcomeOf carry an interrupted rollback's intent and
// outcome to the end of a transition, whose event they follow.
type intentOf struct {
	id  int64
	n   int
	rec runmodel.RollbackRecord
}

type outcomeOf struct {
	id     int64
	o      runmodel.RollbackOutcome
	stored *runmodel.RollbackRecord
}

// interruptedRollback reads the interrupted rollback record of the task's
// finished attempt n, nil when none, and the attempt's id.
func interruptedRollback(ctx context.Context, tx *sql.Tx, runID, taskID string, n int) (*runmodel.RollbackRecord, int64, error) {
	var id int64
	var outcome, rec sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, outcome, interrupted_rollback FROM task_attempts WHERE run_id = ? AND task_id = ? AND n = ?`,
		runID, taskID, n).Scan(&id, &outcome, &rec)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, fmt.Errorf("attempt %s/%s#%d does not exist", runID, taskID, n)
	}
	if err != nil {
		return nil, 0, err
	}
	if !outcome.Valid {
		return nil, 0, fmt.Errorf("attempt %s/%s#%d is not finished", runID, taskID, n)
	}
	if !rec.Valid {
		return nil, id, nil
	}
	var r runmodel.RollbackRecord
	if err := json.Unmarshal([]byte(rec.String), &r); err != nil {
		return nil, 0, fmt.Errorf("attempt %s/%s#%d: interrupted_rollback: %w", runID, taskID, n, err)
	}
	return &r, id, nil
}

// writeIntent stores rec as attempt id's interrupted rollback, appends its
// task.rollback_intent event and stores the event's sequence number in the
// record.
func (s *Store) writeIntent(ctx context.Context, tx *sql.Tx, runID, taskID string, id int64, n int, rec runmodel.RollbackRecord, at time.Time) (int64, error) {
	if rec.Outcome != "" || rec.IntentSeq != 0 {
		return 0, fmt.Errorf("attempt %s/%s#%d: a rollback intent cannot carry an outcome", runID, taskID, n)
	}
	seq, err := s.insertEventSeq(ctx, tx, runID, taskID, runmodel.EventRollbackIntent, runmodel.RollbackIntentDetail(n, rec), at)
	if err != nil {
		return 0, err
	}
	rec.IntentSeq = seq
	b, err := json.Marshal(rec)
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE task_attempts SET interrupted_rollback = ? WHERE id = ? AND interrupted_rollback IS NULL`, string(b), id)
	if err != nil {
		return 0, err
	}
	if k, _ := res.RowsAffected(); k != 1 {
		return 0, fmt.Errorf("attempt %s/%s#%d already has a rollback intent", runID, taskID, n)
	}
	return seq, nil
}

// writeOutcome ends an interrupted rollback: one outcome per
// intent, and without an intent only an abandonment.
func (s *Store) writeOutcome(ctx context.Context, tx *sql.Tx, runID, taskID string, o outcomeOf, at time.Time) error {
	n := o.o.N
	switch {
	case o.stored != nil && o.stored.Outcome != "":
		return fmt.Errorf("attempt %s/%s#%d: its rollback already ended (%s)", runID, taskID, n, o.stored.Outcome)
	case o.stored == nil && o.o.Event != runmodel.EventRollbackAbandoned:
		return fmt.Errorf("attempt %s/%s#%d: %s without a rollback intent", runID, taskID, n, o.o.Event)
	}
	switch o.o.Event {
	case runmodel.EventRolledBack, runmodel.EventRollbackFailed, runmodel.EventRollbackAbandoned:
	default:
		return fmt.Errorf("attempt %s/%s#%d: %q is not a rollback outcome", runID, taskID, n, o.o.Event)
	}
	rec := o.o.Record
	rec.IntentSeq = 0
	if o.stored != nil {
		rec.IntentSeq = o.stored.IntentSeq
	}
	if rec.Outcome == "" {
		return fmt.Errorf("attempt %s/%s#%d: rollback outcome without its record's outcome", runID, taskID, n)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET interrupted_rollback = ? WHERE id = ?`, string(b), o.id); err != nil {
		return err
	}
	return s.insertEvent(ctx, tx, runID, taskID, o.o.Event, runmodel.RollbackOutcomeDetail(o.o, rec.IntentSeq), at)
}

// RecordRollbackIntent implements engine.Store.
func (s *Store) RecordRollbackIntent(ctx context.Context, runID, taskID string, n int, rec runmodel.RollbackRecord, at time.Time) (int64, error) {
	var seq int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		_, id, err := interruptedRollback(ctx, tx, runID, taskID, n)
		if err != nil {
			return err
		}
		seq, err = s.writeIntent(ctx, tx, runID, taskID, id, n, rec, at)
		return err
	})
	return seq, err
}
