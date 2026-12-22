package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// ErrIntentOpen is returned when a lane step would open a second intent in
// a run (at most one lane is being moved at a time).
var ErrIntentOpen = errors.New("the run already has an open merge intent")

// RecordLaneStep implements engine.Store: the task's transition, the
// lane's row, the run's expected tree and halt and every event of the
// step, in one transaction.
func (s *Store) RecordLaneStep(ctx context.Context, step runmodel.LaneStep) (int64, error) {
	if t := step.Transition; t != nil {
		if t.RunID != step.RunID {
			return 0, fmt.Errorf("lane step of run %s carries a transition of run %s", step.RunID, t.RunID)
		}
		// A lane's attempt finishes with its lane commit while its task
		// stays Running until the integration: Running ->
		// Running is allowed here, and only with the lane's row.
		hold := t.From == runmodel.Running && t.To == runmodel.Running && step.Lane != nil
		if !hold && !runmodel.CanTransition(t.From, t.To) {
			return 0, fmt.Errorf("task %s/%s: transition %s -> %s is not allowed", t.RunID, t.TaskID, t.From, t.To)
		}
	}
	if l := step.Lane; l != nil && (l.RunID != step.RunID || l.TaskID == "" || l.Generation < 1 || l.State == "") {
		return 0, fmt.Errorf("lane step of run %s: incomplete lane %s/%s#%d (%q)", step.RunID, l.RunID, l.TaskID, l.Generation, l.State)
	}
	var attemptID int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var halt sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT halt FROM workflow_runs WHERE id = ?`, step.RunID).Scan(&halt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("run %q: %w", step.RunID, runmodel.ErrNotFound)
			}
			return err
		}
		if t := step.Transition; t != nil {
			id, err := s.transitionTx(ctx, tx, *t)
			if err != nil {
				return err
			}
			attemptID = id
		}
		if l := step.Lane; l != nil {
			if err := putLane(ctx, tx, *l); err != nil {
				return err
			}
		}
		for _, ev := range step.Events {
			if err := s.insertEvent(ctx, tx, step.RunID, ev.TaskID, ev.Type, ev.Detail, step.At); err != nil {
				return err
			}
		}
		if e := step.Tree; e != nil {
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET tree_expected = ? WHERE id = ?`, string(b), step.RunID); err != nil {
				return err
			}
			if err := s.insertEvent(ctx, tx, step.RunID, "", runmodel.EventTreeExpected,
				runmodel.TreeExpectedDetail(*e), step.At); err != nil {
				return err
			}
		}
		if step.ClearHalt && halt.Valid {
			var h runmodel.Halt
			if err := json.Unmarshal([]byte(halt.String), &h); err != nil {
				return fmt.Errorf("run %s: unreadable halt: %w", step.RunID, err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET halt = NULL WHERE id = ?`, step.RunID); err != nil {
				return err
			}
			if err := s.insertEvent(ctx, tx, step.RunID, h.Task, runmodel.EventHaltCleared,
				runmodel.HaltDetail(h), step.At); err != nil {
				return err
			}
			halt = sql.NullString{}
		}
		// A halt keeps its first cause.
		if h := step.Halt; h != nil && !halt.Valid {
			rec := *h
			rec.At = step.At.UTC()
			b, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET halt = ? WHERE id = ?`, string(b), step.RunID); err != nil {
				return err
			}
			if err := s.insertEvent(ctx, tx, step.RunID, h.Task, runmodel.EventHalted,
				runmodel.HaltDetail(*h), step.At); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return attemptID, nil
}

// putLane inserts or replaces the row of one generation of a lane.
func putLane(ctx context.Context, tx *sql.Tx, l runmodel.LaneRecord) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO lanes (run_id, task_id, generation, state, record) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (run_id, task_id, generation) DO UPDATE SET state = excluded.state, record = excluded.record`,
		l.RunID, l.TaskID, l.Generation, string(l.State), string(b))
	if err != nil && l.State == runmodel.LaneIntended && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("lane %s/%s#%d: %w", l.RunID, l.TaskID, l.Generation, ErrIntentOpen)
	}
	return err
}

// Lanes implements engine.Store.
func (s runQueries) Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, generation, state, record FROM lanes WHERE run_id = ? ORDER BY task_id, generation`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.LaneRecord
	for rows.Next() {
		var task, state, rec string
		var gen int
		if err := rows.Scan(&task, &gen, &state, &rec); err != nil {
			return nil, err
		}
		var l runmodel.LaneRecord
		if err := json.Unmarshal([]byte(rec), &l); err != nil {
			return nil, fmt.Errorf("lane %s/%s#%d: unreadable record: %w", runID, task, gen, err)
		}
		l.RunID, l.TaskID, l.Generation, l.State = runID, task, gen, runmodel.LaneState(state)
		out = append(out, l)
	}
	return out, rows.Err()
}
