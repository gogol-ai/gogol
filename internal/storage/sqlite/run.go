package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// CreateRun implements engine.Store.
func (s *Store) CreateRun(ctx context.Context, r runmodel.NewRun) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO workflow_snapshots(sha256, definition) VALUES (?, ?)`, r.SHA256, string(r.Snapshot)); err != nil {
			return err
		}
		var snapID int64
		var def string
		if err := tx.QueryRowContext(ctx, `SELECT id, definition FROM workflow_snapshots WHERE sha256 = ?`, r.SHA256).Scan(&snapID, &def); err != nil {
			return err
		}
		if def != string(r.Snapshot) {
			// Snapshots are shared by hash: one changed after it was stored
			// must not be what this run executes.
			return fmt.Errorf("stored workflow snapshot %s does not match its hash; the state database was changed outside gogol", r.SHA256)
		}
		var root, branch, base any // NULL without a worktree
		if r.Worktree != nil {
			root, branch, base = r.Worktree.Root, r.Worktree.Branch, r.Worktree.BaseCommit
		}
		// The row is the claim on the id: of two commands given the same
		// id (gogol run --run-id) one finds it taken, inside the write
		// transaction.
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_runs WHERE id = ?`, r.ID).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("run %s: %w", r.ID, runmodel.ErrRunExists)
		}
		commits := 0
		if r.RunCommits {
			commits = 1
		}
		var replay any // NULL for a real run
		if r.Replay != nil {
			b, err := json.Marshal(r.Replay)
			if err != nil {
				return err
			}
			replay = string(b)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO workflow_runs(id, workflow_name, snapshot_id, workdir, worktree_root, worktree_branch, base_commit, status, created_at, run_commits, replay) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Name, snapID, r.WorkDir, root, branch, base, string(runmodel.RunRunning), ts(r.At), commits, replay); err != nil {
			return err
		}
		for _, id := range r.TaskIDs {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO task_runs(run_id, task_id, state) VALUES (?, ?, ?)`, r.ID, id, string(runmodel.Pending)); err != nil {
				return err
			}
		}
		return s.insertEvent(ctx, tx, r.ID, "", "run.created", runmodel.RunCreatedDetail(r), r.At)
	})
}

// GetRun implements engine.Store.
func (s runQueries) GetRun(ctx context.Context, id string) (runmodel.RunRecord, error) {
	rows, err := s.queryRuns(ctx, `WHERE r.id = ?`, id)
	if err != nil {
		return runmodel.RunRecord{}, err
	}
	if len(rows) == 0 {
		return runmodel.RunRecord{}, fmt.Errorf("run %q: %w", id, runmodel.ErrNotFound)
	}
	return rows[0], nil
}

// ListRuns returns runs, newest first, without their snapshots (each may
// be large, and a list shows none of it).
func (s runQueries) ListRuns(ctx context.Context) ([]runmodel.RunRecord, error) {
	return s.queryRunsWith(ctx, "''", `ORDER BY r.created_at DESC, r.id DESC`)
}

func (s runQueries) queryRuns(ctx context.Context, tail string, args ...any) ([]runmodel.RunRecord, error) {
	return s.queryRunsWith(ctx, "s.definition", tail, args...)
}

func (s runQueries) queryRunsWith(ctx context.Context, definition, tail string, args ...any) ([]runmodel.RunRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.workflow_name, r.workdir, r.worktree_root, r.worktree_branch, r.base_commit, r.status, `+definition+`, s.sha256, r.created_at, r.finished_at, r.max_spend_usd, r.max_agent_runs, r.run_commits, r.replay, r.tree_expected, r.halt
		 FROM workflow_runs r JOIN workflow_snapshots s ON s.id = r.snapshot_id `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.RunRecord
	for rows.Next() {
		var r runmodel.RunRecord
		var status, def, created string
		var finished, wtRoot, wtBranch, wtBase, replay, treeExpected, halt sql.NullString
		var maxSpend sql.NullFloat64
		var maxRuns, commits sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Name, &r.WorkDir, &wtRoot, &wtBranch, &wtBase, &status, &def, &r.SHA256, &created, &finished, &maxSpend, &maxRuns, &commits, &replay, &treeExpected, &halt); err != nil {
			return nil, err
		}
		if treeExpected.Valid {
			var e runmodel.ExpectedTree
			if err := json.Unmarshal([]byte(treeExpected.String), &e); err != nil {
				return nil, fmt.Errorf("run %s: unreadable expected tree: %w", r.ID, err)
			}
			r.ExpectedTree = &e
		}
		if halt.Valid {
			var h runmodel.Halt
			if err := json.Unmarshal([]byte(halt.String), &h); err != nil {
				return nil, fmt.Errorf("run %s: unreadable halt: %w", r.ID, err)
			}
			r.Halt = &h
		}
		if replay.Valid {
			var m runmodel.ReplayMarker
			if err := json.Unmarshal([]byte(replay.String), &m); err != nil {
				return nil, fmt.Errorf("run %s: unreadable replay marker: %w", r.ID, err)
			}
			r.Replay = &m
		}
		r.RunCommits = commits.Valid && commits.Int64 != 0
		if maxSpend.Valid {
			r.MaxSpendUSD = &maxSpend.Float64
		}
		if maxRuns.Valid {
			n := int(maxRuns.Int64)
			r.MaxAgentRuns = &n
		}
		if wtRoot.Valid {
			r.Worktree = &runmodel.Worktree{Root: wtRoot.String, Branch: wtBranch.String, BaseCommit: wtBase.String}
		}
		r.Status = runmodel.RunStatus(status)
		r.Snapshot = []byte(def)
		if r.CreatedAt, err = parseTS(created); err != nil {
			return nil, err
		}
		if r.FinishedAt, err = parseTSPtr(finished); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TaskRuns implements engine.Store.
func (s runQueries) TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, state, attempts, next_retry_at, max_attempts, refusal, rate_limit_waited_ms FROM task_runs WHERE run_id = ? ORDER BY rowid`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.TaskRecord
	for rows.Next() {
		t := runmodel.TaskRecord{RunID: runID}
		var state string
		var next sql.NullString
		var limit sql.NullInt64
		var refusal sql.NullString
		var waitedMS int64
		if err := rows.Scan(&t.TaskID, &state, &t.Attempts, &next, &limit, &refusal, &waitedMS); err != nil {
			return nil, err
		}
		t.RateLimitWaited = time.Duration(waitedMS) * time.Millisecond
		if refusal.Valid {
			var r runmodel.Refusal
			if err := json.Unmarshal([]byte(refusal.String), &r); err != nil {
				return nil, fmt.Errorf("task %s/%s: decode refusal: %w", runID, t.TaskID, err)
			}
			t.Refusal = &r
		}
		if limit.Valid {
			n := int(limit.Int64)
			t.MaxAttempts = &n
		}
		t.State = runmodel.TaskState(state)
		if t.NextRetryAt, err = parseTSPtr(next); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetRunStatus implements engine.Store.
func (s *Store) SetRunStatus(ctx context.Context, runID string, status runmodel.RunStatus, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var finished any
		if status != runmodel.RunRunning {
			finished = ts(at)
		}
		res, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET status = ?, finished_at = ? WHERE id = ?`, string(status), finished, runID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("run %q: %w", runID, runmodel.ErrNotFound)
		}
		return s.insertEvent(ctx, tx, runID, "", "run."+string(status), nil, at)
	})
}

// SetRunLimits implements engine.Store.
func (s *Store) SetRunLimits(ctx context.Context, runID string, spend *float64, agentRuns *int, detail map[string]any, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if spend != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET max_spend_usd = ? WHERE id = ?`, *spend, runID); err != nil {
				return err
			}
		}
		if agentRuns != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workflow_runs SET max_agent_runs = ? WHERE id = ?`, *agentRuns, runID); err != nil {
				return err
			}
		}
		if err := requireRun(ctx, tx, runID); err != nil {
			return err
		}
		return s.insertEvent(ctx, tx, runID, "", "run.limits", detail, at)
	})
}
