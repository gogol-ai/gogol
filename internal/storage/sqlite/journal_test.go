package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// verifyChain verifies the run's chain and returns the report.
func verifyChain(t *testing.T, s *Store, run string) journal.Report {
	t.Helper()
	es, err := s.ChainEntries(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	r := journal.Verify(es)
	if r.Break != nil {
		t.Fatalf("run %s: chain broken at %s", run, r.Break)
	}
	return r
}

func eventCount(t *testing.T, s *Store, run string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM execution_events WHERE run_id = ?`, run).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func start(run, task string) runmodel.Transition {
	return runmodel.Transition{RunID: run, TaskID: task, From: runmodel.Pending, To: runmodel.Running, Event: "task.running",
		At: time.Now(), StartAttempt: &runmodel.AttemptStart{StdoutPath: "o", StderrPath: "e"}}
}

func TestChainFromGenesis(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	es, _ := s.ChainEntries(ctx, "r1")
	if len(es) != 1 || es[0].Type != "run.created" || es[0].TaskID != nil ||
		*es[0].PrevHash != journal.Hex(journal.Genesis("r1")) ||
		*es[0].Hash != journal.Hex(journal.Hash(es[0], journal.Genesis("r1"))) {
		t.Fatalf("run.created = %+v", es)
	}
	if _, err := s.Transition(ctx, start("r1", "a")); err != nil {
		t.Fatal(err)
	}
	r := verifyChain(t, s, "r1")
	if r.Total != 2 || r.Old != 0 || r.Chained != 2 {
		t.Fatalf("report = %+v", r)
	}
	evs, _ := s.Events(ctx, "r1")
	if evs[1].PrevHash != evs[0].Hash || evs[1].Hash != r.Head {
		t.Fatalf("events = %+v", evs)
	}
	total, old, head, err := s.JournalSummary(ctx, "r1")
	if err != nil || total != 2 || old != 0 || head != r.Head {
		t.Fatalf("summary = %d %d %s %v", total, old, head, err)
	}
}

func TestFailedTransactionKeepsHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	before := verifyChain(t, s, "r1").Head
	// The event is inserted, then the transaction fails.
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.insertEvent(ctx, tx, "r1", "", "run.limits", nil, time.Now()); err != nil {
			return err
		}
		return fmt.Errorf("later failure")
	})
	if err == nil {
		t.Fatal("expected failure")
	}
	if r := verifyChain(t, s, "r1"); r.Head != before || r.Total != 1 {
		t.Fatalf("report = %+v", r)
	}
	if err := s.SetRunStatus(ctx, "r1", runmodel.RunFailed, time.Now()); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Events(ctx, "r1")
	if len(evs) != 2 || evs[1].PrevHash != before {
		t.Fatalf("events = %+v", evs)
	}
}

func TestTwoEventsInOneTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	if err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, typ := range []string{"x.one", "x.two"} {
			if err := s.insertEvent(ctx, tx, "r1", "a", typ, nil, time.Now()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.Events(ctx, "r1")
	if r := verifyChain(t, s, "r1"); r.Chained != 3 || evs[2].Type != "x.two" || evs[2].PrevHash != evs[1].Hash {
		t.Fatalf("report = %+v, events %+v", r, evs)
	}
}

// oldRun creates run id with events written before chaining, as a binary
// at migration 21 stored them.
func oldRun(t *testing.T, s *Store, id string, tasks ...string) {
	t.Helper()
	s.unchained = true
	defer func() { s.unchained = false }()
	newRun(t, s, id, tasks...)
	for _, task := range tasks {
		if _, err := s.Transition(context.Background(), start(id, task)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOldRunSealedOnAppend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	oldRun(t, s, "old", "a", "b")
	if r := verifyChain(t, s, "old"); !r.Unchained() || r.Total != 3 {
		t.Fatalf("report = %+v", r)
	}
	if total, old, head, _ := s.JournalSummary(ctx, "old"); total != 3 || old != 3 || head != "" {
		t.Fatalf("summary = %d %d %q", total, old, head)
	}
	olds, _ := s.ChainEntries(ctx, "old")
	if err := s.SetRunLimits(ctx, "old", nil, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	es, _ := s.ChainEntries(ctx, "old")
	if *es[3].PrevHash != journal.Hex(journal.Seal("old", olds)) {
		t.Fatalf("first chained event does not link to the seal: %+v", es[3])
	}
	r := verifyChain(t, s, "old")
	if !r.OK() || r.Old != 3 || r.Chained != 1 || r.SealSeq != es[3].Seq {
		t.Fatalf("report = %+v", r)
	}
	if err := s.SetRunStatus(ctx, "old", runmodel.RunFailed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if total, old, head, _ := s.JournalSummary(ctx, "old"); total != 5 || old != 3 || head != verifyChain(t, s, "old").Head {
		t.Fatalf("summary = %d %d %q", total, old, head)
	}
}

func TestAppendAfterGapRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	// A binary outside gogol appends an unhashed event.
	if _, err := s.db.Exec(`INSERT INTO execution_events(run_id, type, payload, at) VALUES ('r1', 'forged', '{}', 'x')`); err != nil {
		t.Fatal(err)
	}
	n := eventCount(t, s, "r1")
	// A fresh Store: the refusal comes from the gap, not the head check.
	s2 := open(t, s.path(t))
	err := s2.SetRunStatus(ctx, "r1", runmodel.RunFailed, time.Now())
	if err == nil || !strings.Contains(err.Error(), "no hash after chained events") || !strings.Contains(err.Error(), "gogol journal r1") {
		t.Fatalf("err = %v", err)
	}
	if eventCount(t, s2, "r1") != n {
		t.Fatal("an event was appended after the gap")
	}
	if r, _ := s2.GetRun(ctx, "r1"); r.Status != runmodel.RunRunning {
		t.Fatalf("status changed: %s", r.Status)
	}
}

// path returns the database file of s.
func (s *Store) path(t *testing.T) string {
	t.Helper()
	var seq int
	var name, file string
	if err := s.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

// Every public method that appends events chains them: guards against an
// insert path that bypasses insertEvent.
func TestEveryAppendPathChained(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	step := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		r := verifyChain(t, s, "r1")
		if r.Old != 0 || r.Chained != eventCount(t, s, "r1") {
			t.Fatalf("%s: report %+v", name, r)
		}
	}
	step("CreateRun", s.CreateRun(ctx, runmodel.NewRun{ID: "r1", Name: "wf", WorkDir: "/tmp", Snapshot: []byte(`{}`), SHA256: "abc",
		TaskIDs: []string{"a", "b"}, At: time.Now()}))
	_, err := s.Transition(ctx, start("r1", "a"))
	step("Transition start", err)
	code := 0
	_, err = s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.Running, To: runmodel.NeedsHuman,
		Event: "task.needs_human", At: time.Now(), FinishAttempt: &runmodel.AttemptFinish{N: 1, Outcome: executor.OutcomeSucceeded,
			ExitCode: &code, Verdict: runmodel.VerdictMissing,
			Review: &runmodel.ReviewRecord{Runner: "fake", Outcome: executor.OutcomeSucceeded, StartedAt: time.Now(), TreeSHA256: "t"}}})
	step("Transition finish with review", err)
	_, err = s.Transition(ctx, runmodel.Transition{RunID: "r1", TaskID: "a", From: runmodel.NeedsHuman, To: runmodel.Failed,
		Event: "task.rejected", At: time.Now(), Attempts: runmodel.AttemptChanges{Class: &runmodel.AttemptClass{N: 1, Class: executor.ClassUnmet}}})
	step("Transition decision", err)
	spend := 2.0
	step("SetRunLimits", s.SetRunLimits(ctx, "r1", &spend, nil, map[string]any{"max_spend_usd": spend}, time.Now()))
	step("SetRunStatus", s.SetRunStatus(ctx, "r1", runmodel.RunFailed, time.Now()))
	step("AppendRunEvent", s.AppendRunEvent(ctx, "r1", "run.landed", map[string]any{"branch": "main"}, time.Now()))
	if n := eventCount(t, s, "r1"); n != 7 {
		t.Fatalf("events = %d", n)
	}
}

// Open question 1 of the design, decided: the store refuses to append when
// the run's journal no longer holds the head this process last wrote, or
// what follows it is not chained to it.
func TestRewriteDuringRunRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	newRun(t, s, "r1", "a")
	if _, err := s.Transition(ctx, start("r1", "a")); err != nil {
		t.Fatal(err)
	}

	// Another gogol process appending is accepted.
	other := open(t, path)
	if err := other.SetRunLimits(ctx, "r1", nil, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunLimits(ctx, "r1", nil, nil, nil, time.Now()); err != nil {
		t.Fatalf("append after another gogol process: %v", err)
	}
	verifyChain(t, s, "r1")

	// A forger edits an event and recomputes the whole chain.
	es, _ := s.ChainEntries(ctx, "r1")
	es[1].Payload = []byte(`{"forged":true}`)
	forge(t, s, es)
	if r := verifyChain(t, s, "r1"); !r.OK() {
		t.Fatalf("forged chain = %+v", r)
	}
	n := eventCount(t, s, "r1")
	err := s.SetRunStatus(ctx, "r1", runmodel.RunFailed, time.Now())
	if err == nil || !strings.Contains(err.Error(), "changed outside gogol") || !strings.Contains(err.Error(), "gogol journal r1") {
		t.Fatalf("err = %v", err)
	}
	if eventCount(t, s, "r1") != n {
		t.Fatal("appended after a rewrite")
	}

	// Truncation of the head this process wrote.
	s2 := open(t, path)
	if err := s2.SetRunLimits(ctx, "r1", nil, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.db.Exec(`DELETE FROM execution_events WHERE seq = (SELECT MAX(seq) FROM execution_events WHERE run_id = 'r1')`); err != nil {
		t.Fatal(err)
	}
	if err := s2.SetRunLimits(ctx, "r1", nil, nil, nil, time.Now()); err == nil || !strings.Contains(err.Error(), "no longer in the journal") {
		t.Fatalf("err = %v", err)
	}
}

// forge rewrites the stored rows es with a consistent chain from genesis,
// as a forger who can write the database would.
func forge(t *testing.T, s *Store, es []journal.Entry) {
	t.Helper()
	prev := journal.Genesis(es[0].RunID)
	for _, e := range es {
		h := journal.Hash(e, prev)
		if _, err := s.db.Exec(`UPDATE execution_events SET payload = ?, prev_hash = ?, hash = ? WHERE seq = ?`,
			string(e.Payload), journal.Hex(prev), journal.Hex(h), e.Seq); err != nil {
			t.Fatal(err)
		}
		prev = h
	}
}

func TestConcurrentAppends(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	second := open(t, path) // stands in for a second process
	for _, run := range []string{"shared", "x", "y"} {
		newRun(t, s, run, "a")
	}
	const goroutines, each = 8, 15
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*each)
	for g := 0; g < goroutines; g++ {
		st := s
		if g%2 == 1 {
			st = second
		}
		own := []string{"x", "y"}[g%2]
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				run := "shared"
				if i%3 == 0 {
					run = own
				}
				errs <- st.AppendRunEvent(ctx, run, "test.event", map[string]any{"g": g, "i": i}, time.Now())
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	total := 0
	for _, run := range []string{"shared", "x", "y"} {
		r := verifyChain(t, s, run)
		if !r.OK() || r.Chained != eventCount(t, s, run) {
			t.Fatalf("run %s: %+v", run, r)
		}
		total += r.Total
	}
	if total != 3+goroutines*each {
		t.Fatalf("events = %d", total)
	}
}

func TestDSNUsesImmediateTransactions(t *testing.T) {
	t.Parallel()
	if d := dsn("/x/state.db"); !strings.Contains(d, "_txlock=immediate") {
		t.Fatalf("dsn %s: the chain relies on BEGIN IMMEDIATE", d)
	}
}

func TestChainEntriesKeepNullTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	newRun(t, s, "r1", "a")
	if _, err := s.db.Exec(`UPDATE execution_events SET task_id = '' WHERE run_id = 'r1'`); err != nil {
		t.Fatal(err)
	}
	es, _ := s.ChainEntries(ctx, "r1")
	if es[0].TaskID == nil || *es[0].TaskID != "" {
		t.Fatalf("task = %v", es[0].TaskID)
	}
	r := journal.Verify(es)
	if r.Break == nil || r.Break.Kind != journal.KindContent || r.Break.Seq != es[0].Seq {
		t.Fatalf("report = %+v", r)
	}
}

// Rows stored in the database read back byte for byte: the golden hashes of
// the journal package hold for a fixture row.
func TestStoredRowsGiveGoldenHashes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	run := "20261213-115727-d37314"
	newRun(t, s, run, "impl")
	if _, err := s.db.Exec(`INSERT INTO execution_events(seq, run_id, task_id, type, payload, at) VALUES
		(42, ?, 'impl', 'task.succeeded', '{"attempt":1,"from":"running","to":"succeeded"}', '2026-12-13T11:57:27.000000000Z'),
		(43, ?, NULL, 'task.succeeded', '{"attempt":1,"from":"running","to":"succeeded"}', '2026-12-13T11:57:27.000000000Z')`, run, run); err != nil {
		t.Fatal(err)
	}
	es, _ := s.ChainEntries(ctx, run)
	g := journal.Genesis(run)
	if got := journal.Hex(journal.Hash(es[1], g)); got != "e08ca1e2d26001d0d9d4665ba82718f773fdda193fd157bbde72837ee9d2bc0c" {
		t.Errorf("event hash = %s", got)
	}
	es[2].Seq = 42 // the golden run-level vector has seq 42; the row needs another
	if got := journal.Hex(journal.Hash(es[2], g)); got != "f9986e243369db695ad3377edc2a144adbdec96d7309c6d6b2b428793e56220d" {
		t.Errorf("run event hash = %s", got)
	}
}

// Migration 22: a database at version 21 with runs keeps every event's
// content, without hashes, and its runs stay readable and resumable.
func TestJournalMigrationFrom21(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	rollback(t, s, 21)
	newRun(t, s, "one", "a")
	newRun(t, s, "two", "a", "b")
	for _, run := range []string{"one", "two"} {
		if _, err := s.Transition(ctx, start(run, "a")); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendRunEvent(ctx, run, "run.note", map[string]any{"run": run}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	type row struct {
		Seq                    int64
		Run, Type, Payload, At string
		Task                   sql.NullString
	}
	read := func(st *Store) []row {
		rows, err := st.db.Query(`SELECT seq, run_id, task_id, type, payload, at FROM execution_events ORDER BY seq`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.Seq, &r.Run, &r.Task, &r.Type, &r.Payload, &r.At); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		return out
	}
	before := read(s)
	s.Close()

	s = open(t, path) // migrates 21 -> 22 (and on)
	var v int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil || v != len(migrations) {
		t.Fatalf("version = %d, %v", v, err)
	}
	if after := read(s); !reflect.DeepEqual(before, after) || len(after) != 6 {
		t.Fatalf("events changed by the migration:\n%v\n%v", before, after)
	}
	var hashed int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM execution_events WHERE hash IS NOT NULL OR prev_hash IS NOT NULL`).Scan(&hashed); err != nil || hashed != 0 {
		t.Fatalf("hashed rows = %d, %v", hashed, err)
	}
	for _, run := range []string{"one", "two"} {
		if _, err := s.GetRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if evs, err := s.Events(ctx, run); err != nil || len(evs) != 3 || evs[0].Hash != "" {
			t.Fatalf("events of %s: %+v, %v", run, evs, err)
		}
		if r := verifyChain(t, s, run); !r.Unchained() {
			t.Fatalf("report = %+v", r)
		}
	}
	// Resumed: the next event seals the old ones.
	if err := s.SetRunStatus(ctx, "two", runmodel.RunFailed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := verifyChain(t, s, "two"); !r.OK() || r.Old != 3 || r.Chained != 1 {
		t.Fatalf("report = %+v", r)
	}
	// Restarted: a new Store continues the chain from the last stored event.
	s.Close()
	s = open(t, path)
	if _, err := s.Transition(ctx, start("two", "b")); err != nil {
		t.Fatal(err)
	}
	if r := verifyChain(t, s, "two"); !r.OK() || r.Old != 3 || r.Chained != 2 {
		t.Fatalf("report = %+v", r)
	}
}

// A binary that knows only migrations up to 21 refuses a database at 22,
// and so cannot append unhashed events.
func TestOlderBinaryRefusesMigration22(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = migrations[:21]
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE version > 22`); err != nil {
		t.Fatal(err)
	}
	err := s.migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database schema version 22 is newer than this binary supports (21)") {
		t.Fatalf("err = %v", err)
	}
}
