//go:build unix

package engine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// A landing check, a landing bound to its target, and trees required
// outside the run.

func TestLandCheckFastForward(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	before, events := w.snap(t), e.eventCount(t, w.id)
	if before.wtStatus == "" {
		t.Fatal("the run left no uncommitted change")
	}
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Check: true})
	if err != nil || !res.Checked || res.WouldCommit != 1 || res.Mode != runmodel.LandModeFF || res.Branch != "main" ||
		res.Tip != before.tip || res.Commit != "" || res.LandCommit != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if after := w.snap(t); after != before {
		t.Errorf("the check changed something: %+v, was %+v", after, before)
	}
	if n := e.eventCount(t, w.id); n != events {
		t.Errorf("the check recorded %d events", n-events)
	}
	// The landing after it lands.
	res, err = e.land(w, w.top, false, "")
	if err != nil || res.Checked || res.Commit == "" || gitOut(t, w.top, "rev-parse", "main") != res.Commit {
		t.Fatalf("%+v %v", res, err)
	}
	// A landed run: the check says so.
	res, err = e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Check: true})
	if err != nil || !res.AlreadyLanded {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandCheckRefusedAsLanding(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, _ := e.gatedRun(t, landWF)
	before := w.snap(t)
	_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Check: true})
	refusedAs(t, err, land.KindBaseMoved)
	if after := w.snap(t); after != before {
		t.Errorf("changed: %+v, was %+v", after, before)
	}
}

func TestLandCheckSquash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	before, events := w.snap(t), e.eventCount(t, w.id)
	res, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, Check: true})
	if err != nil || !res.Checked || res.Gate == nil || !res.Gate.Passed || res.GatedCommit == "" || res.Commit != "" || res.WouldCommit != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if g.prepared != 1 || len(g.candidates) != 1 {
		t.Fatalf("the gate ran %d times", len(g.candidates))
	}
	if after := w.snap(t); after != before {
		t.Errorf("the check changed something: %+v, was %+v", after, before)
	}
	if n := e.eventCount(t, w.id); n != events {
		t.Errorf("the check recorded a landing: %d events", n-events)
	}
	// A failed gate refuses the check as it refuses the landing.
	g.result = failedGate(true)
	_, err = e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, Check: true})
	refusedAs(t, err, land.KindGateFailed)
	// The landing after a passed check runs the gate again.
	g.result = gatePassed()
	res, err = e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g})
	if err != nil || res.Commit == "" || len(g.candidates) != 3 || gitOut(t, w.top, "rev-parse", "main") != res.Commit {
		t.Fatalf("%+v %v, gate runs %d", res, err, len(g.candidates))
	}
}

func TestLandInto(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	head := gitOut(t, w.top, "rev-parse", "main")
	base := gitOut(t, w.top, "rev-parse", "main~1")
	before := w.snap(t)
	squash := func(branch, commit string, check bool) error {
		_, err := e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g,
			IntoBranch: branch, IntoCommit: commit, Check: check})
		return err
	}
	// Another branch is checked out.
	gitOut(t, w.top, "switch", "-q", "-c", "feature")
	for _, check := range []bool{false, true} {
		r := refusedAs(t, squash("main", "", check), land.KindInto)
		if !strings.Contains(r.Msg, "feature") || !strings.Contains(r.Msg, "main") {
			t.Errorf("%s", r.Msg)
		}
	}
	gitOut(t, w.top, "switch", "-q", "main")
	// The branch is at another commit.
	r := refusedAs(t, squash("main", base, false), land.KindInto)
	if !strings.Contains(r.Msg, head) || !strings.Contains(r.Msg, base) {
		t.Errorf("%s", r.Msg)
	}
	refusedAs(t, squash("main", base, true), land.KindInto)
	if g.prepared != 0 {
		t.Error("the gate ran for a refused target")
	}
	// The checkout is switched while the gate runs: nothing moves.
	g.onRun = func() { gitOut(t, w.top, "switch", "-q", "feature") }
	if err := squash("main", head, false); err == nil || !strings.Contains(err.Error(), "feature") {
		t.Fatalf("%v", err)
	} else {
		refusedAs(t, err, land.KindBaseMoved)
	}
	g.onRun = nil
	gitOut(t, w.top, "switch", "-q", "main")
	if after := w.snap(t); after != before {
		t.Errorf("changed: %+v, was %+v", after, before)
	}
	// As required: it lands.
	if err := squash("main", head, false); err != nil {
		t.Fatal(err)
	}
	if p := e.landedPayload(t, w.id); p["branch"] != "main" || p["head_before"] != head {
		t.Errorf("event %v", p)
	}
	// Landed: bound to another branch it is refused, to its own it is not.
	refusedAs(t, squash("release", "", false), land.KindInto)
	if err := squash("main", head, false); err != nil {
		t.Errorf("already landed into main: %v", err)
	}
}

// An interrupted landing repeated with the commit from before it: the
// landing already made is found and recorded.
func TestLandIntoAfterInterruptedLanding(t *testing.T) {
	for _, mode := range []string{runmodel.LandModeFF, runmodel.LandModeSquash} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			var w wtRun
			g := &fakeGate{}
			if mode == runmodel.LandModeFF {
				w = e.landedRun(t, landWF)
			} else {
				w, g = e.gatedRun(t, landWF)
			}
			head := gitOut(t, w.top, "rev-parse", "main")
			req := land.Request{RunID: w.id, CheckoutDir: w.top, Mode: mode, IntoBranch: "main", IntoCommit: head}
			if mode != runmodel.LandModeFF {
				req.Gate = g
			}
			crashAt(t, "before-record", func() { e.landReq(req) })
			moved := gitOut(t, w.top, "rev-parse", "main")
			if moved == head {
				t.Fatal("the branch was not moved before the crash")
			}
			// The check finds it too, and records nothing.
			chk := req
			chk.Check = true
			res, err := e.landReq(chk)
			if err != nil || !res.Checked || !res.AlreadyContained {
				t.Fatalf("check: %+v %v", res, err)
			}
			if _, ok, _ := e.store.LastEvent(context.Background(), w.id, runmodel.EventLanded); ok {
				t.Fatal("the check recorded the landing")
			}
			res, err = e.landReq(req)
			if err != nil || !res.AlreadyContained || gitOut(t, w.top, "rev-parse", "main") != moved {
				t.Fatalf("%+v %v", res, err)
			}
			if p := e.landedPayload(t, w.id); p["already_contained"] != true {
				t.Errorf("event %v", p)
			}
		})
	}
}

func TestLandRequireTree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	dep := plainRepo(t, map[string]string{"lib.txt": "lib\n"})
	writeIn(t, dep, "untracked.txt", "u\n")
	want := treeHash(t, e, dep)
	before := w.snap(t)
	squash := func(check bool, trees ...land.RequiredTree) (land.Result, error) {
		return e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, Check: check, RequireTrees: trees})
	}
	// Another tree than required.
	_, err := squash(false, land.RequiredTree{Dir: dep, Hash: strings.Repeat("0", 64)})
	r := refusedAs(t, err, land.KindRequiredTree)
	if !strings.Contains(r.Msg, dep) || !strings.Contains(r.Msg, want) || !strings.Contains(r.Msg, strings.Repeat("0", 64)) {
		t.Errorf("%s", r.Msg)
	}
	// A check of the gate writes into the directory: the tree is hashed
	// after the gate, and nothing moves.
	for _, check := range []bool{true, false} {
		g.onRun = func() { writeIn(t, dep, "by-check.txt", "written by a check\n") }
		_, err = squash(check, land.RequiredTree{Dir: dep, Hash: want})
		r = refusedAs(t, err, land.KindRequiredTree)
		if !strings.Contains(r.Msg, dep) || !strings.Contains(r.Msg, want) || !strings.Contains(r.Msg, treeHash(t, e, dep)) {
			t.Errorf("%s", r.Msg)
		}
		g.onRun = nil
		if err := os.Remove(dep + "/by-check.txt"); err != nil {
			t.Fatal(err)
		}
	}
	// A directory that is not there.
	_, err = squash(false, land.RequiredTree{Dir: dep + "-gone", Hash: want})
	refusedAs(t, err, land.KindRequiredTree)
	if after := w.snap(t); after != before {
		t.Errorf("changed: %+v, was %+v", after, before)
	}
	// As required: the check passes and the landing lands.
	if res, err := squash(true, land.RequiredTree{Dir: dep, Hash: want}); err != nil || !res.Checked {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := squash(false, land.RequiredTree{Dir: dep, Hash: want}); err != nil || res.Commit == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandRequireTreeFastForward(t *testing.T) {
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	dep := plainRepo(t, map[string]string{"lib.txt": "lib\n"})
	want := treeHash(t, e, dep)
	before := w.snap(t)
	writeIn(t, dep, "lib.txt", "changed\n")
	req := land.Request{RunID: w.id, CheckoutDir: w.top, RequireTrees: []land.RequiredTree{{Dir: dep, Hash: want}}}
	_, err := e.landReq(req)
	refusedAs(t, err, land.KindRequiredTree)
	if after := w.snap(t); after != before {
		t.Errorf("a leftover commit was made or a branch moved: %+v, was %+v", after, before)
	}
	// A landing already made is recorded although the directory is gone.
	writeIn(t, dep, "lib.txt", "lib\n")
	crashAt(t, "before-record", func() { e.landReq(req) })
	if err := os.RemoveAll(dep); err != nil {
		t.Fatal(err)
	}
	res, err := e.landReq(req)
	if err != nil || !res.AlreadyContained {
		t.Fatalf("%+v %v", res, err)
	}
	if p := e.landedPayload(t, w.id); p["already_contained"] != true {
		t.Errorf("event %v", p)
	}
}

// depSnapshot makes a dependency snapshot of dir, as a group does for a
// launch, and returns its root and tree hash.
func depSnapshot(t *testing.T, dir string) (root, tree string) {
	t.Helper()
	snap, err := guard.Scan(context.Background(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	t.Cleanup(func() { _ = guard.OpenForRemoval(base) })
	root = filepath.Join(base, "api")
	if err := guard.WriteDepSnapshot(dir, snap, root, "api", "r1"); err != nil {
		t.Fatal(err)
	}
	return root, snap.Hash()
}

func TestLandRequireSnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w, g := e.gatedRun(t, landWF)
	dep := plainRepo(t, map[string]string{"lib.txt": "lib\n"})
	root, want := depSnapshot(t, dep)
	tree := guard.DepTree(root)
	before := w.snap(t)
	squash := func(check bool, snaps ...land.RequiredTree) (land.Result, error) {
		return e.landReq(land.Request{RunID: w.id, CheckoutDir: w.top, Mode: runmodel.LandModeSquash, Gate: g, Check: check, RequireSnapshots: snaps})
	}
	// Another tree than required.
	_, err := squash(false, land.RequiredTree{Dir: root, Hash: strings.Repeat("0", 64)})
	r := refusedAs(t, err, land.KindRequiredSnapshot)
	if !strings.Contains(r.Msg, root) || !strings.Contains(r.Msg, strings.Repeat("0", 64)) {
		t.Errorf("%s", r.Msg)
	}
	// A check of the gate changes a file of the snapshot: verified after
	// the gate, and nothing moves.
	for _, check := range []bool{true, false} {
		g.onRun = func() {
			p := filepath.Join(tree, "lib.txt")
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
			writeIn(t, tree, "lib.txt", "written by a check\n")
		}
		_, err = squash(check, land.RequiredTree{Dir: root, Hash: want})
		r = refusedAs(t, err, land.KindRequiredSnapshot)
		if !strings.Contains(r.Msg, root) || !strings.Contains(r.Msg, want) || !strings.Contains(r.Msg, "lib.txt") {
			t.Errorf("%s", r.Msg)
		}
		g.onRun = nil
		writeIn(t, tree, "lib.txt", "lib\n")
		if err := os.Chmod(filepath.Join(tree, "lib.txt"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	// A directory of the snapshot given its write bit back.
	if err := os.Chmod(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = squash(false, land.RequiredTree{Dir: root, Hash: want})
	refusedAs(t, err, land.KindRequiredSnapshot)
	if err := os.Chmod(tree, 0o555); err != nil {
		t.Fatal(err)
	}
	// A link in place of the snapshot, to an intact copy of it, and a
	// snapshot whose manifest was given its write bit back.
	moved := filepath.Join(filepath.Dir(root), "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, root); err != nil {
		t.Fatal(err)
	}
	_, err = squash(false, land.RequiredTree{Dir: root, Hash: want})
	if r = refusedAs(t, err, land.KindRequiredSnapshot); !strings.Contains(r.Msg, "is a link") {
		t.Errorf("%s", r.Msg)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, root); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, guard.DepManifestName)
	if err := os.Chmod(manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = squash(false, land.RequiredTree{Dir: root, Hash: want})
	if r = refusedAs(t, err, land.KindRequiredSnapshot); !strings.Contains(r.Msg, "manifest") || !strings.Contains(r.Msg, "write bit") {
		t.Errorf("%s", r.Msg)
	}
	if err := os.Chmod(manifest, 0o444); err != nil {
		t.Fatal(err)
	}
	// An ordinary directory and a git work tree are not snapshots: they are
	// never hashed as working directories instead.
	for _, dir := range []string{t.TempDir(), dep} {
		_, err = squash(false, land.RequiredTree{Dir: dir, Hash: want})
		r = refusedAs(t, err, land.KindRequiredSnapshot)
		if !strings.Contains(r.Msg, "is not a snapshot") {
			t.Errorf("%s", r.Msg)
		}
	}
	if after := w.snap(t); after != before {
		t.Errorf("changed: %+v, was %+v", after, before)
	}
	// As required: the check passes and the landing lands.
	if res, err := squash(true, land.RequiredTree{Dir: root, Hash: want}); err != nil || !res.Checked {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := squash(false, land.RequiredTree{Dir: root, Hash: want}); err != nil || res.Commit == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestLandRequireSnapshotManifestMissing(t *testing.T) {
	e := newEnv(t)
	w := e.landedRun(t, landWF)
	dep := plainRepo(t, map[string]string{"lib.txt": "lib\n"})
	root, want := depSnapshot(t, dep)
	before := w.snap(t)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, guard.DepManifestName)
	saved, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	req := land.Request{RunID: w.id, CheckoutDir: w.top, RequireSnapshots: []land.RequiredTree{{Dir: root, Hash: want}}}
	_, err = e.landReq(req)
	refusedAs(t, err, land.KindRequiredSnapshot)
	if after := w.snap(t); after != before {
		t.Errorf("a leftover commit was made or a branch moved: %+v, was %+v", after, before)
	}
	// A landing already made is recorded although the snapshot is gone.
	if err := os.WriteFile(manifest, saved, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	crashAt(t, "before-record", func() { e.landReq(req) })
	if err := guard.OpenForRemoval(root); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	res, err := e.landReq(req)
	if err != nil || !res.AlreadyContained {
		t.Fatalf("%+v %v", res, err)
	}
}
