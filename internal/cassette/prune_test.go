//go:build unix

package cassette

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// prunedStore serves one hand-built run of task t for Export.
type prunedStore struct {
	run  runmodel.RunRecord
	atts []runmodel.AttemptRecord
	evs  []runmodel.EventRecord
}

func (f prunedStore) GetRun(context.Context, string) (runmodel.RunRecord, error) { return f.run, nil }
func (f prunedStore) Attempts(_ context.Context, _, task string) ([]runmodel.AttemptRecord, error) {
	if task != "t" {
		return nil, nil
	}
	return f.atts, nil
}
func (f prunedStore) Checks(context.Context, int64) ([]runmodel.CheckRecord, error) { return nil, nil }
func (f prunedStore) Events(context.Context, string) ([]runmodel.EventRecord, error) {
	return f.evs, nil
}

const prunedRunID = "20261214-000000-aaaaaa"

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func snapOf(files map[string]string) *snapshot.Snapshot {
	s := &snapshot.Snapshot{Files: map[string]snapshot.Entry{}}
	for p, c := range files {
		s.Files[p] = *entry(c)
	}
	return s
}

// writeCopies writes the copies of files into dir as guard does.
func writeCopies(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		os.MkdirAll(filepath.Dir(snapshot.CopyPath(dir, p)), 0o700)
		if err := os.WriteFile(snapshot.CopyPath(dir, p), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// prunedFixture is a run of one reviewed task t in a loop without
// rollback: attempt 1 changes x, attempt 2 reverts x to its task-start
// content and changes y, and is reviewed. The review's after copies hold
// only y (the paths that differ from the task start), so attempt 2's delta
// needs x from the task-start copies guard/t.1/files. repo holds the base
// commit and a commit of attempt 2's tree.
func prunedFixture(t *testing.T) (s prunedStore, state, repo, commit2 string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	state, repo = t.TempDir(), t.TempDir()
	start := map[string]string{"x": "orig\n", "y": "y0\n"}
	mid := map[string]string{"x": "changed\n", "y": "y0\n"}
	end := map[string]string{"x": "orig\n", "y": "y1\n"}

	for p, c := range start {
		os.WriteFile(filepath.Join(repo, p), []byte(c), 0o644)
	}
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(repo, "y"), []byte(end["y"]), 0o644)
	gitIn(t, repo, "commit", "-q", "-am", "attempt 2")
	commit2 = gitIn(t, repo, "rev-parse", "HEAD")

	runDir := filepath.Join(state, "runs", prunedRunID)
	g1, g2 := filepath.Join(runDir, "guard", "t.1"), filepath.Join(runDir, "guard", "t.2")
	rv := filepath.Join(runDir, "review", "t.2")
	for _, d := range []string{g1, g2, rv} {
		os.MkdirAll(d, 0o700)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(guard.SaveFile(snapOf(start), filepath.Join(g1, "snapshot.json")))
	writeCopies(t, g1, start)
	must(guard.SaveFile(snapOf(mid), filepath.Join(g1, "end.json")))
	must(guard.SaveFile(snapOf(mid), filepath.Join(g2, "snapshot.json")))
	writeCopies(t, g2, mid)
	must(guard.SaveFile(snapOf(end), filepath.Join(g2, "end.json")))
	must(guard.SaveFile(snapOf(end), filepath.Join(rv, "tree.json")))
	must(os.WriteFile(filepath.Join(rv, "base.json"), []byte(`{"base_attempt": 1}`), 0o600))
	writeCopies(t, filepath.Join(rv, "after"), map[string]string{"y": end["y"]})

	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\ntasks:\n  - {id: t, executor: agent, runner: fake, prompt: p.md, max_iterations: 2, checks: [{name: c, command: \"true\"}], review: {runner: fake, prompt: r.md}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := json.Marshal(w)
	atts := []runmodel.AttemptRecord{}
	for n := 1; n <= 2; n++ {
		art := filepath.Join(runDir, "artifacts", "t", string(rune('0'+n)))
		os.MkdirAll(art, 0o700)
		os.WriteFile(filepath.Join(art, "prompt.md"), []byte("do it\n"), 0o600)
		os.MkdirAll(filepath.Join(runDir, "logs"), 0o700)
		rel := filepath.Join("runs", prunedRunID, "logs", "t."+string(rune('0'+n)))
		os.WriteFile(filepath.Join(state, rel+".stdout.log"), []byte("{}\n"), 0o600)
		os.WriteFile(filepath.Join(state, rel+".stderr.log"), nil, 0o600)
		zero := 0
		fin := time.Now()
		atts = append(atts, runmodel.AttemptRecord{ID: int64(n), RunID: prunedRunID, TaskID: "t", N: n, Iteration: n,
			Outcome: executor.OutcomeSucceeded, ExitCode: &zero, FinishedAt: &fin,
			StdoutPath: rel + ".stdout.log", StderrPath: rel + ".stderr.log"})
	}
	wt := filepath.Join(t.TempDir(), "gone") // the worktree was removed: no live source
	s = prunedStore{run: runmodel.RunRecord{ID: prunedRunID, Name: "t", Status: runmodel.RunSucceeded, Snapshot: snap,
		SHA256: sha256Hex(snap), WorkDir: wt, Worktree: &runmodel.Worktree{Root: wt, Branch: "gogol/" + prunedRunID, BaseCommit: base}},
		atts: atts}
	return s, state, repo, commit2
}

func exportOf(t *testing.T, s prunedStore, state, repo string, allow bool) (string, ExportResult, error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cas")
	res, err := Export(context.Background(), s, ExportOptions{Repository: gitrepo.New(), StateDir: state, RunID: prunedRunID, Dir: dir, Repo: repo,
		Home: t.TempDir(), AllowIncomplete: allow})
	return dir, res, err
}

func deltaSource(t *testing.T, cas string, n int) string {
	t.Helper()
	var rec Recording
	if err := readJSON(filepath.Join(cas, recordingDir("t", n, false), recordingName), &rec); err != nil {
		t.Fatal(err)
	}
	return rec.DeltaSource
}

// "Attempt that needed a pruned copy": attempt 2 can only be
// rebuilt with a task-start copy the prune removed; export refuses (exit
// 2) naming the copy and the prune with its time.
func TestExportAttemptThatNeededPrunedCopy(t *testing.T) {
	s, state, repo, _ := prunedFixture(t)
	// Before the prune both attempts are rebuilt from the copies.
	cas, _, err := exportOf(t, s, state, repo, false)
	if err != nil {
		t.Fatalf("export before the prune: %v", err)
	}
	if src := deltaSource(t, cas, 2); src != "review" {
		t.Errorf("attempt 2 delta source = %q, want review", src)
	}

	for _, n := range []string{"t.1", "t.2"} {
		os.RemoveAll(filepath.Join(state, "runs", prunedRunID, "guard", n, "files"))
	}
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.Local)
	s.evs = []runmodel.EventRecord{{Seq: 9, RunID: prunedRunID, Type: runmodel.EventPruned, At: at,
		Payload: `{"dirs":["guard/t.1/files","guard/t.2/files"],"files":4,"bytes":20,"status":"succeeded"}`}}
	_, _, err = exportOf(t, s, state, repo, false)
	var ref *RefusedError
	if !errors.As(err, &ref) {
		t.Fatalf("export of the pruned run: %v", err)
	}
	if !strings.Contains(ref.Msg, "run "+prunedRunID+" was pruned 2026-12-14 09:30:00: 2 attempt(s) cannot be rebuilt from what remains") ||
		!strings.Contains(ref.Msg, "export a run before pruning it, or use --allow-incomplete") {
		t.Errorf("refusal: %s", ref.Msg)
	}
	var line2 string
	for _, l := range ref.Incomplete {
		if strings.HasPrefix(l, "t attempt 2:") {
			line2 = l
		}
	}
	if !strings.Contains(line2, "no stored copy of x") || !strings.HasSuffix(line2, "; the run's guard copies were pruned 2026-12-14 09:30:00 (gogol prune)") {
		t.Errorf("attempt 2 reason: %q (all: %q)", line2, ref.Incomplete)
	}
}

// "Next source used after a missing copy": the review's
// manifest hashes to attempt 2's target but a task-start copy is gone; the
// run commit rebuilds the same tree and supplies the delta.
func TestExportNextSourceAfterMissingCopy(t *testing.T) {
	s, state, repo, commit2 := prunedFixture(t)
	s.atts[1].CommitSHA = commit2
	os.RemoveAll(filepath.Join(state, "runs", prunedRunID, "guard", "t.1", "files"))
	cas, res, err := exportOf(t, s, state, repo, true)
	if err != nil {
		t.Fatal(err)
	}
	if src := deltaSource(t, cas, 2); src != "run commit "+short(commit2) {
		t.Errorf("attempt 2 delta source = %q, want the run commit", src)
	}
	for _, l := range res.Incomplete {
		if strings.HasPrefix(l, "t attempt 2:") {
			t.Errorf("attempt 2 is incomplete: %s", l)
		}
		if strings.Contains(l, "pruned") {
			t.Errorf("a run never pruned names a prune: %s", l)
		}
	}
	var entries []DeltaEntry
	if err := readJSON(filepath.Join(cas, recordingDir("t", 2, false), deltaName), &entries); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.After != nil {
			if b, err := os.ReadFile(filepath.Join(cas, blobsDir, e.After.Hash)); err != nil || sha256Hex(b) != e.After.Hash {
				t.Errorf("blob of %s: %v", e.Path, err)
			}
		}
	}
	if len(entries) != 2 {
		t.Errorf("delta: %+v", entries)
	}
}
