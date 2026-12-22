//go:build unix

package cli

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// An event edited while the run executes (here: just before the end of
// the resume, through the test seam) makes resume report the broken chain
// on stderr instead of a head line; the exit code is the run's.
func TestBrokenChainAtEndOfResume(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	fixed := filepath.Join(dir, "fixed")
	wf := filepath.Join(dir, "wf.yaml")
	os.WriteFile(wf, []byte(`version: v1
name: fixable
tasks:
  - {id: check, executor: shell, command: "test -f `+fixed+`"}
  - {id: deploy, executor: shell, depends_on: [check], command: "echo deployed"}
`), 0o644)
	run := func(args ...string) (string, string, int) {
		var out, errb bytes.Buffer
		code := Run(context.Background(), args, &out, &errb)
		return out.String(), errb.String(), code
	}
	out, _, code := run("run", wf, "--state-dir", state)
	if code != ExitFailure || !strings.Contains(out, "Journal: ") {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]

	var edited int64
	beforeJournalCheck = func(runID string) {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(`SELECT MIN(seq) FROM execution_events WHERE run_id = ? AND type = 'task.running'`, runID).Scan(&edited); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE execution_events SET payload = '{"from":"pending","to":"running","attempt":9}' WHERE seq = ?`, edited); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeJournalCheck = nil })
	os.WriteFile(fixed, nil, 0o644)
	out, errOut, code := run("resume", id, "--retry", "check", "--state-dir", state)
	if code != ExitOK {
		t.Fatalf("resume exit code %d, want the run's 0\n%s\n%s", code, out, errOut)
	}
	if strings.Contains(out, "Journal:") {
		t.Errorf("a head line was printed over a broken chain:\n%s", out)
	}
	want := fmt.Sprintf("gogol: journal of run %s is broken at seq %d (task.running, task check): ", id, edited)
	if !strings.Contains(errOut, want) || !strings.Contains(errOut, "check with gogol journal "+id) {
		t.Errorf("stderr lacks %q:\n%s", want, errOut)
	}
}

func TestJournalLine(t *testing.T) {
	t.Parallel()
	h := strings.Repeat("ab", 32)
	for _, c := range []struct {
		total, old int
		head, want string
	}{
		{23, 0, h, "Journal: 23 events, head " + h},
		{17, 12, h, "Journal: 17 events (12 before chaining), head " + h},
		{5, 5, "", "Journal: 5 events, not chained (recorded before journal chaining)"},
		{1, 0, h, "Journal: 1 event, head " + h},
	} {
		if got := journalLine("Journal:", c.total, c.old, c.head); got != c.want {
			t.Errorf("journalLine(%d, %d) = %q, want %q", c.total, c.old, got, c.want)
		}
	}
}
