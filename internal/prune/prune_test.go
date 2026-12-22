//go:build unix

package prune

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{"14d": 14 * 24 * time.Hour, "1d": 24 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute, "1h30m": 90 * time.Minute} {
		if got, err := ParseAge(in); err != nil || got != want {
			t.Errorf("ParseAge(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"soon", "", "0", "0d", "0s", "-1h", "-3d", "d", "1.5d", "14 d", "14D", "99999999999d"} {
		if _, err := ParseAge(in); !errors.Is(err, ErrUsage) {
			t.Errorf("ParseAge(%q) = %v, want a usage error", in, err)
		}
	}
}

func TestOptionsCheck(t *testing.T) {
	for _, tc := range []struct {
		o    Options
		want string
	}{
		{Options{}, ""},
		{Options{RunID: "r"}, ""},
		{Options{RunID: "r", IncludeFailed: true}, ""},
		{Options{OlderThan: time.Hour, IncludeFailed: true}, ""},
		{Options{IncludeFailed: true}, "--include-failed needs a run id or --older-than"},
		{Options{RunID: "r", OlderThan: time.Hour}, "a run id and --older-than cannot be combined"},
	} {
		err := tc.o.Check()
		if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%+v: %v, want %q", tc.o, err, tc.want)
		}
	}
}

func finished(now time.Time, ago time.Duration) *time.Time {
	t := now.Add(-ago)
	return &t
}

// "Older than", a run without finished_at and "Unknown run".
func TestSelect(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	runs := []runmodel.RunRecord{
		{ID: "new", Status: runmodel.RunSucceeded, FinishedAt: finished(now, 2*day)},
		{ID: "old", Status: runmodel.RunSucceeded, FinishedAt: finished(now, 20*day)},
		{ID: "unfinished", Status: runmodel.RunRunning},
		{ID: "oldfail", Status: runmodel.RunFailed, FinishedAt: finished(now, 10*day)},
	}
	ids := func(rs []runmodel.RunRecord) string {
		var s []string
		for _, r := range rs {
			s = append(s, r.ID)
		}
		return strings.Join(s, ",")
	}
	sel, recent, err := Select(runs, Options{OlderThan: 14 * day}, now)
	if err != nil || ids(sel) != "old" || recent != 2 {
		t.Errorf("--older-than 14d: %s, %d recent, %v", ids(sel), recent, err)
	}
	sel, recent, _ = Select(runs, Options{OlderThan: 7 * day, IncludeFailed: true}, now)
	if ids(sel) != "old,oldfail" || recent != 1 {
		t.Errorf("--older-than 7d: %s, %d recent", ids(sel), recent)
	}
	if sel, _, _ = Select(runs, Options{}, now); ids(sel) != "new,old,unfinished,oldfail" {
		t.Errorf("all: %s", ids(sel))
	}
	if sel, _, _ = Select(runs, Options{RunID: "unfinished"}, now); ids(sel) != "unfinished" {
		t.Errorf("named: %s", ids(sel))
	}
	if _, _, err := Select(runs, Options{RunID: "20990101-000000-000000"}, now); !errors.Is(err, ErrUnknownRun) {
		t.Errorf("unknown run: %v", err)
	}
}

// "Statuses skipped with reasons", "Failed runs included" and
// "Replayed and unlanded runs" (eligibility goes by status only).
func TestIneligible(t *testing.T) {
	for _, tc := range []struct {
		status        runmodel.RunStatus
		include, own  bool
		want          string // "" eligible
		wantResumable bool
	}{
		{runmodel.RunSucceeded, false, false, "", false},
		{runmodel.RunSucceeded, false, true, "owned by another gogol process", false},
		{runmodel.RunFailed, false, false, "failed: can still be retried with gogol resume --retry; give --include-failed", true},
		{runmodel.RunFailed, true, false, "", false},
		{runmodel.RunNeedsHuman, true, false, "needs_human: waits for a decision (gogol resume)", true},
		{runmodel.RunInterrupted, true, false, "interrupted: can still be resumed (gogol resume)", true},
		{runmodel.RunCancelled, true, false, "cancelled: can still be resumed (gogol resume)", true},
		{runmodel.RunRunning, true, false, "running (no orchestrator): resume or decide it first", true},
		{runmodel.RunRunning, true, true, "owned by another gogol process", false},
	} {
		got := Ineligible(tc.status, tc.include, tc.own)
		if tc.want == "" && got != "" || tc.want != "" && !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s include=%v owned=%v: %q, want %q", tc.status, tc.include, tc.own, got, tc.want)
		}
		if tc.wantResumable && !strings.Contains(got, "resume") {
			t.Errorf("%s: %q does not say how the run can continue", tc.status, got)
		}
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Scan and Measure: sizes and counts exact; a guard entry that is a link to
// a directory outside the state directory is named and its target
// untouched; a link inside files is counted as nothing and not followed;
// outputs/<task>/<n>/files is never a candidate; entries that are not
// <task>.<n> are ignored.
func TestScan(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "runs", "r")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "precious"), strings.Repeat("p", 1000))
	write(t, filepath.Join(runDir, "guard", "plan.1", "snapshot.json"), "{}")
	write(t, filepath.Join(runDir, "guard", "plan.1", "files", "a"), "12345")
	write(t, filepath.Join(runDir, "guard", "plan.1", "files", "sub", "b"), "123")
	os.Symlink(outside, filepath.Join(runDir, "guard", "plan.1", "files", "out"))
	os.Symlink(filepath.Join(outside, "precious"), filepath.Join(runDir, "guard", "plan.1", "files", "p"))
	write(t, filepath.Join(runDir, "guard", "build.12", "files.pruning", "c"), "1234567")
	os.MkdirAll(filepath.Join(runDir, "guard"), 0o700)
	os.Symlink(outside, filepath.Join(runDir, "guard", "implement.1"))
	write(t, filepath.Join(runDir, "guard", "other.2", "snapshot.json"), "{}")
	os.Symlink(outside, filepath.Join(runDir, "guard", "other.2", "files"))
	write(t, filepath.Join(runDir, "guard", "notes", "files", "x"), "x")
	write(t, filepath.Join(runDir, "guard", "plan.0", "files", "x"), "x")
	write(t, filepath.Join(runDir, "outputs", "plan", "1", "files", "o"), "out")

	cands, notes, exists, err := Scan(runDir)
	if err != nil || !exists {
		t.Fatal(exists, err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates: %+v", cands)
	}
	b, p := cands[0], cands[1]
	if b.Rel != "guard/build.12/files" || !b.Leftover || b.Files != 1 || b.Bytes != 7 {
		t.Errorf("leftover: %+v", b)
	}
	if p.Rel != "guard/plan.1/files" || p.Leftover || p.Files != 2 || p.Bytes != 8 {
		t.Errorf("plan.1: %+v", p)
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"guard/implement.1 is a symbolic link: left alone", "guard/other.2/files is not a directory (a symbolic link?): left alone"} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes lack %q: %q", want, notes)
		}
	}
	if _, _, exists, err := Scan(filepath.Join(t.TempDir(), "none")); exists || err != nil {
		t.Errorf("missing run directory: %v %v", exists, err)
	}
}

// memStore is an in-memory Store.
type memStore struct {
	runs map[string]runmodel.RunRecord
	evs  map[string][]runmodel.EventRecord
	seq  int64
}

func (m *memStore) ListRuns(context.Context) ([]runmodel.RunRecord, error) {
	var out []runmodel.RunRecord
	for _, r := range m.runs {
		out = append(out, r)
	}
	return out, nil
}
func (m *memStore) GetRun(_ context.Context, id string) (runmodel.RunRecord, error) {
	r, ok := m.runs[id]
	if !ok {
		return r, runmodel.ErrNotFound
	}
	return r, nil
}
func (m *memStore) Events(_ context.Context, id string) ([]runmodel.EventRecord, error) {
	return m.evs[id], nil
}
func (m *memStore) LastEvent(_ context.Context, id, typ string) (runmodel.EventRecord, bool, error) {
	evs := m.evs[id]
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == typ {
			return evs[i], true, nil
		}
	}
	return runmodel.EventRecord{}, false, nil
}
func (m *memStore) AppendRunEvent(_ context.Context, id, typ string, detail map[string]any, at time.Time) error {
	m.seq++
	b, _ := json.Marshal(detail)
	m.evs[id] = append(m.evs[id], runmodel.EventRecord{Seq: m.seq, RunID: id, Type: typ, Payload: string(b), At: at})
	return nil
}

// A run with guard copies in a state directory of hand-built runs.
func handRun(t *testing.T, state, id string, status runmodel.RunStatus, m *memStore) {
	t.Helper()
	m.runs[id] = runmodel.RunRecord{ID: id, Status: status}
	write(t, filepath.Join(state, "runs", id, "guard", "a.1", "snapshot.json"), "{}")
	write(t, filepath.Join(state, "runs", id, "guard", "a.1", "files", "f"), "content")
}

// "Statuses skipped with reasons" through the runner (dry run),
// and "Failed runs included" with --apply: a failed run is pruned and the
// result says it can no longer be resumed.
func TestRunnerStatuses(t *testing.T) {
	state := t.TempDir()
	m := &memStore{runs: map[string]runmodel.RunRecord{}, evs: map[string][]runmodel.EventRecord{}}
	ids := map[runmodel.RunStatus]string{
		runmodel.RunSucceeded:   "20261201-000000-000001",
		runmodel.RunFailed:      "20261201-000000-000002",
		runmodel.RunNeedsHuman:  "20261201-000000-000003",
		runmodel.RunInterrupted: "20261201-000000-000004",
		runmodel.RunCancelled:   "20261201-000000-000005",
	}
	for st, id := range ids {
		handRun(t, state, id, st, m)
	}
	ctx := context.Background()
	dry := &Runner{Store: m, StateDir: state}
	for st, id := range ids {
		res, err := dry.Run(ctx, m.runs[id])
		if err != nil {
			t.Fatal(err)
		}
		switch st {
		case runmodel.RunSucceeded:
			if res.Action != ActionWouldPrune || res.Bytes != 7 || res.Files != 1 || res.Dirs != 1 {
				t.Errorf("succeeded: %+v", res)
			}
		default:
			if res.Action != ActionSkip || !strings.HasPrefix(res.Detail, string(st)+":") || !strings.Contains(res.Detail, "resume") {
				t.Errorf("%s: %+v", st, res)
			}
		}
	}
	if len(m.evs) != 0 {
		t.Errorf("dry run appended events: %v", m.evs)
	}
	if _, err := os.Stat(filepath.Join(state, "runs", ids[runmodel.RunSucceeded], "owner.lock")); !os.IsNotExist(err) {
		t.Errorf("dry run created a lock file: %v", err)
	}

	apply := &Runner{Store: m, StateDir: state, IncludeFailed: true, Apply: true, Version: "test"}
	res, err := apply.Run(ctx, m.runs[ids[runmodel.RunFailed]])
	if err != nil || res.Action != ActionPruned || !res.Event || !strings.Contains(res.Detail, "can no longer be resumed") {
		t.Fatalf("failed run with --include-failed: %+v %v", res, err)
	}
	ev, ok, _ := m.LastEvent(ctx, ids[runmodel.RunFailed], runmodel.EventPruned)
	p, _ := runmodel.ParsePruned(ev)
	if !ok || p.Status != "failed" || !p.IncludeFailed || p.Bytes != 7 || p.Files != 1 || strings.Join(p.Dirs, ",") != "guard/a.1/files" || p.Version != "test" {
		t.Errorf("event: %+v", p)
	}
	if _, err := os.Stat(filepath.Join(state, "runs", ids[runmodel.RunFailed], "guard", "a.1", "files")); !os.IsNotExist(err) {
		t.Errorf("copies remain: %v", err)
	}
	// The status is read again under the lock: a needs_human run listed as
	// succeeded is skipped.
	listed := m.runs[ids[runmodel.RunNeedsHuman]]
	listed.Status = runmodel.RunSucceeded
	if res, _ := apply.Run(ctx, listed); res.Action != ActionSkip || res.Status != "needs_human" {
		t.Errorf("status under the lock: %+v", res)
	}
	// No run directory: nothing, and no lock file creates one.
	m.runs["20261201-000000-000009"] = runmodel.RunRecord{ID: "20261201-000000-000009", Status: runmodel.RunSucceeded}
	if res, _ := apply.Run(ctx, m.runs["20261201-000000-000009"]); res.Action != ActionNone || res.Detail != "no run directory" {
		t.Errorf("no run directory: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(state, "runs", "20261201-000000-000009")); !os.IsNotExist(err) {
		t.Error("the run directory was created")
	}
}

// "Snapshot directory replaced by a link" through the runner:
// nothing is removed through the link, it is named, the other copies go.
func TestRunnerLeavesLinksAlone(t *testing.T) {
	state, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(outside, "files", "keep"), "keep")
	m := &memStore{runs: map[string]runmodel.RunRecord{}, evs: map[string][]runmodel.EventRecord{}}
	id := "20261201-000000-000001"
	handRun(t, state, id, runmodel.RunSucceeded, m)
	os.Symlink(outside, filepath.Join(state, "runs", id, "guard", "implement.1"))
	res, err := (&Runner{Store: m, StateDir: state, Apply: true}).Run(context.Background(), m.runs[id])
	if err != nil || res.Action != ActionPruned || !strings.Contains(res.Detail, "guard/implement.1 is a symbolic link: left alone") {
		t.Fatalf("%+v %v", res, err)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "files", "keep")); err != nil || string(b) != "keep" {
		t.Errorf("the link's target was touched: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, "runs", id, "guard", "implement.1")); err != nil {
		t.Errorf("the link was removed: %v", err)
	}
}

// Summarize: sums every event, time of the last, and the listed
// directories that still exist (files or files.pruning).
func TestSummarize(t *testing.T) {
	state := t.TempDir()
	id := "20261201-000000-000001"
	runDir := filepath.Join(state, "runs", id)
	write(t, filepath.Join(runDir, "guard", "a.2", "files.pruning", "x"), "x")
	write(t, filepath.Join(runDir, "guard", "a.3", "files", "x"), "x")
	t1, t2 := time.Unix(100, 0), time.Unix(200, 0)
	evs := []runmodel.EventRecord{
		{Type: "run.created"},
		{Type: runmodel.EventPruned, At: t1, Payload: `{"dirs":["guard/a.1/files","guard/a.2/files"],"bytes":1000}`},
		{Type: runmodel.EventPruned, At: t2, Payload: `{"dirs":["guard/a.3/files","guard/a.4/files"],"bytes":500}`},
	}
	s, ok := Summarize(state, id, evs)
	if !ok || s.Bytes != 1500 || s.Dirs != 4 || !s.Last.Equal(t2) || s.Remaining != 2 {
		t.Errorf("summary: %+v %v", s, ok)
	}
	if _, ok := Summarize(state, id, evs[:1]); ok {
		t.Error("a run never pruned is summarized")
	}
}

// "Dangling diff links removed", "Links left by an earlier
// prune" and "Link to elsewhere kept": the a links to removed copies go
// (counted in a dry run, recorded in the event), the b link to the kept
// after copies, a link elsewhere and a link to copies that still exist
// stay; a second prune removes leftovers without a new event.
func TestRunnerDiffLinks(t *testing.T) {
	state, outside := t.TempDir(), t.TempDir()
	m := &memStore{runs: map[string]runmodel.RunRecord{}, evs: map[string][]runmodel.EventRecord{}}
	id := "20261201-000000-000001"
	handRun(t, state, id, runmodel.RunSucceeded, m)
	runDir := filepath.Join(state, "runs", id)
	write(t, filepath.Join(runDir, "review", "a.2", "after", "files", "f"), "x")
	write(t, filepath.Join(runDir, "rollback", "a.1", "after", "files", "f"), "x")
	write(t, filepath.Join(runDir, "review", "b.1", "keep"), "x")
	link := func(target, at string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(runDir, at)); err != nil {
			t.Fatal(err)
		}
	}
	link(filepath.Join(runDir, "guard", "a.1", "files"), "review/a.2/a")
	link(filepath.Join(runDir, "review", "a.2", "after", "files"), "review/a.2/b")
	link("../../guard/a.1/files", "rollback/a.1/a") // relative
	link(filepath.Join(outside, "files"), "review/b.1/a")
	ctx := context.Background()

	res, err := (&Runner{Store: m, StateDir: state}).Run(ctx, m.runs[id])
	if err != nil || !strings.Contains(res.Detail, "would remove 2 dangling diff links") {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "review", "a.2", "a")); err != nil {
		t.Fatalf("dry run removed a link: %v", err)
	}
	res, err = (&Runner{Store: m, StateDir: state, Apply: true}).Run(ctx, m.runs[id])
	if err != nil || res.Action != ActionPruned || !strings.Contains(res.Detail, "removed 2 dangling diff links") {
		t.Fatalf("apply: %+v %v", res, err)
	}
	for at, want := range map[string]bool{"review/a.2/a": false, "rollback/a.1/a": false, "review/a.2/b": true, "review/b.1/a": true} {
		if _, err := os.Lstat(filepath.Join(runDir, at)); (err == nil) != want {
			t.Errorf("%s: exists=%v, want %v", at, err == nil, want)
		}
	}
	ev, _, _ := m.LastEvent(ctx, id, runmodel.EventPruned)
	if p, _ := runmodel.ParsePruned(ev); p.Links != 2 {
		t.Errorf("event links: %+v", p)
	}

	// Leftovers of a build that did not remove links: no event, removed.
	link(filepath.Join(runDir, "guard", "a.1", "files"), "review/a.2/a")
	n := len(m.evs[id])
	res, err = (&Runner{Store: m, StateDir: state, Apply: true}).Run(ctx, m.runs[id])
	if err != nil || res.Action != ActionNone || res.Event || !strings.Contains(res.Detail, "nothing left; removed 1 dangling diff link") || len(m.evs[id]) != n {
		t.Fatalf("leftover: %+v %v", res, err)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "review", "a.2", "a")); err == nil {
		t.Error("leftover link remains")
	}
}

// A link to copies that still exist (not being removed) is not dangling.
func TestDiffLinksTargetExists(t *testing.T) {
	runDir := t.TempDir()
	write(t, filepath.Join(runDir, "guard", "a.1", "files", "f"), "x")
	if err := os.MkdirAll(filepath.Join(runDir, "review", "a.2"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Symlink(filepath.Join(runDir, "guard", "a.1", "files"), filepath.Join(runDir, "review", "a.2", "a"))
	if l, err := DiffLinks(runDir, nil); err != nil || len(l) != 0 {
		t.Errorf("existing target listed: %v %v", l, err)
	}
	if l, _ := DiffLinks(runDir, map[string]bool{"guard/a.1/files": true}); len(l) != 1 {
		t.Errorf("target being removed not listed: %v", l)
	}
}
