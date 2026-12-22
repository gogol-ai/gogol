package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const attemptColumns = `id, task_id, n, outcome, exit_code, started_at, finished_at, error, truncated, stdout_path, stderr_path, pgid, proc_start, session_id, cost_usd, error_class, verdict, verdict_reason, permission_denials, proc_marker, left_running, iteration, continued_session, write_violations, result_check, rate_limit_reset_at, rate_limit_wait_until, tree_sha256, commit_sha, commit_new, approved_tree_sha256, rollback_from, rollback, usage, cost_estimate_micros, wait_cause, assumptions_reported, review_assumptions_reported, assumptions_check, probe, not_started, judgement, rollback_eligible, interrupted_rollback`

// usageColumns encodes an attempt's or review's token usage and estimate
// for storage: JSON with a key per known kind, NULL when the usage
// is unknown, and the estimate in micro-USD, NULL when there is none.
func usageColumns(u *executor.Usage, estimate *int64) (usage, micros any, err error) {
	if u != nil {
		b, err := json.Marshal(u)
		if err != nil {
			return nil, nil, err
		}
		usage = string(b)
	}
	if estimate != nil {
		micros = *estimate
	}
	return usage, micros, nil
}

// readUsage decodes the usage and estimate columns; NULL (also every row
// from before migration 24) is unknown usage and no estimate.
func readUsage(usage sql.NullString, estimate sql.NullInt64) (*executor.Usage, *int64, error) {
	var u *executor.Usage
	if usage.Valid {
		u = &executor.Usage{}
		if err := json.Unmarshal([]byte(usage.String), u); err != nil {
			return nil, nil, fmt.Errorf("usage: %w", err)
		}
	}
	var e *int64
	if estimate.Valid {
		v := estimate.Int64
		e = &v
	}
	return u, e, nil
}

// nullString stores "" as NULL.
func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// commitNew stores whether gogol made an attempt's run commit: NULL
// without a commit.
func commitNew(sha string, made bool) any {
	switch {
	case sha == "":
		return nil
	case made:
		return 1
	}
	return 0
}

// iteration stores an attempt's iteration; 0 (not set) is iteration 1.
func iteration(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// Attempts returns the attempts of a task in order.
func (s runQueries) Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error) {
	return s.queryAttempts(ctx, `SELECT `+attemptColumns+` FROM task_attempts WHERE run_id = ? AND task_id = ? ORDER BY n`, runID, taskID)
}

// OpenAttempts implements engine.Store.
func (s *Store) OpenAttempts(ctx context.Context, runID string) ([]runmodel.AttemptRecord, error) {
	return s.queryAttempts(ctx, `SELECT `+attemptColumns+` FROM task_attempts WHERE run_id = ? AND outcome IS NULL ORDER BY id`, runID)
}

func (s runQueries) queryAttempts(ctx context.Context, query string, args ...any) ([]runmodel.AttemptRecord, error) {
	runID := args[0].(string)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.AttemptRecord
	for rows.Next() {
		a := runmodel.AttemptRecord{RunID: runID}
		var outcome, procStart, session, class, verdict, reason, denials, marker sql.NullString
		var cost sql.NullFloat64
		var exit, pgid sql.NullInt64
		var started string
		var finished sql.NullString
		var trunc, left int
		var iter sql.NullInt64
		var continued, violations, resultCheck, resetAt, waitUntil, tree, commit, approvedTree sql.NullString
		var commitNew, rollbackFrom sql.NullInt64
		var rollback, usage sql.NullString
		var estimate sql.NullInt64
		var waitCause, assumptionsCheck sql.NullString
		var reported, reviewReported sql.NullInt64
		var probe sql.NullString
		var notStarted int
		var judgement, interrupted sql.NullString
		var eligible sql.NullInt64
		if err := rows.Scan(&a.ID, &a.TaskID, &a.N, &outcome, &exit, &started, &finished, &a.Error, &trunc,
			&a.StdoutPath, &a.StderrPath, &pgid, &procStart, &session, &cost, &class, &verdict, &reason, &denials, &marker, &left, &iter, &continued, &violations, &resultCheck,
			&resetAt, &waitUntil, &tree, &commit, &commitNew, &approvedTree, &rollbackFrom, &rollback, &usage, &estimate,
			&waitCause, &reported, &reviewReported, &assumptionsCheck, &probe, &notStarted, &judgement, &eligible, &interrupted); err != nil {
			return nil, err
		}
		a.NotStarted = notStarted != 0
		a.Judgement = judgement.String
		if eligible.Valid {
			v := eligible.Int64 != 0
			a.RollbackEligible = &v
		}
		if interrupted.Valid {
			a.InterruptedRollback = &runmodel.RollbackRecord{}
			if err := json.Unmarshal([]byte(interrupted.String), a.InterruptedRollback); err != nil {
				return nil, fmt.Errorf("attempt %d: interrupted_rollback: %w", a.ID, err)
			}
		}
		if probe.Valid {
			a.Probe = &runmodel.ProbeRecord{}
			if err := json.Unmarshal([]byte(probe.String), a.Probe); err != nil {
				return nil, fmt.Errorf("attempt %d: probe: %w", a.ID, err)
			}
		}
		a.WaitCause = waitCause.String
		a.AssumptionsReported, a.ReviewAssumptionsReported = intPtr(reported), intPtr(reviewReported)
		if assumptionsCheck.Valid {
			a.AssumptionsCheck = &runmodel.AssumptionsCheck{}
			if err := json.Unmarshal([]byte(assumptionsCheck.String), a.AssumptionsCheck); err != nil {
				return nil, fmt.Errorf("attempt %d: assumptions_check: %w", a.ID, err)
			}
		}
		if a.Usage, a.CostEstimateMicros, err = readUsage(usage, estimate); err != nil {
			return nil, fmt.Errorf("attempt %d: %w", a.ID, err)
		}
		a.RollbackFrom = int(rollbackFrom.Int64)
		if rollback.Valid {
			a.Rollback = &runmodel.RollbackRecord{}
			if err := json.Unmarshal([]byte(rollback.String), a.Rollback); err != nil {
				return nil, fmt.Errorf("attempt %d: rollback: %w", a.ID, err)
			}
		}
		a.TreeSHA256, a.CommitSHA, a.ApprovedTreeSHA256 = tree.String, commit.String, approvedTree.String
		a.CommitNew = commitNew.Valid && commitNew.Int64 != 0
		if a.ResetAt, err = parseTSPtr(resetAt); err != nil {
			return nil, err
		}
		if a.WaitUntil, err = parseTSPtr(waitUntil); err != nil {
			return nil, err
		}
		a.LeftRunning = left != 0
		a.ContinuedSession = continued.String
		a.Iteration = 1
		if iter.Valid && iter.Int64 > 0 {
			a.Iteration = int(iter.Int64)
		}
		a.Outcome = executor.Outcome(outcome.String)
		if exit.Valid {
			c := int(exit.Int64)
			a.ExitCode = &c
		}
		a.PGID, a.ProcStart, a.ProcMarker = int(pgid.Int64), procStart.String, marker.String
		a.Truncated = trunc != 0
		a.SessionID = session.String
		a.ErrorClass = executor.ErrorClass(class.String)
		a.Verdict, a.VerdictReason = runmodel.Verdict(verdict.String), reason.String
		if cost.Valid {
			c := cost.Float64
			a.CostUSD = &c
		}
		if violations.Valid {
			if err := json.Unmarshal([]byte(violations.String), &a.Violations); err != nil {
				return nil, fmt.Errorf("attempt %d: write_violations: %w", a.ID, err)
			}
		}
		if resultCheck.Valid {
			a.ResultCheck = &runmodel.ResultCheck{}
			if err := json.Unmarshal([]byte(resultCheck.String), a.ResultCheck); err != nil {
				return nil, fmt.Errorf("attempt %d: result_check: %w", a.ID, err)
			}
		}
		if denials.Valid {
			if err := json.Unmarshal([]byte(denials.String), &a.Denials); err != nil {
				return nil, fmt.Errorf("attempt %d: permission_denials: %w", a.ID, err)
			}
		}
		if a.StartedAt, err = parseTS(started); err != nil {
			return nil, err
		}
		if a.FinishedAt, err = parseTSPtr(finished); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// One pooled connection: the rows are closed before the reviews are read.
	rows.Close()
	for i := range out {
		r, err := s.review(ctx, out[i].ID)
		if err != nil {
			return nil, fmt.Errorf("attempt %d: review: %w", out[i].ID, err)
		}
		out[i].Review = r
	}
	return out, nil
}

// intPtr reads a nullable integer column.
func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

// review reads the review of an attempt; nil when it has none.
func (s runQueries) review(ctx context.Context, attemptID int64) (*runmodel.ReviewRecord, error) {
	var r runmodel.ReviewRecord
	var model, class, verdict, reason, session, finished, diff, prompt, stdout, stderr, reply, violations sql.NullString
	var exit, baseAttempt, attemptChanged, between sql.NullInt64
	var baseTree, usage sql.NullString
	var estimate sql.NullInt64
	var cost sql.NullFloat64
	var outcome, started string
	err := s.db.QueryRowContext(ctx,
		`SELECT runner, model, outcome, exit_code, error, error_class, verdict, reason, session_id, cost_usd,
		 started_at, finished_at, tree_sha256, diff_path, diff_bytes, changed_paths, prompt_path, stdout_path,
		 stderr_path, reply_path, violations, base_attempt, base_tree_sha256, attempt_changed_paths,
		 between_changed_paths, usage, cost_estimate_micros FROM attempt_reviews WHERE attempt_id = ?`, attemptID).Scan(
		&r.Runner, &model, &outcome, &exit, &r.Error, &class, &verdict, &reason, &session, &cost,
		&started, &finished, &r.TreeSHA256, &diff, &r.DiffBytes, &r.ChangedPaths, &prompt, &stdout,
		&stderr, &reply, &violations, &baseAttempt, &baseTree, &attemptChanged, &between, &usage, &estimate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.Usage, r.CostEstimateMicros, err = readUsage(usage, estimate); err != nil {
		return nil, err
	}
	r.Model, r.Outcome, r.ErrorClass = model.String, executor.Outcome(outcome), executor.ErrorClass(class.String)
	r.Verdict, r.Reason, r.SessionID = runmodel.Verdict(verdict.String), reason.String, session.String
	r.DiffPath, r.PromptPath, r.StdoutPath, r.StderrPath, r.ReplyPath = diff.String, prompt.String, stdout.String, stderr.String, reply.String
	if exit.Valid {
		c := int(exit.Int64)
		r.ExitCode = &c
	}
	if cost.Valid {
		c := cost.Float64
		r.CostUSD = &c
	}
	// NULL base columns: a review recorded before bases were stored, whose
	// diff was against its own attempt's start.
	r.BaseAttempt, r.BaseTreeSHA256, r.AttemptChangedPaths = int(baseAttempt.Int64), baseTree.String, int(attemptChanged.Int64)
	if between.Valid {
		n := int(between.Int64)
		r.BetweenChangedPaths = &n
	}
	if r.StartedAt, err = parseTS(started); err != nil {
		return nil, err
	}
	if fin, err := parseTSPtr(finished); err != nil {
		return nil, err
	} else if fin != nil {
		r.FinishedAt = *fin
	}
	if violations.Valid {
		if err := json.Unmarshal([]byte(violations.String), &r.Violations); err != nil {
			return nil, fmt.Errorf("violations: %w", err)
		}
	}
	return &r, nil
}

// Checks returns the checks recorded for an attempt, in order.
func (s runQueries) Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT n, name, command, outcome, exit_code, started_at, finished_at, error, stdout_path, stderr_path
		 FROM attempt_checks WHERE attempt_id = ? ORDER BY n`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.CheckRecord
	for rows.Next() {
		var c runmodel.CheckRecord
		var outcome, started, finished string
		var exit sql.NullInt64
		if err := rows.Scan(&c.N, &c.Name, &c.Command, &outcome, &exit, &started, &finished, &c.Error,
			&c.StdoutPath, &c.StderrPath); err != nil {
			return nil, err
		}
		c.Outcome = executor.Outcome(outcome)
		if exit.Valid {
			code := int(exit.Int64)
			c.ExitCode = &code
		}
		if c.StartedAt, err = parseTS(started); err != nil {
			return nil, err
		}
		if c.FinishedAt, err = parseTS(finished); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Artifacts returns the artifacts recorded for an attempt, in insertion order.
func (s *Store) Artifacts(ctx context.Context, attemptID int64) ([]runmodel.ArtifactRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, path, size FROM artifacts WHERE attempt_id = ? ORDER BY id`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.ArtifactRecord
	for rows.Next() {
		var a runmodel.ArtifactRecord
		if err := rows.Scan(&a.Kind, &a.Path, &a.Size); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Outputs implements engine.Store.
func (s *Store) Outputs(ctx context.Context, attemptID int64) ([]runmodel.OutputRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, kind, path, size, sha256, json FROM task_outputs WHERE attempt_id = ? ORDER BY id`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.OutputRecord
	for rows.Next() {
		var r runmodel.OutputRecord
		var js sql.NullString
		if err := rows.Scan(&r.Name, &r.Kind, &r.Path, &r.Size, &r.SHA256, &js); err != nil {
			return nil, err
		}
		r.JSON = js.String
		out = append(out, r)
	}
	return out, rows.Err()
}

// Inputs implements engine.Store.
func (s *Store) Inputs(ctx context.Context, attemptID int64) ([]runmodel.InputRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT i.name, p.task_id, p.n, p.id FROM task_inputs i JOIN task_attempts p ON p.id = i.producer_attempt_id
		 WHERE i.attempt_id = ? ORDER BY i.name`, attemptID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.InputRecord
	for rows.Next() {
		var r runmodel.InputRecord
		if err := rows.Scan(&r.Name, &r.ProducerTask, &r.ProducerAttempt, &r.ProducerAttemptID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestOutputs implements engine.Store. An attempt that waited for a
// decision on its assumptions counts only once they were all accepted: the
// task then succeeded by it.
func (s *Store) LatestOutputs(ctx context.Context, runID, taskID string) (runmodel.LatestOutputs, bool, error) {
	var lo runmodel.LatestOutputs
	err := s.db.QueryRowContext(ctx,
		`SELECT a.id, a.n FROM task_attempts a
		 WHERE a.run_id = ? AND a.task_id = ? AND EXISTS (SELECT 1 FROM task_outputs o WHERE o.attempt_id = a.id)
		   AND NOT EXISTS (SELECT 1 FROM task_assumptions x WHERE x.run_id = a.run_id AND x.task_id = a.task_id
		                   AND x.attempt = a.n AND x.state IN ('open', 'rejected', 'undecided'))
		 ORDER BY a.n DESC LIMIT 1`, runID, taskID).Scan(&lo.AttemptID, &lo.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return runmodel.LatestOutputs{}, false, nil
	}
	if err != nil {
		return runmodel.LatestOutputs{}, false, err
	}
	if lo.Records, err = s.Outputs(ctx, lo.AttemptID); err != nil {
		return runmodel.LatestOutputs{}, false, err
	}
	return lo, true, nil
}

// SetAttemptProcess implements engine.Store.
func (s *Store) SetAttemptProcess(ctx context.Context, attemptID int64, pgid int, start, marker string) error {
	var m any
	if marker != "" {
		m = marker
	}
	res, err := s.db.ExecContext(ctx, `UPDATE task_attempts SET pgid = ?, proc_start = ?, proc_marker = ? WHERE id = ?`, pgid, start, m, attemptID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("attempt %d not found", attemptID)
	}
	return nil
}

// setProbe stores p as the probe record of a finished attempt.
func setProbe(ctx context.Context, tx *sql.Tx, runID, taskID string, p runmodel.AttemptProbe) error {
	b, err := json.Marshal(p.Record)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE task_attempts SET probe = ? WHERE run_id = ? AND task_id = ? AND n = ? AND outcome IS NOT NULL`,
		string(b), runID, taskID, p.N)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("attempt %s/%s#%d is not finished", runID, taskID, p.N)
	}
	return nil
}

// RecordProbe implements engine.Store: the probe record of a finished
// attempt and its task.probed event in one transaction; the task's row is
// not touched.
func (s *Store) RecordProbe(ctx context.Context, runID, taskID string, p runmodel.AttemptProbe, detail map[string]any, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := setProbe(ctx, tx, runID, taskID, p); err != nil {
			return err
		}
		return s.insertEvent(ctx, tx, runID, taskID, runmodel.EventProbed, detail, at)
	})
}

// RecordJudgement implements engine.Store: the judgement of an open
// attempt and its task.judged event in one transaction; the task's row is
// not touched.
func (s *Store) RecordJudgement(ctx context.Context, runID, taskID string, n int, record string, detail map[string]any, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE task_attempts SET judgement = ? WHERE run_id = ? AND task_id = ? AND n = ? AND outcome IS NULL AND judgement IS NULL`,
			record, runID, taskID, n)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k != 1 {
			return fmt.Errorf("attempt %s/%s#%d is not open or is already judged", runID, taskID, n)
		}
		return s.insertEvent(ctx, tx, runID, taskID, runmodel.EventJudged, detail, at)
	})
}
