//go:build unix

// Package telemetry exports a run's stored records as an OpenTelemetry
// trace in OTLP/JSON. It reads; it records nothing and changes no
// run. Gather reads a run from one snapshot of the state database, Build
// turns it into spans, Encode writes the OTLP/JSON document and Send posts
// it to a collector the operator names.
package telemetry

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Run is what the export reads of a run: its record, the workflow it ran,
// its tasks, their attempts with checks and reviews, and its journal as
// stored (times as text, so that an event whose time does not parse can be
// left out instead of failing the read, D16), with the chain's verdict.
type Run struct {
	Record   runmodel.RunRecord
	Workflow workflow.Workflow
	Tasks    map[string]runmodel.TaskRecord
	Attempts map[string][]runmodel.AttemptRecord
	Checks   map[int64][]runmodel.CheckRecord // by attempt id
	Events   []journal.Entry
	Chain    journal.Report
}

// gatherRead is a test seam: called after the tasks are read and before the
// journal is.
var gatherRead func(runID string)

// Store is what Gather reads of a run. *sqlite.Store implements it.
type Store interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	TaskRuns(ctx context.Context, runID string) ([]runmodel.TaskRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	Checks(ctx context.Context, attemptID int64) ([]runmodel.CheckRecord, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
}

// Gather reads run id from s, which should be one state of the store (for
// SQLite a read snapshot, sqlite.Store.ReadSnapshot), so that every record
// and the journal belong together. It returns runmodel.ErrNotFound for an
// unknown run.
func Gather(ctx context.Context, s Store, id string) (*Run, error) {
	rec, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	r := &Run{Record: rec, Tasks: map[string]runmodel.TaskRecord{},
		Attempts: map[string][]runmodel.AttemptRecord{}, Checks: map[int64][]runmodel.CheckRecord{}}
	if err := json.Unmarshal(rec.Snapshot, &r.Workflow); err != nil {
		return nil, fmt.Errorf("decode workflow snapshot: %w", err)
	}
	trs, err := s.TaskRuns(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range trs {
		r.Tasks[t.TaskID] = t
		atts, err := s.Attempts(ctx, rec.ID, t.TaskID)
		if err != nil {
			return nil, err
		}
		r.Attempts[t.TaskID] = atts
		for _, a := range atts {
			if a.FinishedAt == nil {
				continue
			}
			if r.Checks[a.ID], err = s.Checks(ctx, a.ID); err != nil {
				return nil, err
			}
		}
	}
	if gatherRead != nil {
		gatherRead(rec.ID)
	}
	if r.Events, err = s.ChainEntries(ctx, rec.ID); err != nil {
		return nil, fmt.Errorf("read the journal: %w", err)
	}
	r.Chain = journal.Verify(r.Events)
	return r, nil
}
