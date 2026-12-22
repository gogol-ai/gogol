package sqlite

import (
	"context"
	"database/sql"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// runQueries uses the same queries and decoders on a database or a read
// transaction.
type runQueries struct {
	db interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

// StatusRecords and TaskStatusRecords are the stored facts of one
// machine-readable status (runmodel).
type (
	StatusRecords     = runmodel.StatusRecords
	TaskStatusRecords = runmodel.TaskStatusRecords
)

// ReadStatus reads the run and its evidence from a single SQLite snapshot.
func (s *Store) ReadStatus(ctx context.Context, runID string) (StatusRecords, error) {
	return s.readStatus(ctx, runID, nil)
}

// afterRun lets the snapshot test commit a transaction on another connection
// after this transaction has read its first row.
func (s *Store) readStatus(ctx context.Context, runID string, afterRun func()) (StatusRecords, error) {
	var out StatusRecords
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	q := runQueries{db: tx}
	out.Run, err = q.GetRun(ctx, runID)
	if err != nil {
		return out, err
	}
	if afterRun != nil {
		afterRun()
	}
	tasks, err := q.TaskRuns(ctx, runID)
	if err != nil {
		return out, err
	}
	for _, task := range tasks {
		record := TaskStatusRecords{Task: task}
		if task.Attempts > 0 {
			history, err := q.Attempts(ctx, runID, task.TaskID)
			if err != nil {
				return out, err
			}
			record.Attempts = history
			if len(history) != 0 {
				record.LastAttempt = &history[len(history)-1]
				probed := runmodel.ProbedAttempt(history[len(history)-1:])
				if probed == nil && len(history) > 1 {
					// A later attempt that never ran does not supersede a probe.
					probed = runmodel.ProbedAttempt(history)
				}
				if probed != nil && probed.Probe != nil {
					record.ProbedAttempt = probed
				}
				record.Checks, err = q.Checks(ctx, record.LastAttempt.ID)
				if err != nil {
					return out, err
				}
				if task.State == runmodel.NeedsHuman && record.LastAttempt.WaitCause == runmodel.WaitAssumptions {
					record.Assumptions, err = q.Assumptions(ctx, runID, task.TaskID)
					if err != nil {
						return out, err
					}
				}
			}
		}
		out.Tasks = append(out.Tasks, record)
	}
	out.JournalEvents, out.JournalOld, out.JournalHead, err = q.JournalSummary(ctx, runID)
	if err != nil {
		return out, err
	}
	return out, tx.Commit()
}
