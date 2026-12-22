// Package sqlite implements engine.Store on SQLite with handwritten SQL.
//
// Durability and concurrency settings: foreign keys on, WAL journal,
// synchronous=FULL (a committed transition survives power loss), a 5s busy
// timeout, and a single pooled connection per Store. Write transactions use
// BEGIN IMMEDIATE so a writer never fails midway with SQLITE_BUSY upgrading
// a read lock.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"

	_ "modernc.org/sqlite" // driver
)

// Store is a SQLite-backed engine.Store. It also offers read queries used
// by the CLI.
type Store struct {
	runQueries
	db *sql.DB

	// mu guards heads and pending: the journal head this Store last wrote
	// per run (committed), and the heads written by open transactions,
	// merged into heads when they commit.
	mu      sync.Mutex
	heads   map[string]chainHead
	pending map[*sql.Tx]map[string]chainHead

	// unchained is a test seam: append events as a binary from before
	// migration 22 did, without hashes.
	unchained bool
}

// chainHead is the last event of a run this Store appended: its seq and hash.
type chainHead struct {
	seq  int64
	hash string
}

var _ engine.Store = (*Store)(nil)

// Open opens (creating if needed) the database at path and applies pending
// migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	return openWaiting(ctx, path, 5*time.Second)
}

// openWaiting is Open that retries a busy database for wait.
func openWaiting(ctx context.Context, path string, wait time.Duration) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	// The database holds prompts and workflow snapshots: readable by its
	// owner only. SQLite gives its -wal and -shm files the same mode.
	if f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDONLY, 0o600); err != nil {
		return nil, fmt.Errorf("create database: %w", err)
	} else {
		f.Close()
	}
	// A database from an earlier version may be readable by others.
	if err := os.Chmod(abs, 0o600); err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	db, err := sql.Open("sqlite", dsn(abs))
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{
		runQueries: runQueries{db: db},
		db:         db,
		heads:      map[string]chainHead{},
		pending:    map[*sql.Tx]map[string]chainHead{},
	}
	// Opening a new database switches it to WAL, which takes an exclusive
	// lock that SQLite does not wait for with busy_timeout. A process
	// opening the same new database at that moment (run and status started
	// together) gets SQLITE_BUSY: retry for as long as busy_timeout would
	// have waited.
	deadline := time.Now().Add(wait)
	for {
		err = s.migrate(ctx)
		if err == nil || !isBusy(err) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(20 * time.Millisecond):
			continue
		}
		break
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// dsn is the data source name of the database at abs. _txlock=immediate
// makes every write transaction BEGIN IMMEDIATE: besides avoiding
// SQLITE_BUSY on a lock upgrade, it is why two appenders can never read the
// same previous hash of a run's journal.
func dsn(abs string) string {
	u := url.URL{Scheme: "file", Path: abs}
	u.RawQuery = url.Values{
		// busy_timeout first: switching a new database to WAL takes a lock,
		// and a concurrent opener must wait for it rather than fail.
		"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "journal_mode(WAL)", "synchronous(FULL)"},
		"_txlock": {"immediate"},
	}.Encode()
	return u.String()
}

// isBusy reports whether err is SQLite's SQLITE_BUSY (database is locked).
func isBusy(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&0xff == 5
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// ReadSnapshot calls fn with a Store whose read queries (those of
// runQueries: runs, tasks, attempts, checks, events, the journal) all see
// one state of the database: they run on one connection in a deferred read
// transaction, so under WAL the first read fixes the snapshot, and writes
// committed meanwhile by other processes are not seen and not blocked. fn
// must only call those read queries on the Store it is given (a write would
// wait for the connection the snapshot holds), and must not keep it after
// returning.
func (s *Store) ReadSnapshot(ctx context.Context, fn func(*Store) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN DEFERRED`); err != nil {
		return err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
	return fn(&Store{runQueries: runQueries{db: conn}, db: s.db,
		heads: map[string]chainHead{}, pending: map[*sql.Tx]map[string]chainHead{}})
}

func (s *Store) migrate(ctx context.Context) error {
	// An up-to-date database is only read: status and list then take no
	// write lock and do not contend with a running orchestrator.
	var have int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have); err == nil {
		if have > len(migrations) {
			return fmt.Errorf("database schema version %d is newer than this binary supports (%d)", have, len(migrations))
		}
		if have == len(migrations) {
			return nil
		}
	} else if isBusy(err) {
		return err
	}
	// The version is read and the migrations applied in one write
	// transaction (BEGIN IMMEDIATE), so processes opening the database at the
	// same time apply each migration exactly once: the second sees the
	// version the first committed.
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
			return fmt.Errorf("create schema_migrations: %w", err)
		}
		var current int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
			return fmt.Errorf("read schema version: %w", err)
		}
		if current > len(migrations) {
			return fmt.Errorf("database schema version %d is newer than this binary supports (%d)", current, len(migrations))
		}
		for v := current + 1; v <= len(migrations); v++ {
			if _, err := tx.ExecContext(ctx, migrations[v-1]); err != nil {
				return fmt.Errorf("apply migration %d: %w", v, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, v, ts(time.Now())); err != nil {
				return fmt.Errorf("apply migration %d: %w", v, err)
			}
		}
		return nil
	})
}

func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		delete(s.pending, tx)
		s.mu.Unlock()
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Only committed events become the heads this Store remembers.
	s.mu.Lock()
	for run, h := range s.pending[tx] {
		s.heads[run] = h
	}
	s.mu.Unlock()
	return nil
}

// tsLayout has fixed width (RFC3339Nano drops trailing zeros), so stored
// timestamps sort as text in time order. RFC3339Nano parses it.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

func ts(t time.Time) string { return t.UTC().Format(tsLayout) }

func parseTS(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

func parseTSPtr(s sql.NullString) (*time.Time, error) {
	if !s.Valid {
		return nil, nil
	}
	t, err := parseTS(s.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func tsPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}
