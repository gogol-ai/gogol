// Package runmodel holds the entities of a workflow run: the records a run
// is stored as (runs, tasks, attempts, checks, outputs, inputs, events,
// lanes, assumptions), the task and run states and their allowed
// transitions, how an attempt ended and what it used and spent (outcomes,
// error classes, token usage, spend stops), the event types of the journal, the sentinel errors of the
// store, and the pure methods on them.
//
// It depends only on the standard library and on package snapshot, whose
// violations a record holds. The use cases (internal/engine) and the adapters
// (internal/storage/sqlite, the command line) depend on it, never the
// other way round, so a package that only reads or writes records does not
// need the engine.
package runmodel
