//go:build unix

package push_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// A push alone, against ports in memory: what it asks, refuses, sends and
// records. Pushes of whole runs in real repositories are tests of the
// engine.

const (
	runID   = "20260101-000000-abcdef"
	branch  = "gogol/" + runID
	destURL = "https://user:secret@example.com/acme/app.git"
	display = "https://example.com/acme/app.git"
)

// judged is the tree the run's evidence judged, edited another one.
var (
	judged = &snapshot.Snapshot{Files: map[string]snapshot.Entry{"a": {Hash: "judged"}}}
	edited = &snapshot.Snapshot{Files: map[string]snapshot.Entry{"a": {Hash: "edited"}}}
)

// fakeRepo is a repository with the run's branch at head, made on "base",
// and one remote with the branches of remote. It embeds the port, so a call
// the test does not expect panics.
type fakeRepo struct {
	push.Repo
	head     string
	dirty    []string
	tree     *snapshot.Snapshot
	parents  map[string]string // of each commit
	trees    map[string]string // of each commit
	trailers map[string]string // of the branch tip

	dest    gitmodel.Destination
	destErr error
	remote  map[string]string
	reads   int      // of the remote
	sent    []string // commit and branch of each push
	made    int      // land commits

	other      bool // the operator's checkout is of another repository
	noCheckout bool
	contains   bool // the operator's checkout has the run's base commit
	gitErr     error
	invalid    string // a branch name git does not accept
	worktree   error
	onRead     func(n int) error // before the n-th read of the remote
	onCreate   func() error      // before the branch is created
	onCommit   func()            // after the land commit
}

func (r *fakeRepo) TopLevel(_ context.Context, dir string) (string, error) {
	if r.noCheckout {
		return "", errors.New("not a git repository")
	}
	return strings.TrimSuffix(dir, "/sub"), nil
}
func (r *fakeRepo) CommonDir(context.Context, string) (string, error) { return "/run-repo/.git", nil }
func (r *fakeRepo) SameRepository(context.Context, string, string) (bool, error) {
	return !r.other, nil
}
func (r *fakeRepo) Contains(_ context.Context, _, sha string) bool {
	return r.contains && sha == "base"
}
func (r *fakeRepo) PushGitVersion(context.Context) error { return r.gitErr }
func (r *fakeRepo) PushDestination(_ context.Context, _, remote string) (gitmodel.Destination, error) {
	d := r.dest
	d.Remote = remote
	return d, r.destErr
}
func (r *fakeRepo) ValidBranch(_ context.Context, _, name string) error {
	if name == r.invalid {
		return fmt.Errorf("%q is not a branch name", name)
	}
	return nil
}
func (r *fakeRepo) Verify(context.Context, string, string) error { return r.worktree }
func (r *fakeRepo) Head(context.Context, string, string) (string, error) {
	return r.head, nil
}
func (r *fakeRepo) HeadTrailers(context.Context, string, string) (map[string]string, error) {
	return r.trailers, nil
}
func (r *fakeRepo) Dirty(context.Context, string) ([]string, error) { return r.dirty, nil }
func (r *fakeRepo) Scan(context.Context, string, string) (*snapshot.Snapshot, error) {
	return r.tree, nil
}
func (r *fakeRepo) ChangedPaths(context.Context, string, string, string) ([]string, error) {
	return r.dirty, nil
}
func (r *fakeRepo) RevParse(_ context.Context, _, rev string) (string, error) {
	var sha string
	if c, ok := strings.CutSuffix(rev, "^1"); ok {
		sha = r.parents[c]
	} else if c, ok := strings.CutSuffix(rev, "^{tree}"); ok {
		sha = r.trees[c]
	}
	if sha == "" {
		return "", fmt.Errorf("unknown revision %s", rev)
	}
	return sha, nil
}
func (r *fakeRepo) Commit(_ context.Context, _, _ string, _ gitmodel.CommitMessage, at time.Time) (string, bool, error) {
	if !at.Equal(now) {
		return "", false, fmt.Errorf("committed at %s", at)
	}
	r.made++
	r.parents["land"], r.trees["land"] = r.head, "leftovers"
	r.head, r.dirty = "land", nil
	if r.onCommit != nil {
		r.onCommit()
	}
	return "land", true, nil
}

func (r *fakeRepo) LsRemoteHead(_ context.Context, _ string, d gitmodel.Destination, name string) (string, bool, error) {
	r.reads++
	if d.URL != r.dest.URL {
		return "", false, errors.New("another destination " + d.URL)
	}
	if r.onRead != nil {
		if err := r.onRead(r.reads); err != nil {
			return "", false, err
		}
	}
	sha, ok := r.remote[name]
	return sha, ok, nil
}
func (r *fakeRepo) PushCreate(_ context.Context, _ string, d gitmodel.Destination, sha, name string) (string, error) {
	if d.URL != r.dest.URL {
		return "", errors.New("another destination " + d.URL)
	}
	if r.onCreate != nil {
		if err := r.onCreate(); err != nil {
			return "", err
		}
	}
	r.sent = append(r.sent, sha+" "+name)
	r.remote[name] = sha
	return gitmodel.PushCreated, nil
}

// records are the records of one succeeded run of one task, and the events
// appended to them.
type records struct {
	run       runmodel.RunRecord
	chain     []journal.Entry
	noAnchor  bool
	appended  []runmodel.EventRecord
	appendErr map[string]error // by event type
	eventsErr error
}

func (r *records) GetRun(context.Context, string) (runmodel.RunRecord, error) { return r.run, nil }
func (r *records) ChainEntries(context.Context, string) ([]journal.Entry, error) {
	return r.chain, nil
}
func (r *records) Events(context.Context, string) ([]runmodel.EventRecord, error) {
	if r.eventsErr != nil {
		return nil, r.eventsErr
	}
	var evs []runmodel.EventRecord
	if !r.noAnchor {
		evs = append(evs, runmodel.EventRecord{TaskID: "t", Type: "task.succeeded", Payload: `{"attempt":1}`})
	}
	return append(evs, r.appended...), nil
}
func (r *records) Attempts(context.Context, string, string) ([]runmodel.AttemptRecord, error) {
	return []runmodel.AttemptRecord{{N: 1, TreeSHA256: judged.Hash()}}, nil
}
func (r *records) AppendRunEvent(ctx context.Context, _, typ string, detail map[string]any, at time.Time) error {
	if err := errors.Join(ctx.Err(), r.appendErr[typ]); err != nil {
		return err
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	r.appended = append(r.appended, runmodel.EventRecord{Type: typ, Payload: string(b), At: at, Hash: fmt.Sprintf("hash-%d", len(r.appended)+1)})
	return nil
}

// types are the types of the appended events.
func (r *records) types() []string {
	var ts []string
	for _, ev := range r.appended {
		ts = append(ts, ev.Type)
	}
	return ts
}

// chained is the journal of one hashed event of the run.
func chained() []journal.Entry {
	e := journal.Entry{Seq: 1, RunID: runID, Type: "run.created", Payload: []byte(`{}`), At: "2026-01-01T00:00:00Z"}
	prev := journal.Genesis(runID)
	p, h := journal.Hex(prev), journal.Hex(journal.Hash(e, prev))
	e.PrevHash, e.Hash = &p, &h
	return []journal.Entry{e}
}

// fakeVerifier judges src, by default what a verifier has to: the branch
// tip, or the snapshot "snap" made on it when the worktree is dirty.
type fakeVerifier struct {
	repo      *fakeRepo
	src, kind string
	verdict   push.Verdict
	prepErr   error
	runErr    error
	onRun     func() // while the checks run
	requests  []push.VerifyRequest
	ran       int
}

func (v *fakeVerifier) Prepare(_ context.Context, req push.VerifyRequest) (push.Session, error) {
	v.requests = append(v.requests, req)
	return v, v.prepErr
}
func (v *fakeVerifier) Source() (string, string) {
	switch {
	case v.src != "":
		return v.src, v.kind
	case len(v.repo.dirty) > 0:
		v.repo.parents["snap"], v.repo.trees["snap"] = v.repo.head, "leftovers"
		return "snap", runmodel.VerifySourceSnapshot
	}
	return v.repo.head, runmodel.VerifySourceBranch
}
func (v *fakeVerifier) Run(context.Context) (push.Verdict, error) {
	v.ran++
	if v.onRun != nil {
		v.onRun()
	}
	return v.verdict, v.runErr
}

var now = time.Unix(1000, 0)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return now }

// world is a push's collaborators, and what it told its caller.
type world struct {
	repo   *fakeRepo
	recs   *records
	ver    *fakeVerifier
	forge  *fakeForge
	state  string
	stages []string
	owned  []string // each ownership call, and whether the run's lock was held
}

// newWorld is a succeeded run with a clean worktree, whose tree is the
// judged one, and a remote without branches.
func newWorld(t *testing.T) *world {
	root := t.TempDir()
	repo := &fakeRepo{head: "tip", tree: judged, parents: map[string]string{"tip": "base"}, trees: map[string]string{},
		dest: gitmodel.Destination{URL: destURL, ID: "dest-id", Display: display}, remote: map[string]string{}}
	return &world{state: t.TempDir(), repo: repo, forge: newForge(),
		ver: &fakeVerifier{repo: repo, verdict: push.Verdict{Result: runmodel.VerifyVerified, Counts: map[string]int{"reproduced": 2},
			Sandbox: "none", CountsText: "2 reproduced", Report: "the report\n", EventHash: "verified-hash"}},
		recs: &records{chain: chained(), appendErr: map[string]error{},
			run: runmodel.RunRecord{ID: runID, Status: runmodel.RunSucceeded, WorkDir: root,
				Worktree: &runmodel.Worktree{Root: root, Branch: branch, BaseCommit: "base"}}}}
}

// withLeftovers leaves the run's worktree uncommitted.
func (w *world) withLeftovers() { w.repo.dirty = []string{"a"} }

// request is a push to origin from the operator's checkout.
func (w *world) request() push.Request {
	return push.Request{RunID: runID, CheckoutDir: "/repo", Remote: "origin", Verifier: w.ver}
}

func (w *world) push(ctx context.Context, req push.Request) (push.Result, error) {
	return push.Run(ctx, push.Config{
		Store: w.recs, Repo: w.repo, Forges: w.forge, StateDir: w.state, Clock: fixedClock{},
		Tree: runtree.Tree{Repo: w.repo, StateDir: w.state, Clock: fixedClock{}},
		Ownership: func(_ context.Context, id string, end bool) {
			call := "take"
			if end {
				call = "end"
			}
			if rundir.IsOwned(w.state, id) {
				call += " locked"
			}
			w.owned = append(w.owned, call)
		},
		At: func(s string) { w.stages = append(w.stages, s) },
	}, req)
}

// untouched fails unless nothing was committed, sent or recorded.
func (w *world) untouched(t *testing.T) {
	t.Helper()
	if w.repo.made != 0 || len(w.repo.sent) != 0 || len(w.recs.appended) != 0 {
		t.Errorf("%d land commits, sent %q, recorded %q; want nothing", w.repo.made, w.repo.sent, w.recs.types())
	}
}

// refused fails unless err is a refusal of kind that names no credential,
// and nothing was committed, sent or recorded.
func (w *world) refused(t *testing.T, err error, kind string, contains ...string) {
	t.Helper()
	var r *push.Refusal
	if !errors.As(err, &r) || !errors.Is(err, push.ErrRefused) || r.Kind != kind {
		t.Fatalf("err = %v, want refusal %s", err, kind)
	}
	saying(t, err, contains...)
	w.untouched(t)
}

// failed fails unless err is an error that is no refusal.
func failed(t *testing.T, err error, contains ...string) {
	t.Helper()
	if err == nil || errors.Is(err, push.ErrRefused) {
		t.Fatalf("err = %v, want an error that is no refusal", err)
	}
	saying(t, err, contains...)
}

func saying(t *testing.T, err error, contains ...string) {
	t.Helper()
	for _, want := range contains {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message lacks %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("the message holds a credential:\n%v", err)
	}
}

// ownedUnderTheLock fails unless the ownership was taken and ended while the
// run's lock was held, and the lock is free now.
func (w *world) ownedUnderTheLock(t *testing.T) {
	t.Helper()
	if want := []string{"take locked", "end locked"}; !slices.Equal(w.owned, want) {
		t.Errorf("ownership calls %q, want %q", w.owned, want)
	}
	if rundir.IsOwned(w.state, runID) {
		t.Error("the run's lock is still held")
	}
}
