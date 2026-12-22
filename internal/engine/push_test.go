//go:build unix

package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/engine/push"
	chain "github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Pushing on real git against local bare repositories, with a
// fake verifier: the engine's order, refusals, record and idempotence. The
// real verifier is tested in internal/verify and internal/cli.

// fakeVerifier judges the branch tip, or the snapshot of a dirty worktree,
// and appends a real run.verified event so that the push names a hash in
// the chain.
type fakeVerifier struct {
	t        *testing.T
	e        *env
	w        wtRun
	result   string
	noEvent  bool
	prepErr  error
	onRun    func()
	prepared int
	ran      int
	requests []push.VerifyRequest
}

func (v *fakeVerifier) Prepare(ctx context.Context, req push.VerifyRequest) (push.Session, error) {
	v.prepared++
	v.requests = append(v.requests, req)
	if v.prepErr != nil {
		return nil, v.prepErr
	}
	root := v.w.wt.Root
	tip := gitOut(v.t, root, "rev-parse", "HEAD")
	src, kind := tip, runmodel.VerifySourceBranch
	if gitOut(v.t, root, "status", "--porcelain") != "" {
		c, _, _, err := worktree.Snapshot(ctx, root, tip, "", "", worktree.SnapshotMessage{Run: req.RunID}, time.Unix(0, 0).UTC(),
			filepath.Join(v.t.TempDir(), "snapshot.index"))
		if err != nil {
			v.t.Fatal(err)
		}
		src, kind = c, runmodel.VerifySourceSnapshot
	}
	return &fakePushSession{v: v, src: src, kind: kind}, nil
}

type fakePushSession struct {
	v         *fakeVerifier
	src, kind string
}

func (s *fakePushSession) Source() (string, string) { return s.src, s.kind }

func (s *fakePushSession) Run(ctx context.Context) (push.Verdict, error) {
	v := s.v
	v.ran++
	if v.onRun != nil {
		v.onRun()
	}
	r := push.Verdict{Result: v.result, Counts: map[string]int{"reproduced": 2}, Sandbox: "none",
		CountsText: v.result + " (2 reproduced)", Report: "the report\n"}
	r.SandboxDisabled = v.requests[len(v.requests)-1].NoSandbox
	if v.noEvent {
		return r, nil
	}
	if err := v.e.db.AppendRunEvent(ctx, v.w.id, runmodel.EventVerified, map[string]any{"result": v.result, "target": s.src,
		"target_source": s.kind, "counts": r.Counts, "sandbox": "none"}, time.Now()); err != nil {
		return r, err
	}
	es, err := v.e.db.ChainEntries(ctx, v.w.id)
	if err != nil || len(es) == 0 || es[len(es)-1].Hash == nil {
		v.t.Fatalf("chain: %v", err)
	}
	r.EventHash = *es[len(es)-1].Hash
	return r, nil
}

// pushRun is a succeeded run of y with a bare repository as origin.
type pushRun struct {
	wtRun
	bare string
	v    *fakeVerifier
}

func (e *env) pushRun(t *testing.T, y string) pushRun {
	t.Helper()
	w := e.landedRun(t, y)
	bare := filepath.Join(t.TempDir(), "origin.git")
	gitOut(t, w.top, "init", "-q", "--bare", bare)
	gitOut(t, w.top, "remote", "add", "origin", bare)
	return pushRun{wtRun: w, bare: bare, v: &fakeVerifier{t: t, e: e, w: w, result: runmodel.VerifyVerified}}
}

// netCount counts the git commands that contact a destination and run in
// one of t's temporary directories: those of other tests running in
// parallel are not t's.
func netCount(t *testing.T) *atomic.Int32 {
	t.Helper()
	root := filepath.Dir(t.TempDir())
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	var n atomic.Int32
	t.Cleanup(worktree.AddNetHook(func(dir, _ string) {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			dir = r
		}
		if dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)) {
			n.Add(1)
		}
	}))
	return &n
}

func (e *env) push(p pushRun, req push.Request) (push.Result, error) {
	req.RunID = p.id
	if req.CheckoutDir == "" {
		req.CheckoutDir = p.top
	}
	if req.Remote == "" {
		req.Remote = "origin"
	}
	if req.Verifier == nil {
		req.Verifier = p.v
	}
	return e.pushEngine().Push(context.Background(), req)
}

// pushEngine is an engine on the SQLite store itself, which reads the
// journal chain.
func (e *env) pushEngine() *engine.Engine {
	eng := newEngine(e.db, map[string]engine.Executor{"shell": noAgent()}, e.stateDir, nil)
	e.useForges(eng)
	return eng
}

func refsAt(t *testing.T, dir string) string {
	t.Helper()
	return gitOut(t, dir, "for-each-ref", "--format=%(objectname) %(refname)")
}

func pushRefused(t *testing.T, err error, kind string) *push.Refusal {
	t.Helper()
	var r *push.Refusal
	if !errors.As(err, &r) || !errors.Is(err, push.ErrRefused) || r.Kind != kind {
		t.Fatalf("err = %v, want refusal %s", err, kind)
	}
	return r
}

func (e *env) pushedEvents(t *testing.T, id string) []runmodel.Pushed {
	t.Helper()
	evs, err := e.store.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []runmodel.Pushed
	for _, ev := range evs {
		if ev.Type == runmodel.EventPushed {
			p, err := runmodel.ParsePushed(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		}
	}
	return out
}

func TestPushClean(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	tip := p.head(t)
	// The operator's checkout is dirty and on main: no matter.
	writeIn(t, p.top, "a.txt", "operator's edit\n")
	opStatus := gitOut(t, p.top, "status", "--porcelain")
	localRefs := refsAt(t, p.top)
	var announced string
	res, err := e.push(p, push.Request{Branch: "feature/add-x", Announce: func(d worktree.Destination, b, c string) {
		announced = d.Display + " " + b + " " + c
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Commit != tip || res.Outcome != push.OutcomeCreated || res.LandCommit != "" || res.AlreadyPushed ||
		announced != p.bare+" feature/add-x "+tip {
		t.Fatalf("result %+v, announced %q", res, announced)
	}
	if got := refsAt(t, p.bare); got != tip+" refs/heads/feature/add-x" {
		t.Errorf("origin refs %q", got)
	}
	if refsAt(t, p.top) != localRefs || gitOut(t, p.top, "status", "--porcelain") != opStatus {
		t.Error("the operator's repository changed")
	}
	ps := e.pushedEvents(t, p.id)
	if len(ps) != 1 {
		t.Fatalf("%d push events", len(ps))
	}
	pe := ps[0]
	if pe.Remote != "origin" || pe.Branch != "feature/add-x" || pe.Commit != tip || pe.Outcome != "created" ||
		pe.DestinationID != worktree.DestinationID(worktree.IdentityKey(context.Background(), p.top, p.bare)) || pe.Destination != p.bare || pe.Anchor == nil || pe.Anchor.Tree == "" ||
		pe.Verified.Result != runmodel.VerifyVerified || pe.Verified.Event == "" || pe.Verified.Counts["reproduced"] != 2 {
		t.Errorf("event %+v", pe)
	}
	if p.v.requests[0].Dir != p.top || p.v.requests[0].RunID != p.id {
		t.Errorf("verify request %+v", p.v.requests[0])
	}
	es, _ := e.db.ChainEntries(context.Background(), p.id)
	if r := chain.Verify(es); r.Break != nil || r.Unchained() {
		t.Errorf("chain: %+v", r)
	}

	// Pushing again: no network, no verification, even without the worktree.
	n := netCount(t)
	again, err := e.push(p, push.Request{Branch: "feature/add-x"})
	if err != nil || !again.AlreadyPushed || again.Commit != tip || n.Load() != 0 || p.v.prepared != 1 {
		t.Fatalf("again: %+v %v net %d", again, err, n.Load())
	}
	gitOut(t, p.top, "worktree", "remove", "--force", p.wt.Root)
	again, err = e.push(p, push.Request{Branch: "feature/add-x"})
	if err != nil || !again.AlreadyPushed || n.Load() != 0 {
		t.Fatalf("after worktree removal: %+v %v", again, err)
	}
}

func TestPushDefaultBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	res, err := e.push(p, push.Request{})
	if err != nil || res.Branch != "gogol/"+p.id {
		t.Fatalf("%+v %v", res, err)
	}
	if got := refsAt(t, p.bare); got != p.head(t)+" refs/heads/gogol/"+p.id {
		t.Errorf("refs %q", got)
	}
}

func TestPushLeftovers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, landWF)
	tip := p.head(t)
	res, err := e.push(p, push.Request{Branch: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if res.LandCommit == "" || !res.LandCommitNew || res.Commit != res.LandCommit || p.head(t) != res.LandCommit {
		t.Fatalf("result %+v", res)
	}
	if gitOut(t, p.wt.Root, "rev-parse", res.LandCommit+"^") != tip {
		t.Error("the land commit's parent is not the verified tip")
	}
	if gitOut(t, p.wt.Root, "status", "--porcelain") != "" {
		t.Error("worktree not clean")
	}
	if got := refsAt(t, p.bare); got != res.LandCommit+" refs/heads/x" {
		t.Errorf("origin refs %q", got)
	}
	msg := gitOut(t, p.wt.Root, "log", "-1", "--format=%an|%B", res.LandCommit)
	if !strings.Contains(msg, "gogol|") || !strings.Contains(msg, "Gogol-Kind: land") {
		t.Errorf("land commit %q", msg)
	}
	ps := e.pushedEvents(t, p.id)
	if len(ps) != 1 || ps[0].LandCommit != res.LandCommit || !ps[0].LandCommitNew {
		t.Errorf("events %+v", ps)
	}
	// land afterwards makes no second land commit.
	lr, err := e.land(p.wtRun, p.top, false, "")
	if err != nil || lr.Commit != res.LandCommit || lr.LandCommitNew || gitOut(t, p.top, "rev-parse", "main") != res.LandCommit {
		t.Fatalf("land after push: %+v %v", lr, err)
	}
}

// TestPushRefusals: each refusal changes nothing and records nothing but,
// from the verification on, run.verified.
func TestPushRefusals(t *testing.T) {
	t.Parallel()
	type tc struct {
		name, kind string
		wf         string
		setup      func(t *testing.T, e *env, p *pushRun, req *push.Request)
		net        bool // the remote may have been read
		contains   []string
	}
	cases := []tc{
		{name: "no remote named", kind: push.KindRemoteUnknown, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			req.Remote = "upstream"
		}, contains: []string{"origin"}},
		{name: "URL as remote", kind: push.KindRemoteUnknown, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			req.Remote = "https://example.com/x.git"
		}, contains: []string{"name a configured remote"}},
		{name: "two push URLs", kind: push.KindRemoteURLs, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			gitOut(t, p.top, "remote", "set-url", "--add", "--push", "origin", p.bare)
			gitOut(t, p.top, "remote", "set-url", "--add", "--push", "origin", "https://u:secret@example.com/b.git")
		}, contains: []string{"https://example.com/b.git"}},
		{name: "mirror", kind: push.KindRemoteMirror, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			gitOut(t, p.top, "config", "remote.origin.mirror", "true")
		}},
		{name: "invalid branch", kind: push.KindBranchInvalid, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			req.Branch = "a..b"
		}},
		{name: "another repository", kind: push.KindRepository, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			other := plainRepo(t, map[string]string{"z": "z\n"})
			gitOut(t, other, "remote", "add", "origin", p.bare)
			req.CheckoutDir = other
		}, contains: []string{"not a checkout of the run's repository"}},
		{name: "status", kind: push.KindRunStatus, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			setStatus(t, e, p.id, runmodel.RunNeedsHuman)
		}, contains: []string{"needs_human"}},
		{name: "worktree gone", kind: push.KindWorktreeInvalid, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			gitOut(t, p.top, "worktree", "remove", "--force", p.wt.Root)
		}},
		{name: "tree changed", kind: push.KindTreeChanged, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			writeIn(t, p.wt.Root, "g.txt", "edited by hand\n")
		}, contains: []string{"git push", "anchor: tree"}},
		{name: "remote branch elsewhere", kind: push.KindRemoteBranch, net: true, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			gitOut(t, p.top, "push", "-q", p.bare, p.wt.BaseCommit+":refs/heads/x")
		}, contains: []string{"--branch"}},
		{name: "remote branch with leftovers", kind: push.KindRemoteBranch, wf: landWF, net: true,
			setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
				gitOut(t, p.top, "push", "-q", p.bare, p.head(t)+":refs/heads/x")
			}},
		{name: "unverified", kind: push.KindUnverified, net: true, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			p.v.result = runmodel.VerifyMismatch
		}, contains: []string{"git push", "the report", "no override"}},
		{name: "verification not recorded", kind: push.KindUnverified, net: true, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			p.v.noEvent = true
		}, contains: []string{"could not be recorded"}},
		{name: "verifier refuses", kind: push.KindVerifyUnavailable, net: true, setup: func(t *testing.T, e *env, p *pushRun, req *push.Request) {
			p.v.prepErr = &push.Refusal{Kind: push.KindVerifyUnavailable, Msg: "cannot verify: no trusted workflow; give --workflow"}
		}, contains: []string{"--workflow"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			wf := c.wf
			if wf == "" {
				wf = guardedWF
			}
			p := e.pushRun(t, wf)
			req := push.Request{Branch: "x"}
			c.setup(t, e, &p, &req)
			before, bare, n0 := p.snap(t), refsAt(t, p.bare), e.eventCount(t, p.id)
			n := netCount(t)
			_, err := e.push(p, req)
			r := pushRefused(t, err, c.kind)
			for _, want := range c.contains {
				if !strings.Contains(r.Msg, want) {
					t.Errorf("message lacks %q:\n%s", want, r.Msg)
				}
			}
			if strings.Contains(r.Msg, "secret") {
				t.Errorf("message holds a credential: %s", r.Msg)
			}
			if p.snap(t) != before || refsAt(t, p.bare) != bare {
				t.Error("something changed")
			}
			if !c.net && n.Load() != 0 {
				t.Errorf("%d network commands before step 7", n.Load())
			}
			// No event but run.verified.
			evs, _ := e.store.Events(context.Background(), p.id)
			for _, ev := range evs[n0:] {
				if ev.Type != runmodel.EventVerified {
					t.Errorf("event %s appended", ev.Type)
				}
			}
		})
	}
}

func TestPushNoWorktree(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dir := plainRepo(t, map[string]string{"a": "a\n"})
	id := engine.NewRunID(time.Now())
	if _, err := e.verifyEngine(noAgent()).RunIn(context.Background(), id, parseWF(t, guardedWF), dir, nil); err != nil {
		t.Fatal(err)
	}
	_, err := e.pushEngine().Push(context.Background(), push.Request{RunID: id, CheckoutDir: dir, Remote: "origin",
		Verifier: &fakeVerifier{t: t}})
	r := pushRefused(t, err, push.KindNoWorktree)
	if !strings.Contains(r.Msg, "no branch to push") {
		t.Errorf("message %q", r.Msg)
	}
}

func TestPushJournal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	head := chain.Verify(mustEntries(t, e, p.id)).Head
	// A head that is not in the chain.
	_, err := e.push(p, push.Request{ExpectHead: strings.Repeat("a", 64)})
	pushRefused(t, err, push.KindJournalHead)
	// The saved head is passed on to the verification.
	if _, err := e.push(p, push.Request{ExpectHead: head, Branch: "y"}); err != nil {
		t.Fatal(err)
	}
	if p.v.requests[0].ExpectHead != head {
		t.Errorf("request %+v", p.v.requests[0])
	}
	// A forged run.pushed event breaks the chain: refused, never reported
	// as pushed.
	forged := `{"destination_id":"` + worktree.DestinationID(worktree.IdentityKey(context.Background(), p.top, p.bare)) + `","destination":"x","remote":"origin","branch":"z","commit":"` +
		p.head(t) + `","outcome":"created","verified":{"result":"verified","counts":{},"event":"e"}}`
	db, err := sql.Open("sqlite", filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO execution_events (run_id, type, payload, at) VALUES (?, ?, ?, ?)`, p.id, runmodel.EventPushed, forged,
		time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	n := netCount(t)
	res, err := e.push(p, push.Request{Branch: "z"})
	pushRefused(t, err, push.KindJournal)
	if res.AlreadyPushed || n.Load() != 0 {
		t.Errorf("%+v, net %d", res, n.Load())
	}
}

func mustEntries(t *testing.T, e *env, id string) []chain.Entry {
	t.Helper()
	es, err := e.db.ChainEntries(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// TestPushIdentity: the destination's whole URL decides "already pushed".
func TestPushIdentity(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	tip := p.head(t)
	if _, err := e.push(p, push.Request{Branch: "x"}); err != nil {
		t.Fatal(err)
	}
	// Renamed: the same destination.
	gitOut(t, p.top, "remote", "rename", "origin", "upstream")
	res, err := e.push(p, push.Request{Remote: "upstream", Branch: "x"})
	if err != nil || !res.AlreadyPushed || p.v.prepared != 1 {
		t.Fatalf("renamed: %+v %v", res, err)
	}
	// The same path spelled otherwise is the same destination.
	gitOut(t, p.top, "remote", "set-url", "upstream", filepath.Dir(p.bare)+"/./origin.git")
	res, err = e.push(p, push.Request{Remote: "upstream", Branch: "x"})
	if err != nil || !res.AlreadyPushed || p.v.prepared != 1 {
		t.Fatalf("normalised path: %+v %v", res, err)
	}
	// The same repository through a link: the same destination.
	link := filepath.Join(t.TempDir(), "link.git")
	if err := os.Symlink(p.bare, link); err != nil {
		t.Fatal(err)
	}
	gitOut(t, p.top, "remote", "set-url", "upstream", link)
	res, err = e.push(p, push.Request{Remote: "upstream", Branch: "x"})
	if err != nil || !res.AlreadyPushed || p.v.prepared != 1 {
		t.Fatalf("through a link: %+v %v", res, err)
	}
	// Another repository that already has the branch at the commit (as a
	// changed token would be another URL): verified again, nothing sent,
	// recorded as already there.
	copied := filepath.Join(t.TempDir(), "copy.git")
	gitOut(t, p.top, "init", "-q", "--bare", copied)
	gitOut(t, p.top, "push", "-q", copied, tip+":refs/heads/x")
	gitOut(t, p.top, "remote", "set-url", "upstream", copied)
	res, err = e.push(p, push.Request{Remote: "upstream", Branch: "x"})
	if err != nil || res.AlreadyPushed || res.Outcome != push.OutcomeAlreadyRemote || p.v.ran != 2 {
		t.Fatalf("copy: %+v %v", res, err)
	}
	// Re-pointed to another repository: a new push there.
	other := filepath.Join(t.TempDir(), "other.git")
	gitOut(t, p.top, "init", "-q", "--bare", other)
	gitOut(t, p.top, "remote", "set-url", "upstream", other)
	res, err = e.push(p, push.Request{Remote: "upstream", Branch: "x"})
	if err != nil || res.Outcome != push.OutcomeCreated || refsAt(t, other) != tip+" refs/heads/x" || p.v.ran != 3 {
		t.Fatalf("re-pointed: %+v %v", res, err)
	}
	// Another branch name: a new push.
	if res, err = e.push(p, push.Request{Remote: "upstream", Branch: "y"}); err != nil || res.Outcome != push.OutcomeCreated {
		t.Fatalf("other branch: %+v %v", res, err)
	}
	if n := len(e.pushedEvents(t, p.id)); n != 4 {
		t.Errorf("%d push events", n)
	}
	if n := len(runmodel.Pushes(mustEvents(t, e, p.id))); n != 4 {
		t.Errorf("%d pushes listed", n)
	}
}

func mustEvents(t *testing.T, e *env, id string) []runmodel.EventRecord {
	t.Helper()
	evs, err := e.store.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestPushDuringVerification: what changes while the checks re-run.
func TestPushDuringVerification(t *testing.T) {
	t.Parallel()
	t.Run("local branch moved", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		p.v.onRun = func() {
			writeIn(t, p.wt.Root, "late.txt", "late\n")
			gitOut(t, p.wt.Root, "add", "late.txt")
			gitOut(t, p.wt.Root, "commit", "-q", "-m", "late")
		}
		_, err := e.push(p, push.Request{Branch: "x"})
		pushRefused(t, err, push.KindChangedDuringVerify)
		if refsAt(t, p.bare) != "" || len(e.pushedEvents(t, p.id)) != 0 {
			t.Error("pushed")
		}
	})
	t.Run("worktree edited with leftovers", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		p := e.pushRun(t, landWF)
		tip := p.head(t)
		p.v.onRun = func() { writeIn(t, p.wt.Root, "s.txt", "edited\n") }
		_, err := e.push(p, push.Request{Branch: "x"})
		if err == nil || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "worktree changed while pushing") {
			t.Fatalf("err = %v", err)
		}
		if p.head(t) != tip || refsAt(t, p.bare) != "" {
			t.Error("committed or pushed")
		}
	})
	t.Run("remote branch moved", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		gitOut(t, p.top, "push", "-q", p.bare, p.head(t)+":refs/heads/x")
		p.v.onRun = func() { gitOut(t, p.top, "push", "-q", "-f", p.bare, p.wt.BaseCommit+":refs/heads/x") }
		_, err := e.push(p, push.Request{Branch: "x"})
		pushRefused(t, err, push.KindRemoteBranch)
		if refsAt(t, p.bare) != p.wt.BaseCommit+" refs/heads/x" || len(e.pushedEvents(t, p.id)) != 0 {
			t.Error("the remote branch was touched, or a push recorded")
		}
	})
	t.Run("remote branch deleted", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		gitOut(t, p.top, "push", "-q", p.bare, p.head(t)+":refs/heads/x")
		p.v.onRun = func() { gitOut(t, p.top, "push", "-q", p.bare, ":refs/heads/x") }
		res, err := e.push(p, push.Request{Branch: "x"})
		if err != nil || res.Outcome != push.OutcomeCreated || refsAt(t, p.bare) != p.head(t)+" refs/heads/x" {
			t.Fatalf("%+v %v", res, err)
		}
	})
	t.Run("remote re-pointed", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		other := filepath.Join(t.TempDir(), "other.git")
		gitOut(t, p.top, "init", "-q", "--bare", other)
		p.v.onRun = func() { gitOut(t, p.top, "remote", "set-url", "origin", other) }
		res, err := e.push(p, push.Request{Branch: "x"})
		if err != nil || refsAt(t, p.bare) != p.head(t)+" refs/heads/x" || refsAt(t, other) != "" {
			t.Fatalf("%+v %v; other %q", res, err, refsAt(t, other))
		}
		if ps := e.pushedEvents(t, p.id); len(ps) != 1 || ps[0].Destination != p.bare {
			t.Errorf("events %+v", ps)
		}
	})
}

func TestPushRaceBeforeTransfer(t *testing.T) {
	for _, same := range []bool{false, true} {
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		tip := p.head(t)
		at := p.wt.BaseCommit
		if same {
			at = tip
		}
		engine.SetPushHook(func(stage string) {
			if stage == "before-transfer" {
				gitOut(t, p.top, "push", "-q", p.bare, at+":refs/heads/x")
			}
		})
		res, err := e.push(p, push.Request{Branch: "x"})
		engine.SetPushHook(nil)
		if refsAt(t, p.bare) != at+" refs/heads/x" {
			t.Errorf("same=%v: overwritten: %s", same, refsAt(t, p.bare))
		}
		if same {
			if err != nil || res.Outcome != push.OutcomeAlreadyRemote || len(e.pushedEvents(t, p.id)) != 1 {
				t.Errorf("same commit: %+v %v", res, err)
			}
			continue
		}
		if err == nil || errors.Is(err, push.ErrRefused) || len(e.pushedEvents(t, p.id)) != 0 {
			t.Errorf("other commit: %v", err)
		}
	}
}

func TestPushRecovery(t *testing.T) {
	t.Run("after the land commit", func(t *testing.T) {
		e := newEnv(t)
		p := e.pushRun(t, landWF)
		moved := p.bare + ".away"
		engine.SetPushHook(func(stage string) {
			if stage == "before-transfer" {
				if err := os.Rename(p.bare, moved); err != nil {
					t.Fatal(err)
				}
			}
		})
		res, err := e.push(p, push.Request{Branch: "x"})
		engine.SetPushHook(nil)
		if err == nil || errors.Is(err, push.ErrRefused) || res.LandCommit == "" || !strings.Contains(err.Error(), "stays on") {
			t.Fatalf("%+v %v", res, err)
		}
		if err := os.Rename(moved, p.bare); err != nil {
			t.Fatal(err)
		}
		again, err := e.push(p, push.Request{Branch: "x"})
		if err != nil || again.Commit != res.LandCommit || again.LandCommit != res.LandCommit || again.LandCommitNew ||
			refsAt(t, p.bare) != res.LandCommit+" refs/heads/x" {
			t.Fatalf("again: %+v %v", again, err)
		}
	})
	t.Run("after the transfer", func(t *testing.T) {
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		engine.SetPushHook(func(stage string) {
			if stage == "before-record" {
				panic("crash")
			}
		})
		func() {
			defer func() { recover() }()
			_, _ = e.push(p, push.Request{Branch: "x"})
		}()
		engine.SetPushHook(nil)
		if refsAt(t, p.bare) != p.head(t)+" refs/heads/x" || len(e.pushedEvents(t, p.id)) != 0 {
			t.Fatal("setup")
		}
		res, err := e.push(p, push.Request{Branch: "x"})
		if err != nil || res.Outcome != push.OutcomeAlreadyRemote || p.v.ran != 2 {
			t.Fatalf("%+v %v", res, err)
		}
		if ps := e.pushedEvents(t, p.id); len(ps) != 1 || ps[0].Outcome != "already_remote" {
			t.Errorf("events %+v", ps)
		}
	})
}

// failPushAppend is a store whose run.pushed events cannot be written.
type failPushAppend struct{ *sqlite.Store }

func (f failPushAppend) AppendRunEvent(ctx context.Context, id, typ string, d map[string]any, at time.Time) error {
	if typ == runmodel.EventPushed {
		return errors.New("disk full")
	}
	return f.Store.AppendRunEvent(ctx, id, typ, d, at)
}

func TestPushRecordFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	eng := newEngine(failPushAppend{e.db}, map[string]engine.Executor{"shell": noAgent()}, e.stateDir, nil)
	_, err := eng.Push(context.Background(), push.Request{RunID: p.id, CheckoutDir: p.top, Remote: "origin", Branch: "x", Verifier: p.v})
	if err == nil || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "pushed to origin x at") ||
		!strings.Contains(err.Error(), "not recorded") || !strings.Contains(err.Error(), "run the same command again") {
		t.Fatalf("err = %v", err)
	}
	res, err := e.push(p, push.Request{Branch: "x"})
	if err != nil || res.Outcome != push.OutcomeAlreadyRemote || len(e.pushedEvents(t, p.id)) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// TestPushHoldsTheLock: while a push waits in the verifier, nothing else
// can take the run.
func TestPushHoldsTheLock(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	inside, release := make(chan struct{}), make(chan struct{})
	p.v.onRun = func() {
		close(inside)
		<-release
	}
	var wg sync.WaitGroup
	wg.Add(1)
	var perr error
	done := make(chan struct{})
	go func() {
		defer wg.Done()
		defer close(done)
		_, perr = e.push(p, push.Request{Branch: "x"})
	}()
	select {
	case <-inside:
	case <-done:
		t.Fatalf("the push ended before the verification: %v", perr)
	}
	_, err := e.push(pushRun{wtRun: p.wtRun, bare: p.bare, v: &fakeVerifier{t: t, e: e, w: p.wtRun, result: runmodel.VerifyVerified}},
		push.Request{Branch: "x"})
	pushRefused(t, err, push.KindRunOwned)
	_, err = e.land(p.wtRun, p.top, false, "")
	refusedAs(t, err, land.KindRunOwned)
	if _, err := rundir.Lock(e.stateDir, p.id); !errors.Is(err, rundir.ErrOwned) {
		t.Errorf("lock taken: %v", err) // verify, resume and worktree remove take it
	}
	close(release)
	wg.Wait()
	if perr != nil {
		t.Fatal(perr)
	}
}

// A replayed run is refused before any remote is contacted.
func TestPushReplayedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	db, err := sql.Open("sqlite", filepath.Join(e.stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE workflow_runs SET replay = ? WHERE id = ?`,
		`{"cassette":"`+strings.Repeat("ab", 32)+`","source_run":"20261214-000000-aaaaaa"}`, p.id); err != nil {
		t.Fatal(err)
	}
	n := netCount(t)
	_, err = e.push(p, push.Request{})
	r := pushRefused(t, err, push.KindReplayed)
	if !strings.Contains(r.Msg, "no agent produced") || n.Load() != 0 || p.v.prepared != 0 || refsAt(t, p.bare) != "" {
		t.Errorf("%s; net %d, prepared %d", r.Msg, n.Load(), p.v.prepared)
	}
}

// --no-sandbox reaches the verifier and is recorded in run.pushed.
func TestPushNoSandboxRecorded(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	if _, err := e.push(p, push.Request{NoSandbox: true}); err != nil {
		t.Fatal(err)
	}
	ps := e.pushedEvents(t, p.id)
	if !p.v.requests[0].NoSandbox || len(ps) != 1 || !ps[0].Verified.SandboxDisabled {
		t.Errorf("request %+v, events %+v", p.v.requests[0], ps)
	}
}

// A pre-push hook that refuses, and a remote that rejects: exit 1 (an
// error, not a refusal), nothing recorded, and the same push succeeds once
// the cause is gone.
func TestPushRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, hook string }{{"pre-push hook", "pre-push"}, {"remote rule", "pre-receive"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			hooks := filepath.Join(gitOut(t, p.top, "rev-parse", "--path-format=absolute", "--git-common-dir"), "hooks")
			if tc.hook == "pre-receive" {
				hooks = filepath.Join(p.bare, "hooks")
			}
			os.MkdirAll(hooks, 0o755)
			hook := filepath.Join(hooks, tc.hook)
			if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'commits must be signed' >&2\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			_, err := e.push(p, push.Request{})
			var r *push.Refusal
			if err == nil || errors.As(err, &r) || !strings.Contains(err.Error(), "commits must be signed") || !strings.Contains(err.Error(), "nothing was recorded") {
				t.Fatalf("err = %v", err)
			}
			if refsAt(t, p.bare) != "" || len(e.pushedEvents(t, p.id)) != 0 {
				t.Fatal("sent or recorded")
			}
			os.Remove(hook)
			res, err := e.push(p, push.Request{})
			if err != nil || res.Outcome != push.OutcomeCreated || res.Commit != p.head(t) || len(e.pushedEvents(t, p.id)) != 1 {
				t.Fatalf("again: %+v %v", res, err)
			}
		})
	}
}
