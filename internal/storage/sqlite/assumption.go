package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// finishAssumptions stores what an attempt's end says about assumptions: the
// cause of its wait, the reports' counts, the finding of
// the worker's list, and a row per reported assumption. Columns are written
// only when set, like the attempt's other optional columns.
func finishAssumptions(ctx context.Context, tx *sql.Tx, t runmodel.Transition, id int64) error {
	f := t.FinishAttempt
	if f.WaitCause != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET wait_cause = ? WHERE id = ?`, f.WaitCause, id); err != nil {
			return err
		}
	}
	if c := f.AssumptionsCheck; c != nil {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET assumptions_check = ? WHERE id = ?`, string(b), id); err != nil {
			return err
		}
	}
	state := f.AssumptionsState
	if state == "" {
		state = runmodel.AssumptionRecord
	}
	for _, r := range []struct {
		report         *runmodel.AssumptionReport
		source, column string
	}{
		{f.Assumptions, runmodel.AssumptionWorker, "assumptions_reported"},
		{f.ReviewAssumptions, runmodel.AssumptionReviewer, "review_assumptions_reported"},
	} {
		if r.report == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_attempts SET `+r.column+` = ? WHERE id = ?`, len(r.report.Entries), id); err != nil {
			return err
		}
		for _, a := range r.report.Assumptions(r.source, f.N) {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO task_assumptions(run_id, task_id, attempt, id, source, position, decision, reason, impact, sha256, state)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				t.RunID, t.TaskID, a.Attempt, a.ID, a.Source, a.Position, a.Decision, a.Reason, a.Impact, a.SHA256, string(state)); err != nil {
				return fmt.Errorf("assumption %s of %s/%s: %w", a.ID, t.RunID, t.TaskID, err)
			}
		}
	}
	return nil
}

// Assumptions implements engine.Store.
func (s runQueries) Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error) {
	// 'worker' sorts after 'reviewer': descending puts the worker's first.
	rows, err := s.db.QueryContext(ctx,
		`SELECT attempt, id, source, position, decision, reason, impact, sha256, state, answer, decided_at
		 FROM task_assumptions WHERE run_id = ? AND task_id = ? ORDER BY attempt, source DESC, position`, runID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.Assumption
	for rows.Next() {
		a := runmodel.Assumption{RunID: runID, TaskID: taskID}
		var state string
		var decided sql.NullString
		if err := rows.Scan(&a.Attempt, &a.ID, &a.Source, &a.Position, &a.Decision, &a.Reason, &a.Impact, &a.SHA256, &state, &a.Answer, &decided); err != nil {
			return nil, err
		}
		a.State = runmodel.AssumptionState(state)
		if a.DecidedAt, err = parseTSPtr(decided); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DecideAssumptions implements engine.Store.
func (s *Store) DecideAssumptions(ctx context.Context, batch []runmodel.AssumptionDecisions) error {
	if len(batch) == 0 {
		return nil
	}
	for _, b := range batch {
		if !runmodel.CanTransition(b.Then.From, b.Then.To) {
			return fmt.Errorf("task %s/%s: transition %s -> %s is not allowed", b.Then.RunID, b.Then.TaskID, b.Then.From, b.Then.To)
		}
		// The transition is what the decisions mean, whoever calls.
		if len(b.Decisions) == 0 || b.Then.From != runmodel.NeedsHuman || b.Then.To != runmodel.DecidedState(b.Decisions) {
			return fmt.Errorf("task %s/%s: %d decisions on assumptions do not go with the transition %s -> %s", b.Then.RunID, b.Then.TaskID,
				len(b.Decisions), b.Then.From, b.Then.To)
		}
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, b := range batch {
			run, task := b.Then.RunID, b.Then.TaskID
			for _, d := range b.Decisions {
				state := runmodel.AssumptionRejected
				if d.Accept {
					state = runmodel.AssumptionAccepted
				}
				res, err := tx.ExecContext(ctx,
					`UPDATE task_assumptions SET state = ?, answer = ?, decided_at = ?
					 WHERE run_id = ? AND task_id = ? AND id = ? AND state = ?`,
					string(state), d.Answer, ts(b.Then.At), run, task, d.ID, string(runmodel.AssumptionOpen))
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return fmt.Errorf("assumption %s of %s/%s is not open: %w", d.ID, run, task, runmodel.ErrStateConflict)
				}
			}
			var open int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_assumptions WHERE run_id = ? AND task_id = ? AND state = ?`,
				run, task, string(runmodel.AssumptionOpen)).Scan(&open); err != nil {
				return err
			}
			if open != 0 {
				return fmt.Errorf("%d assumptions of %s/%s are left undecided: %w", open, run, task, runmodel.ErrStateConflict)
			}
			if err := s.insertEvent(ctx, tx, run, task, "task.assumptions_decided", b.Decided, b.Then.At); err != nil {
				return err
			}
			if _, err := s.transitionTx(ctx, tx, b.Then); err != nil {
				return err
			}
		}
		return nil
	})
}
