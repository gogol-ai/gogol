//go:build unix

package verify_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Verifying an uncommitted final tree at a dangling snapshot of the run's
// worktree.

// leftoversWF ends with a non-guarded shell task that modifies a tracked
// file, writes an untracked and an ignored one and deletes a tracked one:
// all left uncommitted in the worktree.
const leftoversWF = tddWF + `  - id: notes
    executor: shell
    depends_on: [implement]
    command: "printf 'n\n' > notes.txt; printf 'more\n' >> README; printf 'l\n' > x.log; rm -f old.txt"
    checks:
      - {name: notes, command: "test -s notes.txt"}
`

var leftoverFiles = map[string]string{"README": "r\n", "old.txt": "old\n", ".gitignore": "*.log\n"}

func leftoverRun(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, leftoversWF, leftoverFiles)
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	return f
}

// repoState is what verify must not change in the repository: every ref
// and reflog, the run worktree's index and HEAD, the content, mode and
// time of its files, and what git status says there.
func (f *fixture) repoState() string {
	f.t.Helper()
	t := f.t
	var b strings.Builder
	b.WriteString(git(t, f.top, "for-each-ref", "--format=%(refname) %(objectname)"))
	common := git(t, f.wt.Root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	gitDir := git(t, f.wt.Root, "rev-parse", "--path-format=absolute", "--git-dir")
	_ = filepath.WalkDir(filepath.Join(common, "logs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(p)
			fmt.Fprintf(&b, "\nreflog %s %q", p, data)
		}
		return nil
	})
	for _, n := range []string{"index", "HEAD"} {
		data, err := os.ReadFile(filepath.Join(gitDir, n))
		fmt.Fprintf(&b, "\n%s %x %v", n, data, err)
	}
	var files []string
	_ = filepath.WalkDir(f.wt.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return nil
		}
		var data []byte
		if fi.Mode().IsRegular() {
			data, _ = os.ReadFile(p)
		}
		files = append(files, fmt.Sprintf("%s %v %d %q", p, fi.Mode(), fi.ModTime().UnixNano(), data))
		return nil
	})
	sort.Strings(files)
	b.WriteString("\n" + strings.Join(files, "\n"))
	b.WriteString("\nstatus " + git(t, f.wt.Root, "--no-optional-locks", "status", "--porcelain=v1"))
	return b.String()
}

// verdict is the report's verdict line.
func verdict(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "verify: ") {
			return lines[i]
		}
	}
	return ""
}

func snapshotOf(t *testing.T, p map[string]any) map[string]any {
	t.Helper()
	s, _ := p["snapshot"].(map[string]any)
	if s == nil {
		t.Fatalf("no snapshot in %v", p)
	}
	return s
}

func TestSnapshotVerifiesLeftovers(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	tip := git(t, f.top, "rev-parse", "refs/heads/"+f.wt.Branch)
	before, records := f.repoState(), f.dump()
	rep, out := f.verify(verify.Request{ExpectHead: f.headSave})
	wantExit(t, rep, out, 0, "Target:    snapshot ", " of the worktree (uncommitted, 3 paths) on branch "+f.wt.Branch+" tip "+tip[:12],
		"Sandbox:   none (forced off by the test): checks ran unconfined", "of the worktree holds the final anchor (uncommitted)",
		"notes      check notes", "implement  check tests")
	p, ok := f.lastEvent(runmodel.EventVerified)
	if !ok {
		t.Fatal("no event")
	}
	sn := snapshotOf(t, p)
	s := p["target"].(string)
	if p["target_source"] != "snapshot" || sn["commit"] != s || sn["parent"] != tip || sn["uncommitted_paths"] != float64(3) ||
		p["sandbox"] != "none" || p["result"] != "verified" {
		t.Errorf("event = %v", p)
	}
	if got := verdict(out); got != "verify: verified at "+s[:12]+", uncommitted: 3 reproduced (run succeeded)" {
		t.Errorf("verdict line = %q", got)
	}
	if !strings.Contains(out, "notes      check notes          pass 0             pass 0             reproduced  at "+s[:12]) {
		t.Errorf("the leftovers' check did not run at the snapshot:\n%s", out)
	}
	// The snapshot holds the leftovers, not the ignored file.
	ls := git(t, f.top, "ls-tree", "-r", "--name-only", s)
	if !strings.Contains(ls, "notes.txt") || strings.Contains(ls, "x.log") || strings.Contains(ls, "old.txt") {
		t.Errorf("snapshot tree:\n%s", ls)
	}
	if git(t, f.top, "rev-parse", s+"^{tree}") != sn["git_tree"] {
		t.Error("git_tree is not the snapshot's tree")
	}
	// Nothing changed but the object store and the one event.
	if after := f.repoState(); after != before {
		t.Errorf("the repository changed:\n%s\n---\n%s", before, after)
	}
	if f.dump() != records {
		t.Error("records changed")
	}
	git(t, f.top, "cat-file", "-e", s)
	if strings.Contains(git(t, f.top, "rev-list", "--all", "--reflog"), s) || strings.Contains(git(t, f.top, "worktree", "list", "--porcelain"), s) {
		t.Error("the snapshot is referenced")
	}
	if f.worktreeListed() {
		t.Error("temporary worktree left")
	}
	if left, _ := filepath.Glob(filepath.Join(f.state, "verify", f.id, "*", "snapshot.index*")); len(left) != 0 {
		t.Errorf("index left: %v", left)
	}
	st := f.store()
	es, _ := st.ChainEntries(context.Background(), f.id)
	st.Close()
	if r := journal.Verify(es); !r.OK() {
		t.Errorf("chain: %+v", r.Break)
	}

	// Verified again: the same snapshot commit.
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)
	if p2, _ := f.lastEvent(runmodel.EventVerified); p2["target"] != s {
		t.Errorf("second snapshot %v, first %s", p2["target"], s)
	}

	// An ignored file added after the run changes nothing.
	write(t, f.wt.Root, "late.log", "x\n")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)

	// land is unchanged: its land commit has the snapshot's git tree.
	st = f.store()
	eng := newEngine(st, map[string]engine.Executor{workflow.ExecutorShell: &shell.Executor{}}, f.state, nil)
	res, err := eng.Land(context.Background(), land.Request{RunID: f.id, CheckoutDir: f.top})
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !res.LandCommitNew || git(t, f.top, "rev-parse", res.LandCommit+"^{tree}") != sn["git_tree"] || res.LandCommit == s {
		t.Errorf("land commit %s (new %v), snapshot tree %v", res.LandCommit, res.LandCommitNew, sn["git_tree"])
	}
}

func TestSnapshotWorktreeChangedAfterRun(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	write(t, f.wt.Root, "notes.txt", "edited\n")
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "the run's worktree does not hold the run's final anchor (task notes, attempt 1): changed after the run",
		"changed paths unknown; uncommitted paths (3): README, notes.txt, old.txt", "notes.txt")
	if p, _ := f.lastEvent(runmodel.EventVerified); p["target_source"] != "snapshot" || p["result"] != "mismatch" {
		t.Errorf("event = %v", p)
	}
	s := rep.Snapshot
	if got := verdict(out); got != "verify: not verified at "+s+", uncommitted: 2 reproduced, 1 could not run, 1 tree mismatch (run succeeded)" {
		t.Errorf("verdict line = %q", got)
	}
	write(t, f.wt.Root, "notes.txt", "n\n")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 0)

	// A file added.
	write(t, f.wt.Root, "added.txt", "a\n")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "changed after the run", "added.txt")
	os.Remove(filepath.Join(f.wt.Root, "added.txt"))

	// A tracked file removed.
	os.Remove(filepath.Join(f.wt.Root, "README"))
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "changed after the run")
	write(t, f.wt.Root, "README", "r\nmore\n")

	// All leftovers reverted: no snapshot, and the tip lacks the anchor.
	git(t, f.wt.Root, "checkout", "-q", "--", ".")
	git(t, f.wt.Root, "clean", "-qfd")
	rep, out = f.verify(verify.Request{})
	wantExit(t, rep, out, 1, "Target:    branch", "the target does not hold the run's final anchor")
}

func TestSnapshotChangedWhileReading(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	rep, out, err := f.verifyWith(context.Background(), verify.Request{}, func(d *verify.Deps) {
		d.Hook = func(stage, _, _ string) {
			if stage == "snapshot" {
				write(t, f.wt.Root, "during.txt", "x\n")
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	wantExit(t, rep, out, 2, "worktree", "the worktree changed while verify read it", "holds the final anchor (uncommitted)")
	if got := verdict(out); got != "verify: cannot verify at "+rep.Snapshot+", uncommitted: 3 reproduced (run succeeded)" {
		t.Errorf("verdict line = %q", got)
	}
}

func TestSnapshotWorktreeGone(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	if _, err := worktree.RemoveWith(context.Background(), f.wt.Root, f.wt.Branch, worktree.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 2, "Target:    branch", "the final tree was never committed and the run's worktree is gone",
		"implement  check tests", "reproduced")
	if strings.Contains(out, "after gogol land") {
		t.Errorf("old refusal:\n%s", out)
	}

	// A committed final anchor, the tip reset past it, the worktree gone.
	g := newFixture(t, tddWF, nil)
	if res := g.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	if _, err := worktree.RemoveWith(context.Background(), g.wt.Root, g.wt.Branch, worktree.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if git(t, g.top, "branch", "--list", g.wt.Branch) == "" {
		t.Fatal("branch deleted")
	}
	git(t, g.top, "branch", "-f", g.wt.Branch, g.attempt("tests").CommitSHA)
	rep, out = g.verify(verify.Request{})
	wantExit(t, rep, out, 1, "the target does not hold the run's final anchor")
}

func TestSnapshotNotBuilt(t *testing.T) {
	t.Parallel()
	// A failed run with leftovers.
	y := tddWF + `  - {id: notes, executor: shell, depends_on: [implement], command: "printf 'n\n' > notes.txt; exit 1"}
`
	f := newFixture(t, y, nil)
	if res := f.run("", nil); res.Status != runmodel.RunFailed {
		t.Fatalf("run: %+v", res)
	}
	rep, out := f.verify(verify.Request{})
	if strings.Contains(out, "snapshot ") && strings.Contains(out, "of the worktree") || rep.Snapshot != "" {
		t.Errorf("snapshot of a failed run:\n%s", out)
	}
	if p, _ := f.lastEvent(runmodel.EventVerified); p["target_source"] != "branch" || p["snapshot"] != nil {
		t.Errorf("event = %v", p)
	}

	// --at the tip with leftovers: no snapshot, the tip judged.
	g := leftoverRun(t)
	tip := git(t, g.top, "rev-parse", "refs/heads/"+g.wt.Branch)
	rep, out = g.verify(verify.Request{At: tip})
	wantExit(t, rep, out, 1, "Target:    --at "+tip[:12], "the target does not hold the run's final anchor")
	if rep.Snapshot != "" {
		t.Error("snapshot with --at")
	}

	// A worktree not on its branch: no snapshot, cannot verify.
	h := leftoverRun(t)
	git(t, h.wt.Root, "checkout", "-q", "--detach")
	rep, out = h.verify(verify.Request{})
	wantExit(t, rep, out, 2, "the final tree was never committed and the run's worktree is not on its branch")
}

func TestSnapshotTaskFilter(t *testing.T) {
	t.Parallel()
	y := tddWF + `  - id: doc
    executor: agent
    runner: fake
    prompt: p.md
    depends_on: [implement]
    checks:
      - {name: doc, command: "grep -q doc doc.txt"}
`
	f := newFixture(t, y, nil)
	agent := passAgent{writes: map[string]map[string]string{"doc": {"doc.txt": "doc\n"}}}
	if res := f.run("", agent); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	if f.attempt("doc").CommitSHA != "" {
		t.Fatal("the agent task was committed")
	}
	rep, out := f.verify(verify.Request{Task: "doc"})
	wantExit(t, rep, out, 0, "doc   check doc", "reproduced  at "+rep.Snapshot)
	if rep.Snapshot == "" || !strings.Contains(verdict(out), "uncommitted: 1 reproduced (run succeeded, task doc)") {
		t.Errorf("no snapshot:\n%s", out)
	}
}

// The trusted workflow guards the last task, the run's snapshot did not:
// its change is uncommitted and judged against the snapshot.
func TestSnapshotBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rules, want string
	}{
		{`    protected_files: ["test.sh"]` + "\n", "test.sh modified"},
		{`    writes: ["notes.txt"]` + "\n", "1 path"},
	} {
		last := `  - id: notes
    executor: shell
    depends_on: [implement]
    command: "printf 'n\n' > notes.txt; printf 'x\n' >> test.sh"
`
		if tc.want == "1 path" {
			last = strings.Replace(last, `; printf 'x\n' >> test.sh`, "", 1)
		}
		f := newFixture(t, tddWF+last+tc.rules, nil)
		if res := f.run(tddWF+last, nil); res.Status != runmodel.RunSucceeded {
			t.Fatalf("run: %+v", res)
		}
		rep, out := f.verify(verify.Request{})
		if rep.Snapshot == "" {
			t.Fatalf("no snapshot:\n%s", out)
		}
		found := false
		for _, it := range rep.Items {
			if it.Task == "notes" && it.What == "boundary" && strings.Contains(it.Now, tc.want) {
				found = true
				if tc.want == "1 path" && it.Kind != verify.KindHeld || tc.want != "1 path" && it.Kind != verify.KindViolation {
					t.Errorf("boundary row %+v", it)
				}
			}
		}
		if !found {
			t.Errorf("no boundary row %q:\n%s", tc.want, out)
		}
	}
}

func TestSnapshotOutsideWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `
  - {id: build, executor: shell, command: "printf 'b\n' > out.txt", checks: [{name: out, command: "test -s out.txt"}]}
`, map[string]string{"svc/keep": "k\n", "top.txt": "t\n"})
	f.id = engine.NewRunID(time.Now())
	base := git(t, f.top, "rev-parse", "HEAD")
	root := filepath.Join(f.state, "worktrees", f.id)
	if err := worktree.Create(context.Background(), f.top, root, worktree.Branch(f.id), base); err != nil {
		t.Fatal(err)
	}
	f.wt = &runmodel.Worktree{Root: root, Branch: worktree.Branch(f.id), BaseCommit: base}
	f.workDir = filepath.Join(root, "svc")
	if res := f.runIn("", nil, f.wt); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	write(t, root, "top.txt", "changed outside\n")
	rep, out := f.verify(verify.Request{})
	wantExit(t, rep, out, 0, "uncommitted paths outside the run's working directory are not in the snapshot", "top.txt")
	p, _ := f.lastEvent(runmodel.EventVerified)
	if got := git(t, f.top, "show", p["target"].(string)+":top.txt"); got != "t" {
		t.Errorf("top.txt in the snapshot = %q", got)
	}
}

// An owned run with leftovers: refused before any git command, so no
// object is written.
func TestSnapshotOwnedRun(t *testing.T) {
	t.Parallel()
	f := leftoverRun(t)
	objects := func() string {
		var list []string
		_ = filepath.WalkDir(filepath.Join(f.top, ".git", "objects"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				list = append(list, p)
			}
			return nil
		})
		sort.Strings(list)
		return git(t, f.top, "count-objects", "-v") + strings.Join(list, "\n")
	}
	before := objects()
	release, err := rundir.Lock(f.state, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, _, err = f.verifyWith(context.Background(), verify.Request{}, nil)
	var ve *verify.Error
	if !errors.As(err, &ve) || !strings.Contains(err.Error(), "owned") {
		t.Errorf("err = %v", err)
	}
	if objects() != before {
		t.Error("objects written for an owned run")
	}
}

// The status line of a snapshot verification, and an older event.
func TestParseVerifiedSnapshot(t *testing.T) {
	t.Parallel()
	v, err := runmodel.ParseVerified(runmodel.EventRecord{Payload: `{"result":"verified","target":"s","target_source":"snapshot",` +
		`"snapshot":{"commit":"s","parent":"p","git_tree":"t","uncommitted_paths":3},"counts":{"reproduced":1}}`})
	if err != nil || v.TargetSource != "snapshot" || v.Snapshot == nil || *v.Snapshot != (runmodel.VerifiedSnapshot{Commit: "s", Parent: "p", GitTree: "t", UncommittedPaths: 3}) {
		t.Errorf("%+v %v", v, err)
	}
	old, err := runmodel.ParseVerified(runmodel.EventRecord{Payload: `{"result":"verified","target":"c","counts":{}}`})
	if err != nil || old.Snapshot != nil || old.TargetSource != "" || old.Target != "c" {
		t.Errorf("%+v %v", old, err)
	}
}
