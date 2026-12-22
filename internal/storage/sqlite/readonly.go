package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// ErrNoDatabase is returned by OpenReadOnly when the database file does not
// exist: a reader never creates one.
var ErrNoDatabase = errors.New("no state database")

// SchemaError is returned by OpenReadOnly for a database whose schema is not
// the one this binary uses. A reader never migrates: an older database is
// upgraded by any command that opens it for writing, a newer one belongs to
// a newer binary.
type SchemaError struct {
	Have, Want int
}

func (e *SchemaError) Error() string {
	if e.Have > e.Want {
		return fmt.Sprintf("the state database has schema version %d, newer than this gogol uses (%d): it belongs to a newer gogol; use that binary", e.Have, e.Want)
	}
	return fmt.Sprintf("the state database has schema version %d, older than this gogol uses (%d): run any gogol command of this version once (for example gogol list) to upgrade it", e.Have, e.Want)
}

// OpenReadOnly opens the database at path for reading only: it never
// creates the file or its directory, never migrates, and every connection
// is read-only (mode=ro, query_only), so no statement can write. A missing
// file, or one whose schema is not written yet, is ErrNoDatabase; a schema other than this binary's is a
// *SchemaError. The Store's write methods fail.
//
// Read transactions are deferred: BEGIN IMMEDIATE, which Open uses so that
// writers never fail upgrading a lock, needs a write lock that a read-only
// connection cannot take. A few connections are pooled, so that a caller
// may hold one (Conn, for PRAGMA data_version) while others read.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoDatabase
	} else if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", abs)
	}
	u := url.URL{Scheme: "file", Path: abs}
	u.RawQuery = url.Values{
		"mode":    {"ro"},
		"_pragma": {"busy_timeout(5000)", "query_only(1)"},
		"_txlock": {"deferred"},
	}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(4)
	// The first command that opens a new database creates its file before
	// its schema, which it writes in one transaction: until that commits a
	// reader sees no table, and there is nothing to read yet.
	var tables int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tables)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if tables == 0 {
		db.Close()
		return nil, ErrNoDatabase
	}
	var have int
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&have)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if have != len(migrations) {
		db.Close()
		return nil, &SchemaError{Have: have, Want: len(migrations)}
	}
	return &Store{
		runQueries: runQueries{db: db},
		db:         db,
		heads:      map[string]chainHead{},
		pending:    map[*sql.Tx]map[string]chainHead{},
	}, nil
}

// ChangeProbe reports whether another connection committed to the database
// since its previous call, by PRAGMA data_version on a connection of its
// own: the value is per connection, so it is only meaningful when always
// read on the same one.
type ChangeProbe struct {
	conn *sql.Conn
	last int64
	seen bool
}

// NewChangeProbe takes a connection of the Store's pool for the probe; Close
// gives it back.
func (s *Store) NewChangeProbe(ctx context.Context) (*ChangeProbe, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &ChangeProbe{conn: conn}, nil
}

// Changed reports whether the database changed since the previous call; the
// first call reports true.
func (p *ChangeProbe) Changed(ctx context.Context) (bool, error) {
	var v int64
	if err := p.conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&v); err != nil {
		return false, err
	}
	changed := !p.seen || v != p.last
	p.last, p.seen = v, true
	return changed, nil
}

// Close returns the probe's connection to the pool.
func (p *ChangeProbe) Close() error { return p.conn.Close() }
