package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// RecordSetup implements engine.Store: one event of a checkout's setup,
// appended in its own transaction. A process or an end must name a
// setup.started of the run, and a start is ended at most once.
func (s *Store) RecordSetup(ctx context.Context, runID, taskID, typ string, detail map[string]any, at time.Time) (int64, error) {
	var seq int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := requireRun(ctx, tx, runID); err != nil {
			return err
		}
		if taskID != "" {
			if err := requireTask(ctx, tx, runID, taskID); err != nil {
				return err
			}
		}
		switch typ {
		case runmodel.EventSetupStarted:
		case runmodel.EventSetupProcess, runmodel.EventSetupFinished:
			var id int64
			switch v := detail["setup_id"].(type) {
			case int64:
				id = v
			case int:
				id = int64(v)
			default:
				return fmt.Errorf("%s of run %s names no setup", typ, runID)
			}
			var started string
			err := tx.QueryRowContext(ctx, `SELECT type FROM execution_events WHERE seq = ? AND run_id = ?`, id, runID).Scan(&started)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && started != runmodel.EventSetupStarted) {
				return fmt.Errorf("%s of run %s names setup %d, which is no %s of the run", typ, runID, id, runmodel.EventSetupStarted)
			}
			if err != nil {
				return err
			}
			var n int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM execution_events WHERE run_id = ? AND type = ? AND seq > ? AND json_extract(payload, '$.setup_id') = ?`,
				runID, runmodel.EventSetupFinished, id, id).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("%s of run %s names setup %d, which has finished", typ, runID, id)
			}
		default:
			return fmt.Errorf("%q is no setup event", typ)
		}
		var err error
		seq, err = s.insertEventSeq(ctx, tx, runID, taskID, typ, detail, at)
		return err
	})
	return seq, err
}
