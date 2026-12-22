//go:build unix

package push_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestPush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	req := w.request()
	req.CheckoutDir, req.Workflow, req.ExpectHead, req.NoSandbox = "/repo/sub", "wf.yaml", *w.recs.chain[0].Hash, true
	w.ver.verdict.SandboxDisabled = true
	var announced string
	req.Announce = func(d gitmodel.Destination, b, c string) {
		announced = fmt.Sprintf("%s %s %s, %d sent", d.Display, b, c, len(w.repo.sent))
	}
	res, err := w.push(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"tip " + branch}; !slices.Equal(w.repo.sent, want) || w.repo.made != 0 {
		t.Errorf("sent %q with %d land commits, want %q with none", w.repo.sent, w.repo.made, want)
	}
	if res.Commit != "tip" || res.Branch != branch || res.Outcome != push.OutcomeCreated || res.AlreadyPushed || res.LandCommit != "" ||
		res.Destination.ID != "dest-id" || res.Verdict == nil || res.Anchor == nil || res.Anchor.Tree != judged.Hash() || res.PR != nil {
		t.Errorf("result = %+v", res)
	}
	if want := display + " " + branch + " tip, 0 sent"; announced != want {
		t.Errorf("announced %q, want %q", announced, want)
	}
	if want := (push.VerifyRequest{RunID: runID, Dir: "/repo/sub", Workflow: "wf.yaml", ExpectHead: req.ExpectHead, NoSandbox: true}); len(w.ver.requests) != 1 || w.ver.requests[0] != want {
		t.Errorf("verifications asked for %+v, want %+v", w.ver.requests, want)
	}
	if want := []string{"before-verify", "after-verify", "before-transfer", "before-record"}; !slices.Equal(w.stages, want) {
		t.Errorf("stages = %q, want %q", w.stages, want)
	}
	pushed := w.pushed(t)
	want := runmodel.Pushed{DestinationID: "dest-id", Destination: display, Remote: "origin", Branch: branch, Commit: "tip", Outcome: "created",
		Anchor: &runmodel.AnchorRef{Task: "t", Attempt: 1, Tree: judged.Hash()},
		Verified: runmodel.PushedVerification{Result: runmodel.VerifyVerified, Counts: map[string]int{"reproduced": 2}, Sandbox: "none",
			SandboxDisabled: true, Event: "verified-hash"},
		At: now, Hash: "hash-1"}
	if !reflect.DeepEqual(pushed, want) {
		t.Errorf("recorded %+v, want %+v", pushed, want)
	}
	if strings.Contains(w.recs.appended[0].Payload, "secret") {
		t.Errorf("a credential was recorded: %s", w.recs.appended[0].Payload)
	}
	w.ownedUnderTheLock(t)
}

// pushed is the one event appended, which must be run.pushed.
func (w *world) pushed(t *testing.T) runmodel.Pushed {
	t.Helper()
	if want := []string{runmodel.EventPushed}; !slices.Equal(w.recs.types(), want) {
		t.Fatalf("recorded %q, want %q", w.recs.types(), want)
	}
	p, err := runmodel.ParsePushed(w.recs.appended[0])
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Leftovers are judged as a snapshot, and what is sent is the land commit of
// them made on the verified tip.
func TestPushLeftovers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.withLeftovers()
	req := w.request()
	req.Branch = "x"
	res, err := w.push(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"land x"}; !slices.Equal(w.repo.sent, want) || w.repo.made != 1 || w.repo.parents["land"] != "tip" {
		t.Errorf("sent %q with %d land commits on %s", w.repo.sent, w.repo.made, w.repo.parents["land"])
	}
	if res.Commit != "land" || res.LandCommit != "land" || !res.LandCommitNew {
		t.Errorf("result = %+v", res)
	}
	if p := w.pushed(t); p.Commit != "land" || p.LandCommit != "land" || !p.LandCommitNew {
		t.Errorf("recorded %+v", p)
	}
}

// A branch tip that an earlier push or land committed is named as the land
// commit, but not as a new one.
func TestPushAnEarlierLandCommit(t *testing.T) {
	t.Parallel()
	for run, want := range map[string]string{runID: "tip", "another run": ""} {
		w := newWorld(t)
		w.repo.trailers = map[string]string{gitmodel.TrailerRun: run, gitmodel.TrailerKind: "land"}
		res, err := w.push(t.Context(), w.request())
		if err != nil || res.Commit != "tip" || res.LandCommit != want || res.LandCommitNew {
			t.Errorf("trailers of %s: %+v, %v", run, res, err)
		}
		if p := w.pushed(t); p.LandCommit != want || p.LandCommitNew {
			t.Errorf("trailers of %s: recorded %+v", run, p)
		}
	}
}

// A recorded push is reported from the journal alone, also when the run's
// worktree is gone. The destination and the branch decide, not the name of
// the remote.
func TestAlreadyPushed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if _, err := w.push(t.Context(), w.request()); err != nil {
		t.Fatal(err)
	}
	reads := w.repo.reads
	w.recs.run.Worktree.Root = filepath.Join(t.TempDir(), "gone")
	w.repo.contains, w.repo.worktree = true, errors.New("no worktree")
	req := w.request()
	req.Remote = "renamed"
	res, err := w.push(t.Context(), req)
	if err != nil || !res.AlreadyPushed || res.Commit != "tip" || res.Outcome != push.OutcomeCreated || !res.At.Equal(now) ||
		res.Pushed == nil || res.Pushed.Hash != "hash-1" {
		t.Errorf("result %+v, %v", res, err)
	}
	if w.repo.reads != reads || len(w.repo.sent) != 1 || w.ver.ran != 1 || len(w.recs.appended) != 1 {
		t.Errorf("%d more reads of the remote, sent %q, %d verifications, recorded %q", w.repo.reads-reads, w.repo.sent, w.ver.ran, w.recs.types())
	}
}

func TestPushedElsewhereIsANewPush(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*world, *push.Request){
		"another branch": func(_ *world, req *push.Request) { req.Branch = "y" },
		"another destination": func(w *world, _ *push.Request) {
			w.repo.dest.ID, w.repo.remote = "other-id", map[string]string{}
		},
	} {
		w := newWorld(t)
		req := w.request()
		if _, err := w.push(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		change(w, &req)
		res, err := w.push(t.Context(), req)
		if err != nil || res.AlreadyPushed || w.ver.ran != 2 || len(w.repo.sent) != 2 || len(w.recs.appended) != 2 {
			t.Errorf("%s: %+v, %v; %d verifications, sent %q, recorded %q", name, res, err, w.ver.ran, w.repo.sent, w.recs.types())
		}
	}
}

// A remote that has the branch at the verified commit is sent nothing; the
// push is recorded all the same.
func TestAlreadyRemote(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.repo.remote[branch] = "tip"
	res, err := w.push(t.Context(), w.request())
	if err != nil || res.Outcome != push.OutcomeAlreadyRemote || res.AlreadyPushed || len(w.repo.sent) != 0 || w.ver.ran != 1 {
		t.Errorf("%+v, %v; sent %q, %d verifications", res, err, w.repo.sent, w.ver.ran)
	}
	if p := w.pushed(t); p.Outcome != push.OutcomeAlreadyRemote || p.Commit != "tip" {
		t.Errorf("recorded %+v", p)
	}
}

// Each refusal commits, sends and records nothing. reads is how often the
// remote was read by then, and ran whether the checks ran.
func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		set        func(w *world, req *push.Request)
		reads      int
		ran        bool
		contains   []string
	}{
		{name: "no worktree", kind: push.KindNoWorktree, set: func(w *world, _ *push.Request) { w.recs.run.Worktree = nil },
			contains: []string{"no branch to push"}},
		{name: "not in a checkout", kind: push.KindRepository, set: func(w *world, _ *push.Request) { w.repo.noCheckout = true },
			contains: []string{"/repo is not in a git checkout"}},
		{name: "another repository", kind: push.KindRepository, set: func(w *world, _ *push.Request) { w.repo.other = true },
			contains: []string{"/repo is not a checkout of the run's repository", "belongs to /run-repo;"}},
		{name: "another repository, which has the base commit", kind: push.KindRepository,
			set: func(w *world, _ *push.Request) { w.repo.other, w.repo.contains = true, true }},
		{name: "worktree removed, base commit unknown", kind: push.KindRepository,
			set: func(w *world, _ *push.Request) { w.recs.run.Worktree.Root += "/gone" }},
		{name: "worktree removed", kind: push.KindWorktreeInvalid, set: func(w *world, _ *push.Request) {
			w.recs.run.Worktree.Root += "/gone"
			w.repo.contains, w.repo.worktree = true, errors.New("no such worktree")
		}, contains: []string{"no such worktree"}},
		{name: "old git", kind: push.KindGitVersion, set: func(w *world, _ *push.Request) {
			w.repo.gitErr = fmt.Errorf("%w: 2.1", gitmodel.ErrGitTooOld)
		}, contains: []string{"git is too old: 2.1"}},
		{name: "remote", kind: push.KindRemoteMirror, set: func(w *world, _ *push.Request) {
			w.repo.destErr = &gitmodel.DestinationError{Kind: gitmodel.DestRemoteMirror, Msg: "origin is a mirror"}
		}, contains: []string{"origin is a mirror; nothing was pushed"}},
		{name: "invalid branch", kind: push.KindBranchInvalid, set: func(w *world, req *push.Request) { w.repo.invalid, req.Branch = "a..b", "a..b" },
			contains: []string{"--branch: "}},
		{name: "invalid base", kind: push.KindBranchInvalid, set: func(w *world, req *push.Request) {
			w.repo.invalid, req.PR = "a..b", &push.PRRequest{Base: "a..b"}
		}, contains: []string{"--base: "}},
		{name: "replayed", kind: push.KindReplayed, set: func(w *world, _ *push.Request) { w.recs.run.Replay = &runmodel.ReplayMarker{Cassette: "c"} },
			contains: []string{"no agent produced its change"}},
		{name: "failed run", kind: push.KindRunStatus, set: func(w *world, _ *push.Request) { w.recs.run.Status = runmodel.RunFailed },
			contains: []string{"can be pushed"}},
		{name: "tree changed", kind: push.KindTreeChanged, set: func(w *world, _ *push.Request) { w.repo.tree = edited },
			contains: []string{"anchor: tree " + judged.Hash(), "now:    tree " + edited.Hash(), "git push"}},
		{name: "no anchor", kind: push.KindNoAnchor, set: func(w *world, _ *push.Request) { w.recs.noAnchor = true },
			contains: []string{"no evidence anchor"}},
		{name: "remote branch at another commit", kind: push.KindRemoteBranch, reads: 1,
			set:      func(w *world, _ *push.Request) { w.repo.remote[branch] = "theirs" },
			contains: []string{"origin (" + display + ")", "at theirs", "the run's commit tip", "--branch"}},
		{name: "remote branch at the tip, with leftovers", kind: push.KindRemoteBranch, reads: 1, set: func(w *world, _ *push.Request) {
			w.withLeftovers()
			w.repo.remote[branch] = "tip"
		}, contains: []string{"a new land commit of the run's leftovers"}},
		{name: "verifier refuses", kind: push.KindVerifyUnavailable, reads: 1, set: func(w *world, _ *push.Request) {
			w.ver.prepErr = &push.Refusal{Kind: push.KindVerifyUnavailable, Msg: "give --workflow"}
		}, contains: []string{"give --workflow"}},
		{name: "leftovers not judged", kind: push.KindVerifyUnavailable, reads: 1, set: func(w *world, _ *push.Request) {
			w.withLeftovers()
			w.ver.src, w.ver.kind = "tip", runmodel.VerifySourceBranch
		}, contains: []string{"uncommitted changes (a)"}},
		{name: "snapshot of a clean worktree", kind: push.KindVerifyUnavailable, reads: 1, set: func(w *world, _ *push.Request) {
			w.ver.src, w.ver.kind = "tip", runmodel.VerifySourceSnapshot
		}, contains: []string{"worktree is clean"}},
		{name: "another commit judged", kind: push.KindChangedDuringVerify, reads: 1, set: func(w *world, _ *push.Request) {
			w.ver.src, w.ver.kind = "late", runmodel.VerifySourceBranch
		}, contains: []string{"from tip to late", "gogol push " + runID + " --remote origin again"}},
		{name: "not verified", kind: push.KindUnverified, reads: 1, ran: true,
			set:      func(w *world, _ *push.Request) { w.ver.verdict.Result = runmodel.VerifyMismatch },
			contains: []string{"did not verify: 2 reproduced", "the report", "no override"}},
		{name: "verification not recorded", kind: push.KindUnverified, reads: 1, ran: true,
			set:      func(w *world, _ *push.Request) { w.ver.verdict.EventHash = "" },
			contains: []string{"could not be recorded", "the report"}},
		{name: "branch moved during the verification", kind: push.KindChangedDuringVerify, reads: 1, ran: true,
			set:      func(w *world, _ *push.Request) { w.ver.onRun = func() { w.repo.head = "late" } },
			contains: []string{"verified at tip and is now at late"}},
		{name: "branch moved under a snapshot", kind: push.KindChangedDuringVerify, reads: 1, ran: true, set: func(w *world, _ *push.Request) {
			w.withLeftovers()
			w.ver.onRun = func() { w.repo.head = "late" }
		}, contains: []string{"verified on tip and the branch is now at late"}},
		{name: "remote branch appeared during the verification", kind: push.KindRemoteBranch, reads: 2, ran: true,
			set: func(w *world, _ *push.Request) { w.ver.onRun = func() { w.repo.remote[branch] = "theirs" } }},
		{name: "remote branch appeared, with leftovers", kind: push.KindRemoteBranch, reads: 2, ran: true, set: func(w *world, _ *push.Request) {
			w.withLeftovers()
			// Even at the judged snapshot: that is not the land commit.
			w.ver.onRun = func() { w.repo.remote[branch] = "snap" }
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			req := w.request()
			c.set(w, &req)
			_, err := w.push(t.Context(), req)
			w.refused(t, err, c.kind, c.contains...)
			if w.repo.reads != c.reads || (w.ver.ran > 0) != c.ran {
				t.Errorf("%d reads of the remote and %d verifications, want %d and %t", w.repo.reads, w.ver.ran, c.reads, c.ran)
			}
			w.ownedUnderTheLock(t)
		})
	}
}

// What could not be found out is an error, not a refusal, and stops the
// push where it is.
func TestErrorsBeforeTheTransfer(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken pipe")
	for name, c := range map[string]struct {
		set      func(w *world, req *push.Request)
		contains string
	}{
		"no remote named": {func(_ *world, req *push.Request) { req.Remote = "" }, "--remote is required"},
		"no verifier":     {func(_ *world, req *push.Request) { req.Verifier = nil }, "no verifier is configured"},
		"events":          {func(w *world, _ *push.Request) { w.recs.eventsErr = broken }, "broken pipe"},
		"git version":     {func(w *world, _ *push.Request) { w.repo.gitErr = broken }, "broken pipe"},
		"destination":     {func(w *world, _ *push.Request) { w.repo.destErr = broken }, "broken pipe"},
		"verification":    {func(w *world, _ *push.Request) { w.ver.runErr = broken }, "broken pipe"},
		"first read": {func(w *world, _ *push.Request) {
			w.repo.onRead = func(int) error { return broken }
		}, "read " + branch + " at " + display + ": broken pipe; nothing was pushed"},
		"second read": {func(w *world, _ *push.Request) {
			w.repo.onRead = func(n int) error {
				if n == 2 {
					return broken
				}
				return nil
			}
		}, "read " + branch + " at " + display + ": broken pipe; nothing was pushed"},
		"worktree edited during the verification": {func(w *world, _ *push.Request) {
			w.withLeftovers()
			w.ver.onRun = func() { w.repo.tree = edited }
		}, "the worktree changed while pushing"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			req := w.request()
			c.set(w, &req)
			_, err := w.push(t.Context(), req)
			failed(t, err, c.contains)
			w.untouched(t)
		})
	}
}

// A land commit that is not on the verified tip is not sent. It stays, and
// the error and the result name it.
func TestLandCommitOnAnotherParent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.withLeftovers()
	w.repo.onCommit = func() { w.repo.parents["land"] = "late" }
	res, err := w.push(t.Context(), w.request())
	failed(t, err, "the land commit land stays on "+branch, "nothing was sent")
	if res.LandCommit != "land" || !res.LandCommitNew || len(w.repo.sent) != 0 || len(w.recs.appended) != 0 {
		t.Errorf("result %+v, sent %q, recorded %q", res, w.repo.sent, w.recs.types())
	}
}

// A rejected transfer records nothing; the same push succeeds once the
// cause is gone, with the land commit already made.
func TestTransferFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.withLeftovers()
	w.repo.onCreate = func() error { return errors.New("commits must be signed") }
	req := w.request()
	req.Branch = "x"
	res, err := w.push(t.Context(), req)
	failed(t, err, "commits must be signed", "the land commit land stays on "+branch, "nothing was recorded",
		"run gogol push "+runID+" --remote origin --branch x again")
	if res.LandCommit != "land" || res.Outcome != "" || len(w.recs.appended) != 0 {
		t.Errorf("result %+v, recorded %q", res, w.recs.types())
	}
	w.repo.onCreate = nil
	w.repo.trailers = map[string]string{gitmodel.TrailerRun: runID, gitmodel.TrailerKind: "land"}
	res, err = w.push(t.Context(), req)
	if err != nil || res.Commit != "land" || res.LandCommit != "land" || res.LandCommitNew || w.repo.made != 1 || !slices.Equal(w.repo.sent, []string{"land x"}) {
		t.Errorf("again: %+v, %v; %d land commits, sent %q", res, err, w.repo.made, w.repo.sent)
	}
}

// Once the branch is sent, a failure says so, and the same command records
// what is there.
func TestPushedButNotRecorded(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.recs.appendErr[runmodel.EventPushed] = errors.New("disk full")
	_, err := w.push(t.Context(), w.request())
	failed(t, err, "pushed to origin "+branch+" at tip but not recorded (disk full)", "run the same command again: gogol push "+runID+" --remote origin")
	if len(w.repo.sent) != 1 || len(w.recs.appended) != 0 {
		t.Fatalf("sent %q, recorded %q", w.repo.sent, w.recs.types())
	}
	clear(w.recs.appendErr)
	res, err := w.push(t.Context(), w.request())
	if err != nil || res.Outcome != push.OutcomeAlreadyRemote || len(w.repo.sent) != 1 || w.ver.ran != 2 {
		t.Errorf("again: %+v, %v; sent %q, %d verifications", res, err, w.repo.sent, w.ver.ran)
	}
	w.pushed(t)
}

// A push interrupted during the transfer still records what it sent.
func TestCancelledDuringTheTransfer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.repo.onCreate = func() error { cancel(); return nil }
	if _, err := w.push(ctx, w.request()); err != nil {
		t.Fatal(err)
	}
	w.pushed(t)
}

// A run another process holds is refused before its records are read.
func TestRefusedWhileOwned(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	release, err := rundir.Lock(w.state, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = w.push(t.Context(), w.request())
	w.refused(t, err, push.KindRunOwned)
	if len(w.owned) != 0 {
		t.Errorf("ownership calls %q by a push without the lock", w.owned)
	}
}

// The journal is judged before any record of the run and before git.
func TestJournalRefusals(t *testing.T) {
	t.Parallel()
	broken := chained()
	broken[0].Payload = []byte(`{"changed":true}`)
	unchained := chained()
	unchained[0].PrevHash, unchained[0].Hash = nil, nil
	for _, c := range []struct {
		name, head, kind string
		chain            []journal.Entry
	}{
		{"broken", "", push.KindJournal, broken},
		{"unchained", "", push.KindJournal, unchained},
		{"another head", strings.Repeat("0", 64), push.KindJournalHead, chained()},
		// The next refusal: the journal and its head are accepted.
		{"its own head", *chained()[0].Hash, push.KindNoWorktree, chained()},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.recs.chain, w.recs.run.Worktree = c.chain, nil
			req := w.request()
			req.ExpectHead = c.head
			_, err := w.push(t.Context(), req)
			w.refused(t, err, c.kind)
		})
	}
}
