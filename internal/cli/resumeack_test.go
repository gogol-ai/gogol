//go:build unix

package cli_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/gogol-ai/gogol/internal/serve"
)

// resume --expect-head and --ack-file.

// waitingRun makes a run whose agent task "review" waits for a person,
// followed by a shell task.
func waitingRun(t *testing.T) (dir, state, id string) {
	t.Helper()
	dir, _ = agentProject(t)
	state = filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: waits
tasks:
  - {id: review, executor: agent, runner: fake, prompt: prompts/do.md}
  - {id: after, executor: shell, depends_on: [review], command: "true"}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	m := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "needs_human") {
		t.Fatalf("run:\n%s", out)
	}
	return dir, state, m[1]
}

// journalState is the number of the run's events and its latest one.
type journalState struct {
	count int
	seq   int64
	head  string
}

func journalOf(t *testing.T, state, id string) journalState {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var j journalState
	if err := db.QueryRow(`SELECT COUNT(*) FROM execution_events WHERE run_id = ?`, id).Scan(&j.count); err != nil {
		t.Fatal(err)
	}
	if j.count > 0 {
		if err := db.QueryRow(`SELECT seq, hash FROM execution_events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, id).Scan(&j.seq, &j.head); err != nil {
			t.Fatal(err)
		}
	}
	return j
}

// eventOf is the sequence number and hash of the run's latest event of typ.
func eventOf(t *testing.T, state, id, typ string) (int64, string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var seq int64
	var hash string
	if err := db.QueryRow(`SELECT seq, hash FROM execution_events WHERE run_id = ? AND type = ? ORDER BY seq DESC LIMIT 1`, id, typ).Scan(&seq, &hash); err != nil {
		t.Fatalf("%s: %v", typ, err)
	}
	return seq, hash
}

func readAck(t *testing.T, path string) serve.Ack {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("no acknowledgement: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("acknowledgement mode %v", fi.Mode().Perm())
	}
	a, ok, err := serve.ReadAck(path)
	if err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	return a
}

func TestResumeAckAccepted(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	head := journalOf(t, state, id).head
	ack := filepath.Join(dir, "ack.json")
	out, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--reason", "checked by hand",
		"--expect-head", strings.ToUpper(head), "--ack-file", ack, "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	seq, hash := eventOf(t, state, id, "task.approved")
	if a := readAck(t, ack); a.Decision != serve.AckAccepted || a.JournalSeq != seq || a.JournalHead != hash || a.Reason != "" {
		t.Errorf("ack = %+v, want the task.approved event %d %s", a, seq, hash)
	}
	// The acknowledgement was written before the run went on.
	if s, _ := eventOf(t, state, id, "task.succeeded"); s < seq {
		t.Errorf("the dependent finished before the approval")
	}
}

func TestResumeExpectHeadMoved(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	before := journalOf(t, state, id)
	ack := filepath.Join(dir, "ack.json")
	old := strings.Repeat("ab", 32)
	_, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--expect-head", old, "--ack-file", ack, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "changed since journal head "+old) || !strings.Contains(errOut, "nothing was changed") {
		t.Fatalf("resume: %d\n%s", code, errOut)
	}
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
	if a := readAck(t, ack); a.Decision != serve.AckRefused || a.Reason != serve.RefusalStaleState ||
		a.JournalHead != before.head || a.JournalSeq != before.seq || !strings.Contains(a.Message, "changed since journal head") {
		t.Errorf("ack = %+v", a)
	}

	if _, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--expect-head", "abc", "--state-dir", state); code != 2 ||
		!strings.Contains(errOut, "--expect-head needs the full 64-digit hash") || !strings.Contains(errOut, "usage:") {
		t.Errorf("malformed head: %d\n%s", code, errOut)
	}
}

// A run left with a task running: a moved head refuses before the
// reconciliation would interrupt it.
func TestResumeExpectHeadBeforeReconciliation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	cmd, id, _, _ := startSlow(t, dir, state, false)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	before := journalOf(t, state, id)
	_, errOut, code := gogol(t, dir, "resume", id, "--fail", "slow", "--kill-orphans", "--expect-head", strings.Repeat("0", 64), "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "nothing was changed") {
		t.Fatalf("resume: %d\n%s", code, errOut)
	}
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !regexp.MustCompile(`slow\s+running`).MatchString(st) {
		t.Errorf("status:\n%s", st)
	}
}

func TestResumeAckRefusals(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	ack := filepath.Join(dir, "ack.json")
	before := journalOf(t, state, id)
	check := func(name, reason string, wantCode int, args ...string) serve.Ack {
		t.Helper()
		os.Remove(ack)
		_, errOut, code := gogol(t, dir, append(append([]string{"resume"}, args...), "--ack-file", ack, "--state-dir", state)...)
		if code != wantCode {
			t.Errorf("%s: exit %d, want %d\n%s", name, code, wantCode, errOut)
		}
		a := readAck(t, ack)
		if a.Decision != serve.AckRefused || a.Reason != reason || a.Message == "" || strings.Contains(a.Message, "usage:") {
			t.Errorf("%s: ack = %+v", name, a)
		}
		return a
	}
	// A decision that does not fit: the run's head is named, unchanged.
	a := check("does not fit", serve.RefusalBadDecision, 2, id, "--approve", "after")
	if a.JournalHead != before.head || !strings.Contains(a.Message, "after") {
		t.Errorf("ack = %+v", a)
	}
	check("unknown run", serve.RefusalNotFound, 1, "20200101-000000-aaaaaa")
	check("usage", serve.RefusalBadDecision, 2, id, "--reason", "no decision")
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}

	// Owned: the lock is held by another process.
	lock := filepath.Join(state, "runs", id, "owner.lock")
	hold := holdLock(t, lock)
	defer hold()
	check("owned", serve.RefusalRunOwned, 1, id, "--approve", "review")
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
}

func TestResumeAckPruned(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: f\ntasks:\n  - {id: a, executor: shell, command: \"false\", max_attempts: 1}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	// A run without guard copies has nothing to prune: its record is
	// stored as a prune stores it, which is what resume refuses on.
	db, err := sql.Open("sqlite", filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO execution_events(run_id, type, payload, at)
		SELECT run_id, 'run.pruned', '{}', at FROM execution_events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, id); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ack := filepath.Join(dir, "ack.json")
	if _, errOut, code := gogol(t, dir, "resume", id, "--retry", "a", "--ack-file", ack, "--state-dir", state); code != 2 {
		t.Fatalf("resume: %d\n%s", code, errOut)
	}
	if a := readAck(t, ack); a.Decision != serve.AckRefused || a.Reason != serve.RefusalPruned {
		t.Errorf("ack = %+v", a)
	}
}

// holdLock holds an exclusive flock on path from a child process, as an
// orchestrator does, until the returned function is called.
func holdLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() { f.Close() }
}

// An acknowledgement file left by an earlier resume is never taken for
// this one's: resume refuses before it touches the run, and leaves the
// file as it is.
func TestResumeAckFileExists(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	before := journalOf(t, state, id)
	ack := filepath.Join(dir, "ack.json")
	earlier := []byte(`{"decision":"accepted","journal_seq":1,"journal_head":"` + strings.Repeat("ab", 32) + `"}` + "\n")
	if err := os.WriteFile(ack, earlier, 0o600); err != nil {
		t.Fatal(err)
	}
	_, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--reason", "checked",
		"--expect-head", before.head, "--ack-file", ack, "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--ack-file "+ack+" already exists") {
		t.Fatalf("resume: %d\n%s", code, errOut)
	}
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
	if b, _ := os.ReadFile(ack); string(b) != string(earlier) {
		t.Errorf("the earlier acknowledgement was changed: %s", b)
	}
	// A dangling link is a file too.
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := gogol(t, dir, "resume", id, "--approve", "review", "--ack-file", link, "--state-dir", state); code != 2 {
		t.Errorf("dangling link: %d\n%s", code, errOut)
	}
	if _, err := os.Lstat(filepath.Join(dir, "nowhere")); err == nil {
		t.Error("written through the link")
	}
}

// A new limit is a decision of its own: its reason is recorded with it.
func TestResumeReasonWithALimitOnly(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	if _, errOut, code := gogol(t, dir, "resume", id, "--reason", "why", "--state-dir", state); code != 2 ||
		!strings.Contains(errOut, "--reason needs a decision or a new limit") {
		t.Fatalf("reason alone: %d\n%s", code, errOut)
	}
	ack := filepath.Join(dir, "ack.json")
	out, errOut, code := gogol(t, dir, "resume", id, "--max-agent-runs", "5", "--reason", "one more look",
		"--expect-head", journalOf(t, state, id).head, "--ack-file", ack, "--state-dir", state)
	if code == 2 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	seq, hash := eventOf(t, state, id, "run.limits")
	if a := readAck(t, ack); a.Decision != serve.AckAccepted || a.JournalSeq != seq || a.JournalHead != hash {
		t.Errorf("ack = %+v, want run.limits %d", a, seq)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var payload string
	if err := db.QueryRow(`SELECT payload FROM execution_events WHERE seq = ?`, seq).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"operator_reason":"one more look"`) {
		t.Errorf("run.limits = %s", payload)
	}
}
