//go:build unix

package cli

import (
	"context"
	"errors"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// runReader is what the commands that only read runs (report, status, list,
// history, push's records) read: no method writes. *sqlite.Store
// implements it; a test can give another reader.
type runReader interface {
	ListRuns(ctx context.Context) ([]runmodel.RunRecord, error)
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error)
	Outputs(ctx context.Context, attemptID int64) ([]runmodel.OutputRecord, error)
	Assumptions(ctx context.Context, runID, taskID string) ([]runmodel.Assumption, error)
	Lanes(ctx context.Context, runID string) ([]runmodel.LaneRecord, error)
	Artifacts(ctx context.Context, attemptID int64) ([]runmodel.ArtifactRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
	EventsAfter(ctx context.Context, runID string, after int64, limit int) ([]runmodel.EventRecord, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	JournalHead(ctx context.Context, runID string) (seq int64, head string, err error)
	JournalSummary(ctx context.Context, runID string) (total, old int, head string, err error)
	// ReadStatus reads a run and the evidence status shows of it from one
	// state of the store.
	ReadStatus(ctx context.Context, runID string) (runmodel.StatusRecords, error)
	// InSnapshot calls fn with a reader of one state of the store, so that
	// writes committed meanwhile are not seen.
	InSnapshot(ctx context.Context, fn func(runReader) error) error
}

// sqliteReader is the SQLite store read through the CLI's reader
// interfaces (runReader, serveStore): a snapshot is a SQLite read snapshot
// (sqlite.Store.ReadSnapshot).
type sqliteReader struct{ *sqlite.Store }

func (s sqliteReader) InSnapshot(ctx context.Context, fn func(runReader) error) error {
	return s.ReadSnapshot(ctx, func(v *sqlite.Store) error { return fn(sqliteReader{v}) })
}

func (s sqliteReader) InServeSnapshot(ctx context.Context, fn func(serveStore) error) error {
	return s.ReadSnapshot(ctx, func(v *sqlite.Store) error { return fn(sqliteReader{v}) })
}

// changeProbe reports whether the database changed since it was last
// asked; Close gives its connection back.
type changeProbe interface {
	Changed(ctx context.Context) (bool, error)
	Close() error
}

func (s sqliteReader) NewChangeProbe(ctx context.Context) (changeProbe, error) {
	p, err := s.Store.NewChangeProbe(ctx)
	if err != nil {
		return nil, err // not a typed nil: the server tests the probe against nil
	}
	return p, nil
}

// errNoDatabase: there is no state database to read yet.
var errNoDatabase = sqlite.ErrNoDatabase

// isSchemaMismatch reports whether err is a read-only open refusing a
// database of another schema.
func isSchemaMismatch(err error) bool {
	var se *sqlite.SchemaError
	return errors.As(err, &se)
}

// serveStore is what gogol serve reads: runs, groups and the database's
// changes, and nothing that writes.
type serveStore interface {
	runReader
	ListGroups(ctx context.Context) ([]group.Summary, error)
	GetGroup(ctx context.Context, id string) (*group.Group, error)
	GroupChainEntries(ctx context.Context, id string) ([]journal.Entry, error)
	NewChangeProbe(ctx context.Context) (changeProbe, error)
	// InServeSnapshot calls fn with a store of one state of the database.
	InServeSnapshot(ctx context.Context, fn func(serveStore) error) error
	Close() error
}

// openServeStore opens the database at path read-only for gogol serve.
func openServeStore(ctx context.Context, path string) (serveStore, error) {
	s, err := sqlite.OpenReadOnly(ctx, path)
	if err != nil {
		return nil, err // not a typed nil: the server tests s against nil
	}
	return sqliteReader{s}, nil
}
