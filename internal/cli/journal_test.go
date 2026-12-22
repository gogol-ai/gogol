//go:build unix

package cli_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/journal"

	_ "modernc.org/sqlite" // driver, to edit the journal as a forger would
)

var headLine = regexp.MustCompile(`(?m)^Journal: (\d+) events?(?: \((\d+) before chaining\))?, head ([0-9a-f]{64})$`)

// head returns the event count and head of the last journal line in out,
// which must be its last line.
func head(t *testing.T, out string) (string, string) {
	t.Helper()
	ms := headLine.FindAllStringSubmatch(out, -1)
	if ms == nil {
		t.Fatalf("no journal line in:\n%s", out)
	}
	m := ms[len(ms)-1]
	if !strings.HasSuffix(strings.TrimRight(out, "\n"), m[0]) {
		t.Fatalf("journal line is not last:\n%s", out)
	}
	return m[1], m[3]
}

func stateDB(t *testing.T, state string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func exec1(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// dump is the run's journal rows and the schema version, as text.
func dump(t *testing.T, db *sql.DB, run string) string {
	t.Helper()
	rows, err := db.Query(`SELECT seq, COALESCE(task_id, '<null>'), type, payload, at, COALESCE(prev_hash, ''), COALESCE(hash, '')
		FROM execution_events WHERE run_id = ? ORDER BY seq`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var seq int64
		var f [6]string
		if err := rows.Scan(&seq, &f[0], &f[1], &f[2], &f[3], &f[4], &f[5]); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, seq, f)
	}
	var v int
	db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	fmt.Fprintln(&b, "version", v)
	return b.String()
}

// seqs returns the run's event seqs in order.
func seqs(t *testing.T, db *sql.DB, run string) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT seq FROM execution_events WHERE run_id = ? ORDER BY seq`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

// forgeChain rewrites the run's whole chain consistently from its genesis,
// as a forger who can write the database would.
func forgeChain(t *testing.T, db *sql.DB, run string) {
	t.Helper()
	rows, err := db.Query(`SELECT seq, task_id, type, payload, at FROM execution_events WHERE run_id = ? ORDER BY seq`, run)
	if err != nil {
		t.Fatal(err)
	}
	var es []journal.Entry
	for rows.Next() {
		e := journal.Entry{RunID: run}
		var task sql.NullString
		if err := rows.Scan(&e.Seq, &task, &e.Type, &e.Payload, &e.At); err != nil {
			t.Fatal(err)
		}
		if task.Valid {
			e.TaskID = &task.String
		}
		es = append(es, e)
	}
	rows.Close()
	prev := journal.Genesis(run)
	for _, e := range es {
		h := journal.Hash(e, prev)
		exec1(t, db, `UPDATE execution_events SET prev_hash = ?, hash = ? WHERE seq = ?`, journal.Hex(prev), journal.Hex(h), e.Seq)
		prev = h
	}
}

// copyState copies the state database (after a checkpoint) for restoring.
func copyState(t *testing.T, state string) func() {
	t.Helper()
	db := stateDB(t, state)
	exec1(t, db, `PRAGMA wal_checkpoint(TRUNCATE)`)
	db.Close()
	data, err := os.ReadFile(filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		os.Remove(filepath.Join(state, "state.db-wal"))
		os.Remove(filepath.Join(state, "state.db-shm"))
		if err := os.WriteFile(filepath.Join(state, "state.db"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func fixableProject(t *testing.T) (dir, wf, state, fixed string) {
	t.Helper()
	dir = t.TempDir()
	state = filepath.Join(dir, "state")
	fixed = filepath.Join(dir, "fixed")
	wf = writeWF(t, dir, `
version: v1
name: fixable
tasks:
  - {id: check, executor: shell, command: "test -f `+fixed+`"}
  - {id: deploy, executor: shell, depends_on: [check], command: "echo deployed"}
`)
	return
}

func TestJournalCommand(t *testing.T) {
	t.Parallel()
	dir, wf, state, fixed := fixableProject(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	n, saved := head(t, out)

	db := stateDB(t, state)
	before := dump(t, db, id)
	out, errOut, code := gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "ok: "+n+" events, head "+saved) || errOut != "" {
		t.Fatalf("journal: %d\n%s\n%s", code, out, errOut)
	}
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", strings.ToUpper(saved), "--state-dir", state)
	if code != 0 || !strings.Contains(out, "saved head matches") {
		t.Fatalf("journal --expect-head: %d\n%s", code, out)
	}
	if after := dump(t, db, id); after != before {
		t.Fatalf("the check changed the journal:\n%s\n%s", before, after)
	}

	// Status shows the stored head; list does not.
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "Journal:  "+n+" events, head "+saved) {
		t.Errorf("status:\n%s", st)
	}
	if ls, _, _ := gogol(t, dir, "list", "--state-dir", state); strings.Contains(ls, saved[:12]) || strings.Contains(ls, "Journal") {
		t.Errorf("list shows the journal:\n%s", ls)
	}

	// Cannot check.
	for name, c := range map[string]struct {
		args []string
		msg  string
	}{
		"unknown run": {[]string{"journal", "nope", "--state-dir", state}, `run "nope" is not recorded`},
		"no state":    {[]string{"journal", id, "--state-dir", filepath.Join(dir, "none")}, "no gogol runs recorded"},
		"short hash":  {[]string{"journal", id, "--expect-head", saved[:12], "--state-dir", state}, "full 64-digit hash"},
		"no run id":   {[]string{"journal", "--state-dir", state}, "usage: gogol journal <run-id>"},
	} {
		if _, errOut, code := gogol(t, dir, c.args...); code != 2 || !strings.Contains(errOut, c.msg) {
			t.Errorf("%s: %d %q", name, code, errOut)
		}
	}

	// The run continues after the head was saved.
	os.WriteFile(fixed, nil, 0o644)
	out, _, code = gogol(t, dir, "resume", id, "--retry", "check", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s", code, out)
	}
	m, resumed := head(t, out)
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", saved, "--state-dir", state)
	want := fmt.Sprintf("saved head is event %s of %s; ", n, m)
	if code != 0 || !strings.Contains(out, want) || !strings.Contains(out, "events were appended after it") {
		t.Fatalf("after resume: %d\n%s", code, out)
	}
	db.Close()
	restore := copyState(t, state)
	db = stateDB(t, state)
	ss := seqs(t, db, id)

	// A payload edited in the database.
	exec1(t, db, `UPDATE execution_events SET payload = '{"to":"succeeded"}' WHERE seq = ?`, ss[2])
	out, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, fmt.Sprintf("broken at seq %d", ss[2])) || !strings.Contains(out, "does not match its hash") {
		t.Fatalf("payload edited: %d\n%s", code, out)
	}

	// An event deleted.
	db.Close()
	restore()
	db = stateDB(t, state)
	exec1(t, db, `DELETE FROM execution_events WHERE seq = ?`, ss[3])
	out, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, fmt.Sprintf("broken at seq %d", ss[4])) || !strings.Contains(out, fmt.Sprintf("does not link to event seq %d", ss[2])) {
		t.Fatalf("event deleted: %d\n%s", code, out)
	}

	// The chain recomputed by a forger after an edit.
	db.Close()
	restore()
	db = stateDB(t, state)
	exec1(t, db, `UPDATE execution_events SET payload = '{"forged":true}' WHERE seq = ?`, ss[1])
	forgeChain(t, db, id)
	if out, _, code = gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Fatalf("forged chain without a saved head: %d\n%s", code, out)
	}
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", resumed, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "saved head not found") {
		t.Fatalf("forged chain with the saved head: %d\n%s", code, out)
	}

	// The tail truncated.
	db.Close()
	restore()
	db = stateDB(t, state)
	exec1(t, db, `DELETE FROM execution_events WHERE seq >= ?`, ss[len(ss)-2])
	if out, _, code = gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Fatalf("truncated without a saved head: %d\n%s", code, out)
	}
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", resumed, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "saved head not found") {
		t.Fatalf("truncated with the saved head: %d\n%s", code, out)
	}

	// A gap: an unhashed event after chained ones.
	db.Close()
	restore()
	db = stateDB(t, state)
	exec1(t, db, `INSERT INTO execution_events(run_id, type, payload, at) VALUES (?, 'forged', '{}', 'x')`, id)
	out, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "has no hash after chained events") {
		t.Fatalf("gap: %d\n%s", code, out)
	}
}

// A run whose events all predate chaining cannot be checked; resumed by
// this binary from a database at schema version 21, its events are sealed.
func TestJournalOfRunFromBeforeChaining(t *testing.T) {
	t.Parallel()
	dir, wf, state, fixed := fixableProject(t)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	db := stateDB(t, state)
	var total int
	db.QueryRow(`SELECT COUNT(*) FROM execution_events WHERE run_id = ?`, id).Scan(&total)
	// The database as a binary at migration 21 left it.
	for _, q := range []string{`ALTER TABLE task_attempts DROP COLUMN rollback_eligible`, `ALTER TABLE task_attempts DROP COLUMN interrupted_rollback`,
		`DELETE FROM schema_migrations WHERE version = 31`, `ALTER TABLE task_attempts DROP COLUMN judgement`, `DELETE FROM schema_migrations WHERE version = 30`,
		`DROP TABLE lanes`, `ALTER TABLE workflow_runs DROP COLUMN tree_expected`, `ALTER TABLE workflow_runs DROP COLUMN halt`,
		`DELETE FROM schema_migrations WHERE version = 29`,
		`ALTER TABLE task_attempts DROP COLUMN probe`, `ALTER TABLE task_attempts DROP COLUMN not_started`,
		`DELETE FROM schema_migrations WHERE version = 28`,
		`DROP TABLE group_events`, `DROP TABLE group_landings`, `DROP TABLE group_intent_members`, `DROP TABLE group_intents`,
		`DROP TABLE group_results`, `DROP TABLE group_operations`, `DROP TABLE group_members`, `DROP TABLE groups`, `DELETE FROM schema_migrations WHERE version = 27`,
		`DROP TABLE task_assumptions`, `ALTER TABLE task_attempts DROP COLUMN wait_cause`, `ALTER TABLE task_attempts DROP COLUMN assumptions_reported`,
		`ALTER TABLE task_attempts DROP COLUMN review_assumptions_reported`, `ALTER TABLE task_attempts DROP COLUMN assumptions_check`,
		`DELETE FROM schema_migrations WHERE version = 26`,
		`ALTER TABLE workflow_runs DROP COLUMN replay`, `DELETE FROM schema_migrations WHERE version = 25`,
		`ALTER TABLE task_attempts DROP COLUMN usage`, `ALTER TABLE task_attempts DROP COLUMN cost_estimate_micros`,
		`ALTER TABLE attempt_reviews DROP COLUMN usage`, `ALTER TABLE attempt_reviews DROP COLUMN cost_estimate_micros`,
		`DELETE FROM schema_migrations WHERE version = 24`, `ALTER TABLE task_attempts DROP COLUMN rollback_from`, `ALTER TABLE task_attempts DROP COLUMN rollback`,
		`DELETE FROM schema_migrations WHERE version = 23`, `ALTER TABLE execution_events DROP COLUMN prev_hash`, `ALTER TABLE execution_events DROP COLUMN hash`,
		`DELETE FROM schema_migrations WHERE version = 22`} {
		exec1(t, db, q)
	}
	db.Close()

	st, _, code := gogol(t, dir, "status", id, "--state-dir", state)
	if code != 0 || !strings.Contains(st, fmt.Sprintf("Journal:  %d events, not chained (recorded before journal chaining)", total)) {
		t.Fatalf("status of an unchained run: %d\n%s", code, st)
	}
	_, errOut, code := gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "cannot be checked: none of its") {
		t.Fatalf("journal of an unchained run: %d %s", code, errOut)
	}
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", strings.Repeat("ab", 32), "--state-dir", state)
	if code != 1 || !strings.Contains(out, "saved head not found") {
		t.Fatalf("journal --expect-head of an unchained run: %d %s", code, out)
	}

	os.WriteFile(fixed, nil, 0o644)
	out, _, code = gogol(t, dir, "resume", id, "--retry", "check", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s", code, out)
	}
	m := headLine.FindAllStringSubmatch(out, -1)
	if m == nil || m[len(m)-1][2] != fmt.Sprint(total) {
		t.Fatalf("resume journal line:\n%s", out)
	}
	h := m[len(m)-1][3]
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", h, "--state-dir", state)
	if code != 0 || !regexp.MustCompile(fmt.Sprintf(`ok: \d+ events, head %s \(%d before chaining, sealed at seq \d+\)`, h, total)).MatchString(out) ||
		!strings.Contains(out, "saved head matches") {
		t.Fatalf("journal after the seal: %d\n%s", code, out)
	}
	st, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, fmt.Sprintf("(%d before chaining), head %s", total, h)) {
		t.Fatalf("status of an older run:\n%s", st)
	}
	// An old event edited after the seal.
	db = stateDB(t, state)
	exec1(t, db, `UPDATE execution_events SET payload = '{}' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, id)
	out, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, fmt.Sprintf("does not link to the seal of the %d events before chaining", total)) {
		t.Fatalf("old event edited: %d\n%s", code, out)
	}
}

func TestLandPrintsJournalHead(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, true)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	n, runHead := head(t, out)
	out, errOut, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	m := headLine.FindStringSubmatch(out)
	if m == nil || m[3] == runHead {
		t.Fatalf("land journal line:\n%s", out)
	}
	landHead := m[3]
	var last string
	stateDB(t, state).QueryRow(`SELECT hash FROM execution_events WHERE run_id = ? AND type = 'run.landed'`, id).Scan(&last)
	if last != landHead {
		t.Errorf("land head %s is not the hash of run.landed (%s)", landHead, last)
	}
	jout, _, code := gogol(t, dir, "journal", id, "--expect-head", runHead, "--state-dir", state)
	if code != 0 || !strings.Contains(jout, "head "+landHead) || !strings.Contains(jout, "saved head is event "+n+" of ") ||
		!strings.Contains(jout, "1 event was appended after it") {
		t.Fatalf("journal after land: %d\n%s", code, jout)
	}
	out, _, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already landed") {
		t.Fatalf("second land: %d\n%s", code, out)
	}
	if _, h := head(t, out); h != landHead {
		t.Errorf("already landed shows head %s, want %s", h, landHead)
	}
}

func TestHelpListsJournal(t *testing.T) {
	out, _, code := inproc(t, "--help")
	for _, want := range []string{"gogol journal <run-id>", "--expect-head HASH", "outside the state directory",
		"For journal: 0 the chain verifies", "1 the chain is broken", "2 it cannot be checked"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
}

// End to end with the fake agent: a guarded and a reviewed agent task in a
// worktree, the head saved after run, then land, an edit and a forgery.
func TestJournalEndToEndWithAgent(t *testing.T) {
	t.Parallel()
	dir, wf, state := anchorProject(t)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	n, saved := head(t, out)
	if out, _, code := gogol(t, dir, "journal", id, "--expect-head", saved, "--state-dir", state); code != 0 || !strings.Contains(out, "saved head matches") {
		t.Fatalf("journal after run: %d\n%s", code, out)
	}
	out, errOut, code = gogol(t, dir, "land", id, "--state-dir", state)
	if code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	m := headLine.FindStringSubmatch(out)
	if m == nil || m[3] == saved {
		t.Fatalf("land journal line:\n%s", out)
	}
	out, _, code = gogol(t, dir, "journal", id, "--expect-head", saved, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "saved head is event "+n+" of ") {
		t.Fatalf("journal after land: %d\n%s", code, out)
	}
	restore := copyState(t, state)
	db := stateDB(t, state)
	ss := seqs(t, db, id)
	exec1(t, db, `UPDATE execution_events SET payload = '{"verdict":"pass"}' WHERE seq = ?`, ss[len(ss)/2])
	out, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 1 || !strings.Contains(out, fmt.Sprintf("broken at seq %d", ss[len(ss)/2])) {
		t.Fatalf("edited: %d\n%s", code, out)
	}
	db.Close()
	restore()
	db = stateDB(t, state)
	exec1(t, db, `UPDATE execution_events SET payload = '{"verdict":"pass"}' WHERE seq = ?`, ss[len(ss)/2])
	forgeChain(t, db, id)
	if out, _, code = gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Fatalf("forged without a saved head: %d\n%s", code, out)
	}
	if out, _, code = gogol(t, dir, "journal", id, "--expect-head", saved, "--state-dir", state); code != 1 || !strings.Contains(out, "saved head not found") {
		t.Fatalf("forged with the saved head: %d\n%s", code, out)
	}
}
