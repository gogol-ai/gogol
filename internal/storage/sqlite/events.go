package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// insertEvent appends an event to the run's journal within tx, chained to
// the run's last event: the previous hash is read in the
// transaction (BEGIN IMMEDIATE, so no other writer can append between the
// read and the insert), the row is inserted, and its hash over the stored
// strings is written by primary key. This is the only place events are
// appended.
func (s *Store) insertEvent(ctx context.Context, tx *sql.Tx, runID, taskID, typ string, detail map[string]any, at time.Time) error {
	_, err := s.insertEventSeq(ctx, tx, runID, taskID, typ, detail, at)
	return err
}

// insertEventSeq is insertEvent, returning the event's sequence number.
func (s *Store) insertEventSeq(ctx context.Context, tx *sql.Tx, runID, taskID, typ string, detail map[string]any, at time.Time) (int64, error) {
	if detail == nil {
		detail = map[string]any{}
	}
	payload, err := json.Marshal(detail)
	if err != nil {
		return 0, fmt.Errorf("encode event payload: %w", err)
	}
	if s.unchained {
		var task any
		if taskID != "" {
			task = taskID
		}
		r, err := tx.ExecContext(ctx, `INSERT INTO execution_events(run_id, task_id, type, payload, at) VALUES (?, ?, ?, ?, ?)`,
			runID, task, typ, string(payload), ts(at))
		if err != nil {
			return 0, err
		}
		return r.LastInsertId()
	}
	prev, err := s.previousHash(ctx, tx, runID)
	if err != nil {
		return 0, fmt.Errorf("journal of run %s: %w; check it with gogol journal %s", runID, err, runID)
	}
	e := journal.Entry{RunID: runID, Type: typ, Payload: payload, At: ts(at)}
	var task any
	if taskID != "" {
		task, e.TaskID = taskID, &taskID
	}
	prevHex := journal.Hex(prev)
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO execution_events(run_id, task_id, type, payload, at, prev_hash) VALUES (?, ?, ?, ?, ?, ?) RETURNING seq`,
		runID, task, typ, string(payload), e.At, prevHex).Scan(&e.Seq); err != nil {
		return 0, err
	}
	hash := journal.Hex(journal.Hash(e, prev))
	if _, err := tx.ExecContext(ctx, `UPDATE execution_events SET hash = ? WHERE seq = ?`, hash, e.Seq); err != nil {
		return 0, err
	}
	s.mu.Lock()
	if s.pending[tx] == nil {
		s.pending[tx] = map[string]chainHead{}
	}
	s.pending[tx][runID] = chainHead{seq: e.Seq, hash: hash}
	s.mu.Unlock()
	return e.Seq, nil
}

// previousHash returns what the next event of the run links to: the genesis
// for a run without events, the last event's hash, or the seal over a
// journal written wholly before chaining. A gap (an unhashed event after a
// hashed one) is refused. When this Store appended to the run before, the
// journal must still hold that head unchanged, with anything after it
// chained to it (another gogol process may append in between); a rewrite or
// truncation during the run is refused.
func (s *Store) previousHash(ctx context.Context, tx *sql.Tx, runID string) ([32]byte, error) {
	var lastSeq int64
	var lastHash sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT seq, hash FROM execution_events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, runID).Scan(&lastSeq, &lastHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return [32]byte{}, err
	}
	empty := errors.Is(err, sql.ErrNoRows)

	s.mu.Lock()
	known, remembered := s.pending[tx][runID]
	if !remembered {
		known, remembered = s.heads[runID]
	}
	s.mu.Unlock()
	if remembered && (empty || !lastHash.Valid || lastHash.String != known.hash) {
		rows, err := chainEntries(ctx, tx, runID, known.seq)
		if err != nil {
			return [32]byte{}, err
		}
		if err := journal.Continues(rows, known.seq, known.hash); err != nil {
			return [32]byte{}, fmt.Errorf("changed outside gogol since this process last appended to it: %w", err)
		}
	}

	switch {
	case empty:
		return journal.Genesis(runID), nil
	case lastHash.Valid:
		h, ok := journal.ParseHex(lastHash.String)
		if !ok {
			return h, fmt.Errorf("event seq %d has a malformed hash", lastSeq)
		}
		return h, nil
	}
	rows, err := chainEntries(ctx, tx, runID, 0)
	if err != nil {
		return [32]byte{}, err
	}
	return journal.Previous(runID, rows)
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// chainEntries reads the run's events with seq >= from in seq order, as
// stored: NULLs kept, the payload as bytes, the timestamp as text.
func chainEntries(ctx context.Context, q queryer, runID string, from int64) ([]journal.Entry, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT seq, task_id, type, payload, at, prev_hash, hash FROM execution_events WHERE run_id = ? AND seq >= ? ORDER BY seq`,
		runID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Entry
	for rows.Next() {
		e := journal.Entry{RunID: runID}
		var task, prev, hash sql.NullString
		if err := rows.Scan(&e.Seq, &task, &e.Type, &e.Payload, &e.At, &prev, &hash); err != nil {
			return nil, err
		}
		if e.Payload == nil {
			e.Payload = []byte{}
		}
		if task.Valid {
			e.TaskID = &task.String
		}
		if prev.Valid {
			e.PrevHash = &prev.String
		}
		if hash.Valid {
			e.Hash = &hash.String
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ChainEntries returns the run's events as stored, for verifying its chain.
func (s runQueries) ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error) {
	return chainEntries(ctx, s.db, runID, 0)
}

// JournalSummary returns the run's number of events, how many of the first
// were written before chaining, and the stored hash of the last event (""
// when it has none), without verifying anything.
func (s runQueries) JournalSummary(ctx context.Context, runID string) (total, old int, head string, err error) {
	var h sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		  (SELECT COUNT(*) FROM execution_events WHERE run_id = ?1 AND hash IS NULL AND prev_hash IS NULL
		   AND seq < COALESCE((SELECT MIN(seq) FROM execution_events WHERE run_id = ?1 AND (hash IS NOT NULL OR prev_hash IS NOT NULL)), 9223372036854775807)),
		  (SELECT hash FROM execution_events WHERE run_id = ?1 ORDER BY seq DESC LIMIT 1)
		 FROM execution_events WHERE run_id = ?1`, runID).Scan(&total, &old, &h)
	return total, old, h.String, err
}

// JournalHead returns the sequence number and hash of the run's latest
// event (0 and "" when it has none).
func (s runQueries) JournalHead(ctx context.Context, runID string) (seq int64, head string, err error) {
	var h sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT seq, hash FROM execution_events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, runID).Scan(&seq, &h)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return seq, h.String, err
}

// Events returns the event journal of a run in order.
func (s runQueries) Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error) {
	return s.EventsAfter(ctx, runID, 0, 0)
}

// EventsAfter implements engine.Store: the run's first limit events (all of
// them when limit < 1) with a sequence number above after, in order.
// Sequence numbers are global and assigned inside serialized write
// transactions, so they grow in commit order: a reader that remembers the
// last one it saw never misses a later event.
func (s runQueries) EventsAfter(ctx context.Context, runID string, after int64, limit int) ([]runmodel.EventRecord, error) {
	if limit < 1 {
		limit = -1 // SQLite: no limit
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, task_id, type, payload, at, prev_hash, hash FROM execution_events
		 WHERE run_id = ? AND seq > ? ORDER BY seq LIMIT ?`, runID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runmodel.EventRecord
	for rows.Next() {
		e := runmodel.EventRecord{RunID: runID}
		var task, prev, hash sql.NullString
		var at string
		if err := rows.Scan(&e.Seq, &task, &e.Type, &e.Payload, &at, &prev, &hash); err != nil {
			return nil, err
		}
		e.TaskID, e.PrevHash, e.Hash = task.String, prev.String, hash.String
		if e.At, err = parseTS(at); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// requireRun refuses with ErrNotFound unless the run exists.
func requireRun(ctx context.Context, tx *sql.Tx, runID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_runs WHERE id = ?`, runID).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("run %q: %w", runID, runmodel.ErrNotFound)
	}
	return nil
}

// requireTask refuses with ErrNotFound unless the task exists in the run.
func requireTask(ctx context.Context, tx *sql.Tx, runID, taskID string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_runs WHERE run_id = ? AND task_id = ?`, runID, taskID).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("task %s/%s: %w", runID, taskID, runmodel.ErrNotFound)
	}
	return nil
}

// AppendRunEvent implements engine.Store: one run-level event appended in
// its own transaction; the run must exist.
func (s *Store) AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := requireRun(ctx, tx, runID); err != nil {
			return err
		}
		return s.insertEvent(ctx, tx, runID, "", typ, detail, at)
	})
}

// AppendTaskEvent implements engine.Store: one event of a task appended in
// its own transaction, chained like every other, changing no state; the
// task must exist in the run.
func (s *Store) AppendTaskEvent(ctx context.Context, runID, taskID, typ string, detail map[string]any, at time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := requireTask(ctx, tx, runID, taskID); err != nil {
			return err
		}
		return s.insertEvent(ctx, tx, runID, taskID, typ, detail, at)
	})
}

// LastEvent implements engine.Store: the latest event of a type in the
// run's journal; ok is false when there is none.
func (s *Store) LastEvent(ctx context.Context, runID, typ string) (runmodel.EventRecord, bool, error) {
	e := runmodel.EventRecord{RunID: runID}
	var task, prev, hash sql.NullString
	var at string
	err := s.db.QueryRowContext(ctx,
		`SELECT seq, task_id, type, payload, at, prev_hash, hash FROM execution_events WHERE run_id = ? AND type = ? ORDER BY seq DESC LIMIT 1`,
		runID, typ).Scan(&e.Seq, &task, &e.Type, &e.Payload, &at, &prev, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return runmodel.EventRecord{}, false, nil
	}
	if err != nil {
		return runmodel.EventRecord{}, false, err
	}
	e.TaskID, e.PrevHash, e.Hash = task.String, prev.String, hash.String
	if e.At, err = parseTS(at); err != nil {
		return runmodel.EventRecord{}, false, err
	}
	return e, true, nil
}
