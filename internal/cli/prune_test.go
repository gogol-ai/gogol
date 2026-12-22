//go:build unix

package cli_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/prune"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// recordRun runs wf in the replay project and returns the run id.
func recordRun(t *testing.T, dir, state, wf string, want int) string {
	t.Helper()
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != want {
		t.Fatalf("run %s: %d\n%s\n%s", wf, code, out, errOut)
	}
	return runID(t, out)
}

// keptHash hashes every path and file of a run directory except the guard
// copies (guard/<task>.<n>/files) and the lock file, plus the run's
// worktree without .git: what a prune must leave byte-identical.
func keptHash(t *testing.T, state, id string) string {
	t.Helper()
	h := sha256.New()
	for _, root := range []string{filepath.Join(state, "runs", id), worktreeOf(state, id)} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if d.IsDir() && (d.Name() == ".git" || regexp.MustCompile(`^guard/[^/]+\.[0-9]+/files$`).MatchString(filepath.ToSlash(rel))) {
				return filepath.SkipDir
			}
			if rel == "owner.lock" {
				return nil
			}
			// The diff links to guard copies go with them (run-pruning
			// "Dangling diff links removed").
			if d.Type()&fs.ModeSymlink != 0 && regexp.MustCompile(`^(review|rollback)/[^/]+\.[0-9]+/[ab]$`).MatchString(filepath.ToSlash(rel)) {
				if l, _ := os.Readlink(p); regexp.MustCompile(`/guard/[^/]+\.[0-9]+/files$`).MatchString(filepath.ToSlash(l)) {
					return nil
				}
			}
			fmt.Fprintln(h, rel, d.Type())
			switch {
			case d.Type().IsRegular():
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				h.Write(b)
			case d.Type()&fs.ModeSymlink != 0:
				l, _ := os.Readlink(p)
				fmt.Fprintln(h, l)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// guardCopies lists the guard/<task>.<n>/files directories of a run and
// sums the regular files under them.
func guardCopies(t *testing.T, state, id string) (dirs []string, files int, bytes int64) {
	t.Helper()
	ms, _ := filepath.Glob(filepath.Join(state, "runs", id, "guard", "*", "files*"))
	for _, m := range ms {
		n, b, err := prune.Measure(m)
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, m)
		files += n
		bytes += b
	}
	return dirs, files, bytes
}

func journalHead(t *testing.T, dir, state, id string) string {
	t.Helper()
	out, _, code := gogol(t, dir, "journal", id, "--state-dir", state)
	m := regexp.MustCompile(`head ([0-9a-f]{64})`).FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("journal: %d %s", code, out)
	}
	return m[1]
}

func prunedEvents(t *testing.T, state, id string) []runmodel.Pruned {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	evs, err := s.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []runmodel.Pruned
	for _, ev := range evs {
		if ev.Type == runmodel.EventPruned {
			p, err := runmodel.ParsePruned(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		}
	}
	return out
}

func listLine(t *testing.T, dir, state, id string) string {
	t.Helper()
	out, _, _ := gogol(t, dir, "list", "--state-dir", state)
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, id) {
			return l
		}
	}
	t.Fatalf("%s not listed:\n%s", id, out)
	return ""
}

// A succeeded run of the replay example (guarded plan, reviewed build that
// rolled back once, shell show) is pruned. run-pruning "Dry run of a
// succeeded run", "Dry run appends nothing", "Apply", "What remains after a
// prune", "Event after a prune", "Head saved before the prune", "Size
// shown", "Pruned twice", "Verify a pruned run", "Logs of a pruned run",
// "Land a pruned run"; "Pruned run" and "List unchanged";
// "Review evidence of a pruned run";
// "Pruned run still exportable"; resume refused.
func TestPruneSucceededRun(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	id, cas := recordAndExport(t, dir, state, "examples/replay.yaml", 0)
	runDir := filepath.Join(state, "runs", id)
	logs1, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "1", "--state-dir", state)
	logs2, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "2", "--state-dir", state)
	list := listLine(t, dir, state, id)
	if out, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 0 {
		t.Fatalf("verify before: %d\n%s\n%s", code, out, errOut)
	}
	head := journalHead(t, dir, state, id)
	kept := keptHash(t, state, id)
	dirs, files, bytes := guardCopies(t, state, id)
	if len(dirs) != 3 || bytes == 0 {
		t.Fatalf("guard copies: %v %d", dirs, bytes)
	}

	// Dry run: nothing written, not even a lock file.
	os.Remove(filepath.Join(runDir, "owner.lock"))
	gogol(t, dir, "status", id, "--state-dir", state)
	before := stateHash(t, state)
	out, errOut, code := gogol(t, dir, "prune", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(id+`\s+succeeded\s+would prune\s+\d+\.\d KB`).MatchString(out) ||
		!strings.HasSuffix(out, "nothing was deleted (run again with --apply to delete)\n") {
		t.Fatalf("dry run: %d\n%s\n%s", code, out, errOut)
	}
	if stateHash(t, state) != before {
		t.Error("the dry run changed the state directory")
	}
	if exists(filepath.Join(runDir, "owner.lock")) {
		t.Error("the dry run created a lock file")
	}
	if len(prunedEvents(t, state, id)) != 0 {
		t.Error("the dry run appended an event")
	}

	out, errOut, code = gogol(t, dir, "prune", "--apply", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(id+`\s+succeeded\s+pruned\s+\d+\.\d KB`).MatchString(out) || !strings.Contains(out, "Freed ") ||
		!strings.Contains(out, "each pruned run's journal gained one run.pruned event") {
		t.Fatalf("apply: %d\n%s\n%s", code, out, errOut)
	}
	if left, _, _ := guardCopies(t, state, id); len(left) != 0 {
		t.Errorf("copies remain: %v", left)
	}
	if keptHash(t, state, id) != kept {
		t.Error("a prune changed something besides the guard copies")
	}
	for _, f := range []string{"guard/plan.1/snapshot.json", "guard/build.1/end.json", "guard/build.2/snapshot.json", "review/build.2/diff.patch",
		"review/build.2/base.json", "review/build.2/tree.json", "rollback/build.1/changes.json"} {
		if !exists(filepath.Join(runDir, f)) {
			t.Errorf("%s is gone", f)
		}
	}
	if _, err := os.Lstat(filepath.Join(runDir, "review", "build.2", "a")); err == nil {
		t.Error("review/build.2/a remains")
	}
	if _, err := os.Lstat(filepath.Join(runDir, "rollback", "build.1", "a")); err == nil {
		t.Error("a diff link to removed copies remains")
	}
	if !strings.Contains(out, "dangling diff link") {
		t.Errorf("the links removed are not reported:\n%s", out)
	}
	if ms, _ := filepath.Glob(filepath.Join(runDir, "review", "build.2", "after", "files", "*")); len(ms) == 0 {
		t.Error("the review's after copies are gone")
	}
	evs := prunedEvents(t, state, id)
	if len(evs) != 1 || evs[0].Bytes != bytes || evs[0].Files != files || len(evs[0].Dirs) != 3 || evs[0].Status != "succeeded" || evs[0].IncludeFailed {
		t.Errorf("event: %+v (measured %d files, %d bytes)", evs, files, bytes)
	}
	for _, d := range evs[0].Dirs {
		if !regexp.MustCompile(`^guard/(plan|build)\.[12]/files$`).MatchString(d) {
			t.Errorf("listed directory %q", d)
		}
	}
	if out, _, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 || !strings.HasPrefix(out, "ok: ") {
		t.Errorf("journal: %d %s", code, out)
	}
	if out, _, code := gogol(t, dir, "journal", id, "--expect-head", head, "--state-dir", state); code != 0 || !strings.Contains(out, "1 event was appended after it") {
		t.Errorf("journal --expect-head: %d %s", code, out)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !regexp.MustCompile(`(?m)^Pruned:   guard copies removed \d{4}-\d\d-\d\d \d\d:\d\d:\d\d, \d+\.\d KB freed \(3 directories\)$`).MatchString(st) {
		t.Errorf("status:\n%s", st)
	}
	if l := listLine(t, dir, state, id); l != list {
		t.Errorf("list changed:\n%s\n%s", list, l)
	}
	if l, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "1", "--state-dir", state); l != logs1 {
		t.Errorf("logs of attempt 1 changed:\n%s\n---\n%s", logs1, l)
	}
	if l, _, _ := gogol(t, dir, "logs", id, "build", "--attempt", "2", "--state-dir", state); l != logs2 {
		t.Errorf("logs of attempt 2 changed:\n%s\n---\n%s", logs2, l)
	}
	if _, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "its guard copies were pruned") {
		t.Errorf("resume: %d %s", code, errOut)
	}
	cas2 := filepath.Join(t.TempDir(), "cas2")
	if out, errOut, code := gogol(t, dir, "cassette", "export", id, cas2, "--state-dir", state); code != 0 {
		t.Errorf("export after the prune: %d\n%s\n%s", code, out, errOut)
	} else if a, b := fileText(t, filepath.Join(cas, "cassette.json")), fileText(t, filepath.Join(cas2, "cassette.json")); a != b {
		t.Errorf("the cassette changed:\n%s\n---\n%s", a, b)
	}

	// Pruned twice: nothing freed, no event, exit 0.
	out, _, code = gogol(t, dir, "prune", id, "--apply", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(id+`\s+succeeded\s+none\s+-\s+already pruned \d{4}-\d\d-\d\d \d\d:\d\d:\d\d; nothing left`).MatchString(out) || strings.Contains(out, "Journal:") {
		t.Errorf("second prune: %d\n%s", code, out)
	}
	if n := len(prunedEvents(t, state, id)); n != 1 {
		t.Errorf("%d run.pruned events", n)
	}

	if out, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 0 || !strings.Contains(out, "verify: verified") {
		t.Errorf("verify after: %d\n%s\n%s", code, out, errOut)
	}
	if out, errOut, code := gogol(t, dir, "land", id, "--state-dir", state); code != 0 || !strings.Contains(out, "by fast-forward") {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	if out, errOut, code := gogol(t, dir, "worktree", "remove", id, "--state-dir", state); code != 0 {
		t.Errorf("worktree remove: %d\n%s\n%s", code, out, errOut)
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(st, "Pruned:") || strings.Contains(st, "incomplete") {
		t.Errorf("status after land:\n%s", st)
	}
	// Its worktree is gone: resume names the prune, not the worktree.
	if _, errOut, code := gogol(t, dir, "resume", id, "--state-dir", state); code != 2 || !strings.Contains(errOut, "its guard copies were pruned") || strings.Contains(errOut, "restore it") {
		t.Errorf("resume without a worktree: %d %s", code, errOut)
	}
}

// Statuses, a named run, the lock and --include-failed. cli "Prune with
// skipped runs", "Named run not eligible", "Never pruned";
// "Statuses skipped with reasons" (failed, needs_human), "Run being
// exported", "Named run owned", "Unknown run", "Failed runs included" (with
// a run id), "Include-failed without a selection", "Invalid duration";
// "Retry of a pruned failed run".
func TestPruneSkipsAndNamedRuns(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	a := recordRun(t, dir, state, "examples/replay.yaml", 0)
	b := recordRun(t, dir, state, "examples/replay.yaml", 0)
	h := recordRun(t, dir, state, "examples/replay.yaml", 0)
	f := recordRun(t, dir, state, "examples/replay-fail.yaml", 1)
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(context.Background(), h, runmodel.RunNeedsHuman, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if st, _, _ := gogol(t, dir, "status", a, "--state-dir", state); strings.Contains(st, "Pruned:") {
		t.Errorf("a run never pruned shows a Pruned line:\n%s", st)
	}

	out, _, code := gogol(t, dir, "prune", "--state-dir", state)
	for _, re := range []string{a + `\s+succeeded\s+would prune`, b + `\s+succeeded\s+would prune`,
		f + `\s+failed\s+skip\s+-\s+failed: can still be retried with gogol resume --retry; give --include-failed`,
		h + `\s+needs_human\s+skip\s+-\s+needs_human: waits for a decision \(gogol resume\)`, `Would free \d+\.\d KB in 2 runs`} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Errorf("dry run lacks %s:\n%s", re, out)
		}
	}
	if code != 0 {
		t.Errorf("dry run: %d", code)
	}

	// Named runs that are not eligible: exit 2, nothing changed.
	for _, run := range []string{h, f} {
		before := stateHash(t, state)
		out, errOut, code := gogol(t, dir, "prune", run, "--apply", "--state-dir", state)
		if code != 2 || !strings.Contains(out, "skip") || stateHash(t, state) != before {
			t.Errorf("prune %s --apply: %d\n%s\n%s", run, code, out, errOut)
		}
	}
	if _, errOut, code := gogol(t, dir, "prune", "20990101-000000-000000", "--state-dir", state); code != 2 || !strings.Contains(errOut, "run 20990101-000000-000000 is unknown") {
		t.Errorf("unknown run: %d %s", code, errOut)
	}

	// The lock of a is held: the named prune exits 2, a sweep skips it and
	// prunes b, skipping the failed and needs_human runs, exit 0.
	release, err := rundir.Lock(state, a)
	if err != nil {
		t.Fatal(err)
	}
	if out, _, code := gogol(t, dir, "prune", a, "--apply", "--state-dir", state); code != 2 || !strings.Contains(out, "owned by another gogol process") {
		t.Errorf("named owned run: %d\n%s", code, out)
	}
	out, errOut, code := gogol(t, dir, "prune", "--apply", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(a+`\s+succeeded\s+skip\s+-\s+owned by another gogol process`).MatchString(out) ||
		!regexp.MustCompile(b+`\s+succeeded\s+pruned`).MatchString(out) || !regexp.MustCompile(`Freed \d+\.\d KB in 1 run\n`).MatchString(out) {
		t.Errorf("sweep with an owned run: %d\n%s\n%s", code, out, errOut)
	}
	release()
	if d, _, _ := guardCopies(t, state, a); len(d) != 3 {
		t.Errorf("copies of the owned run: %v", d)
	}
	if d, _, _ := guardCopies(t, state, h); len(d) != 3 {
		t.Errorf("copies of the needs_human run: %v", d)
	}

	// A failed run with --include-failed and its id: pruned, and it can no
	// longer be resumed.
	out, errOut, code = gogol(t, dir, "prune", f, "--include-failed", "--apply", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(f+`\s+failed\s+pruned\s+.*failed: can no longer be resumed`).MatchString(out) || !strings.Contains(out, "Journal: ") {
		t.Fatalf("include-failed: %d\n%s\n%s", code, out, errOut)
	}
	if evs := prunedEvents(t, state, f); len(evs) != 1 || evs[0].Status != "failed" || !evs[0].IncludeFailed {
		t.Errorf("event: %+v", evs)
	}
	before := stateHash(t, state)
	if _, errOut, code := gogol(t, dir, "resume", f, "--retry", "build", "--state-dir", state); code != 2 || !strings.Contains(errOut, "its guard copies were pruned") {
		t.Errorf("retry of a pruned failed run: %d %s", code, errOut)
	}
	if stateHash(t, state) != before {
		t.Error("the refused resume changed the state directory")
	}

	// Usage errors.
	for _, args := range [][]string{{"--include-failed"}, {"--older-than", "soon"}, {"--older-than", "0d"}, {a, "--older-than", "1d"}, {a, b}} {
		if _, errOut, code := gogol(t, dir, append(append([]string{"prune"}, args...), "--state-dir", state)...); code != 2 || !strings.Contains(errOut, "usage: gogol prune") {
			t.Errorf("%v: %d %s", args, code, errOut)
		}
	}
	if out, _, code := gogol(t, dir, "prune", "--older-than", "1h", "--state-dir", state); code != 0 || !strings.Contains(out, "4 runs that finished less than 1h ago were not selected") {
		t.Errorf("--older-than 1h: %d\n%s", code, out)
	}
}

// "Interrupted prune finished" and "Incomplete prune
// shown": the event was appended, one copies directory was renamed and
// half removed, the others left whole; status says the prune is incomplete,
// a second prune removes the rest without a second event.
func TestPruneInterruptedIsFinished(t *testing.T) {
	t.Parallel()
	dir, state, _ := replayProject(t)
	id := recordRun(t, dir, state, "examples/replay.yaml", 0)
	runDir := filepath.Join(state, "runs", id)
	_, files, bytes := guardCopies(t, state, id)
	s, err := sqlite.Open(context.Background(), filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	p := runmodel.Pruned{Dirs: []string{"guard/build.1/files", "guard/build.2/files", "guard/plan.1/files"}, Files: files, Bytes: bytes, Status: "succeeded"}
	if err := s.AppendRunEvent(context.Background(), id, runmodel.EventPruned, p.Detail(), time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	half := filepath.Join(runDir, "guard", "build.1", "files.pruning")
	if err := os.Rename(filepath.Join(runDir, "guard", "build.1", "files"), half); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(half, "README")); err != nil {
		t.Fatal(err)
	}
	st, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(st, "; incomplete: 3 of 3 directories remain (run gogol prune "+id+" --apply again)") {
		t.Errorf("status of an interrupted prune:\n%s", st)
	}
	out, errOut, code := gogol(t, dir, "prune", id, "--apply", "--state-dir", state)
	if code != 0 || !regexp.MustCompile(id+`\s+succeeded\s+finished\s+\S+ \S+\s+finished the prune of `).MatchString(out) || strings.Contains(out, "Journal:") {
		t.Errorf("finishing prune: %d\n%s\n%s", code, out, errOut)
	}
	if left, _, _ := guardCopies(t, state, id); len(left) != 0 {
		t.Errorf("copies remain: %v", left)
	}
	if n := len(prunedEvents(t, state, id)); n != 1 {
		t.Errorf("%d run.pruned events", n)
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(st, "incomplete") || !strings.Contains(st, "(3 directories)") {
		t.Errorf("status after finishing:\n%s", st)
	}
}

// "Removal fails": a copies directory that cannot be removed
// is named, the others are removed, exit 1; once removable, a second prune
// finishes it without a second event.
func TestPruneRemovalFails(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root removes read-only directories")
	}
	dir, state, _ := replayProject(t)
	id := recordRun(t, dir, state, "examples/replay.yaml", 0)
	locked := filepath.Join(state, "runs", id, "guard", "build.1", "files", "examples")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { makeWritable(state) })
	out, errOut, code := gogol(t, dir, "prune", id, "--apply", "--state-dir", state)
	if code != 1 || !strings.Contains(out, "could not remove guard/build.1/files") {
		t.Errorf("failed removal: %d\n%s\n%s", code, out, errOut)
	}
	for _, d := range []string{"guard/plan.1/files", "guard/build.2/files"} {
		if exists(filepath.Join(state, "runs", id, d)) {
			t.Errorf("%s remains", d)
		}
	}
	if st, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(st, "incomplete: 1 of 3 directories remain") {
		t.Errorf("status:\n%s", st)
	}
	makeWritable(state)
	if out, _, code := gogol(t, dir, "prune", id, "--apply", "--state-dir", state); code != 0 || !strings.Contains(out, "finished") {
		t.Errorf("second prune: %d\n%s", code, out)
	}
	if left, _, _ := guardCopies(t, state, id); len(left) != 0 {
		t.Errorf("copies remain: %v", left)
	}
	if n := len(prunedEvents(t, state, id)); n != 1 {
		t.Errorf("%d run.pruned events", n)
	}
}

// makeWritable restores write permission on every directory under dir.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

// No state: no runs, exit 0; with a run id, exit 2.
func TestPruneWithoutState(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "none")
	if out, _, code := gogol(t, t.TempDir(), "prune", "--state-dir", state); code != 0 || !strings.HasPrefix(out, "no runs") {
		t.Errorf("no state: %d %s", code, out)
	}
	if _, errOut, code := gogol(t, t.TempDir(), "prune", "20990101-000000-000000", "--state-dir", state); code != 2 || !strings.Contains(errOut, "unknown") {
		t.Errorf("no state, named run: %d %s", code, errOut)
	}
	if exists(state) {
		t.Error("prune created the state directory")
	}
}

// "Prune in the usage text".
func TestPruneInUsage(t *testing.T) {
	out, _, _ := inproc(t, "--help")
	for _, want := range []string{"gogol prune [<run-id>]", "--older-than DUR", "--include-failed", "--apply",
		"without --apply it\nonly reports", "removes only the guard copies", "cannot be resumed", "For prune: 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
}
