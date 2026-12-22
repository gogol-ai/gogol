//go:build unix

package push_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// fakeForge is the hosting service "hub" of example.com, and the only one
// known.
type fakeForge struct {
	client, repository, ready, listing, creating error
	open                                         []forge.Pull
	created                                      []forge.Request
	// report changes what the service says of a pull request it opened.
	report func(*forge.Pull)
	calls  int // of any method but Name
}

func newForge() *fakeForge { return &fakeForge{} }

func (f *fakeForge) Lookup(name string) (forge.Forge, bool)  { return f, name == "hub" }
func (f *fakeForge) ForHost(host string) (forge.Forge, bool) { return f, host == "example.com" }
func (f *fakeForge) Names() []string                         { return []string{"hub"} }

func (f *fakeForge) Name() string    { return "hub" }
func (f *fakeForge) Hosts() []string { return []string{"example.com"} }
func (f *fakeForge) Client() error   { f.calls++; return f.client }
func (f *fakeForge) Repository(url string) (forge.Repo, error) {
	f.calls++
	if url != destURL {
		return forge.Repo{}, errors.New("asked about another URL")
	}
	return forge.Repo{Host: "example.com", Path: "acme/app"}, f.repository
}
func (f *fakeForge) Ready(context.Context, forge.Repo) error { f.calls++; return f.ready }
func (f *fakeForge) OpenPulls(context.Context, forge.Repo, string) ([]forge.Pull, error) {
	f.calls++
	return f.open, f.listing
}
func (f *fakeForge) Create(_ context.Context, req forge.Request) (forge.Pull, error) {
	f.calls++
	if f.creating != nil {
		return forge.Pull{}, f.creating
	}
	f.created = append(f.created, req)
	pl := pull(7, "tip")
	pl.Draft = req.Draft
	if f.report != nil {
		f.report(&pl)
	}
	return pl, nil
}

// pull is a pull request from the run's branch at commit into main.
func pull(n int, commit string) forge.Pull {
	return forge.Pull{Number: n, URL: fmt.Sprintf("https://example.com/acme/app/pull/%d", n), Base: "main", Head: branch, HeadCommit: commit}
}

func (w *world) prRequest() push.Request {
	req := w.request()
	req.PR = &push.PRRequest{Body: func(_ context.Context, p runmodel.Pushed) ([]byte, error) {
		return []byte("pushed " + p.Commit + " in " + p.Hash), nil
	}}
	return req
}

// opened fails unless the last event is the one run.pr_opened, equal to
// want and to what the push returned.
func (w *world) opened(t *testing.T, res push.Result, want runmodel.PullRequest) {
	t.Helper()
	if types := []string{runmodel.EventPushed, runmodel.EventPROpened}; !slices.Equal(w.recs.types(), types) {
		t.Fatalf("recorded %q, want %q", w.recs.types(), types)
	}
	prs := runmodel.PullRequests(w.recs.appended)
	if len(prs) != 1 || !reflect.DeepEqual(prs[0], want) || res.PR == nil || !reflect.DeepEqual(*res.PR, want) {
		t.Errorf("recorded %+v and returned %+v, want %+v", prs, res.PR, want)
	}
}

func recorded(n int, outcome string) runmodel.PullRequest {
	return runmodel.PullRequest{DestinationID: "dest-id", Branch: branch, Forge: "hub", Repository: "example.com/acme/app", Number: n,
		URL: pull(n, "").URL, Base: "main", HeadCommit: "tip", Outcome: outcome, PushedEvent: "hash-1", At: now, Hash: "hash-2"}
}

func TestOpenPR(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	req := w.prRequest()
	req.PR.Forge, req.PR.Base, req.PR.Draft = "hub", "main", true
	res, err := w.push(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := recorded(7, push.PROutcomeCreated)
	want.Draft = true
	w.opened(t, res, want)
	if want := []forge.Request{{Repo: forge.Repo{Host: "example.com", Path: "acme/app"}, Head: branch, Base: "main", Title: "gogol run " + runID,
		Body: []byte("pushed tip in hash-1"), Draft: true}}; !reflect.DeepEqual(w.forge.created, want) {
		t.Errorf("asked to open %+v, want %+v", w.forge.created, want)
	}
	if res.PRRecorded || res.Pushed == nil || res.Pushed.Hash != "hash-1" || w.stages[len(w.stages)-1] != "before-pr" {
		t.Errorf("result %+v, stages %q", res, w.stages)
	}

	// Asked again, the journal answers: the service may be out of reach.
	calls := w.forge.calls
	w.forge.client = errors.New("not installed")
	res, err = w.push(t.Context(), req)
	if err != nil || !res.AlreadyPushed || !res.PRRecorded || res.PR == nil || res.PR.Number != 7 || w.forge.calls != calls || len(w.recs.appended) != 2 {
		t.Errorf("again: %+v, %v; %d more calls of the service", res, err, w.forge.calls-calls)
	}
}

// A pull request recorded for one branch and destination says nothing of
// another.
func TestPRPerBranchAndDestination(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*world, *push.Request){
		"another branch": func(w *world, req *push.Request) {
			req.Branch = "y"
			w.forge.report = func(p *forge.Pull) { p.Head = "y" }
		},
		"another destination": func(w *world, _ *push.Request) {
			w.repo.dest.ID, w.repo.remote = "other-id", map[string]string{}
		},
	} {
		w := newWorld(t)
		if _, err := w.push(t.Context(), w.prRequest()); err != nil {
			t.Fatal(err)
		}
		// Pushed without a pull request first, so that only the record of
		// the pull request is in question.
		req := w.request()
		change(w, &req)
		if _, err := w.push(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		req.PR = w.prRequest().PR
		res, err := w.push(t.Context(), req)
		if err != nil || !res.AlreadyPushed || res.PRRecorded || len(w.forge.created) != 2 || len(runmodel.PullRequests(w.recs.appended)) != 2 {
			t.Errorf("%s: %+v, %v; opened %d", name, res, err, len(w.forge.created))
		}
	}
}

// A push interrupted while the service opens the pull request still records
// it.
func TestCancelledWhileOpeningThePR(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.forge.report = func(*forge.Pull) { cancel() }
	res, err := w.push(ctx, w.prRequest())
	if err != nil {
		t.Fatal(err)
	}
	w.opened(t, res, recorded(7, push.PROutcomeCreated))
}

// The one open pull request at the pushed commit, into the base asked for,
// is recorded; none is opened.
func TestPRAlreadyOpen(t *testing.T) {
	t.Parallel()
	release := pull(4, "tip")
	release.Base = "release"
	for name, c := range map[string]struct {
		base string
		open []forge.Pull
	}{
		"only one":             {"", []forge.Pull{pull(3, "tip")}},
		"beside another base":  {"main", []forge.Pull{release, pull(3, "tip")}},
		"beside an old commit": {"", []forge.Pull{pull(2, "old"), pull(3, "tip")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.forge.open = c.open
			req := w.prRequest()
			req.PR.Base = c.base
			res, err := w.push(t.Context(), req)
			if err != nil || len(w.forge.created) != 0 {
				t.Fatalf("err = %v, opened %+v", err, w.forge.created)
			}
			w.opened(t, res, recorded(3, push.PROutcomeAlreadyOpen))
		})
	}
}

// serviceProblems are the reasons not to be able to use a service at all.
var serviceProblems = map[string]struct {
	kind     string
	set      func(w *world, req *push.Request)
	contains string
}{
	"unknown name": {push.KindForgeUnknown, func(_ *world, req *push.Request) { req.PR.Forge = "lab" }, "--forge lab: no such hosting service (known: hub)"},
	"unknown host": {push.KindForgeUnknown, func(w *world, _ *push.Request) { w.repo.dest.URL = "https://user:secret@git.example.org/a.git" },
		"no hosting service is known for git.example.org (known: hub)"},
	"local path":        {push.KindForgeUnknown, func(w *world, _ *push.Request) { w.repo.dest.URL = "/srv/app.git" }, "is not on a hosting service"},
	"no client":         {push.KindForgeUnavailable, func(w *world, _ *push.Request) { w.forge.client = errors.New("not installed") }, "needs the hub client: not installed"},
	"not a repository":  {push.KindForgeRepository, func(w *world, _ *push.Request) { w.forge.repository = forge.ErrNotRepository }, display + " is not a hub repository"},
	"client signed out": {push.KindForgeUnavailable, func(w *world, _ *push.Request) { w.forge.ready = errors.New("signed out") }, "signed out"},
}

// Before the push these are refusals, and nothing is verified or sent.
func TestServiceRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range serviceProblems {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			req := w.prRequest()
			c.set(w, &req)
			_, err := w.push(t.Context(), req)
			w.refused(t, err, c.kind, c.contains, "nothing was pushed")
			if w.repo.reads != 0 || len(w.ver.requests) != 0 {
				t.Errorf("%d reads of the remote, %d verifications", w.repo.reads, len(w.ver.requests))
			}
		})
	}
}

// Once the branch is pushed they are failures of the pull request alone.
func TestServiceFailuresAfterAPush(t *testing.T) {
	t.Parallel()
	for name, c := range serviceProblems {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			if _, err := w.push(t.Context(), w.request()); err != nil {
				t.Fatal(err)
			}
			req := w.prRequest()
			c.set(w, &req)
			res, err := w.push(t.Context(), req)
			w.prFailed(t, res, err, c.contains)
		})
	}
}

// prFailed fails unless err is a failure of the pull-request step after a
// push that stays recorded, without a pull request.
func (w *world) prFailed(t *testing.T, res push.Result, err error, contains ...string) {
	t.Helper()
	var f *push.PRFailure
	if !errors.As(err, &f) {
		t.Fatalf("err = %v, want a PRFailure", err)
	}
	failed(t, err, contains...)
	if want := []string{runmodel.EventPushed}; !slices.Equal(w.recs.types(), want) || res.PR != nil || res.Commit != "tip" {
		t.Errorf("recorded %q, want %q; result %+v", w.recs.types(), want, res)
	}
}

func TestPRFailures(t *testing.T) {
	t.Parallel()
	broken := errors.New("broken pipe")
	// The remote is read twice by the push, and then for the pull request.
	thirdRead := func(w *world, f func() error) {
		w.repo.onRead = func(n int) error {
			if n == 3 {
				return f()
			}
			return nil
		}
	}
	reports := func(change func(*forge.Pull)) func(*world, *push.Request) {
		return func(w *world, _ *push.Request) { w.forge.report = change }
	}
	for name, c := range map[string]struct {
		set      func(w *world, req *push.Request)
		asked    bool // the service was asked to open one
		contains []string
	}{
		"listing": {set: func(w *world, _ *push.Request) { w.forge.listing = broken }, contains: []string{"broken pipe"}},
		"open at another commit": {set: func(w *world, _ *push.Request) { w.forge.open = []forge.Pull{pull(3, "old")} },
			contains: []string{"#3 into main at old", "not at the pushed commit tip", "does not change a pull request"}},
		"open into another base": {set: func(w *world, req *push.Request) {
			w.forge.open, req.PR.Base = []forge.Pull{pull(3, "tip")}, "release"
		}, contains: []string{"#3 into main at tip", "the pushed commit tip into release"}},
		"open from another branch": {set: func(w *world, _ *push.Request) {
			pl := pull(3, "tip")
			pl.Head = "theirs"
			w.forge.open = []forge.Pull{pl}
		}, contains: []string{"already has an open pull request"}},
		"two open": {set: func(w *world, _ *push.Request) { w.forge.open = []forge.Pull{pull(3, "tip"), pull(4, "tip")} },
			contains: []string{"2 open pull requests", "#3 into main, #4 into main", "--base"}},
		"open without a URL": {set: func(w *world, _ *push.Request) {
			pl := pull(3, "tip")
			pl.URL = ""
			w.forge.open = []forge.Pull{pl}
		}, contains: []string{"(#3, no URL)", "it reported no URL; it is not recorded"}},
		"no description builder": {set: func(_ *world, req *push.Request) { req.PR.Body = nil }, contains: []string{"no description builder"}},
		"description": {set: func(_ *world, req *push.Request) {
			req.PR.Body = func(context.Context, runmodel.Pushed) ([]byte, error) { return nil, broken }
		}, contains: []string{"the description cannot be built: broken pipe"}},
		"remote unreadable": {set: func(w *world, _ *push.Request) { thirdRead(w, func() error { return broken }) },
			contains: []string{"broken pipe; no pull request was opened"}},
		"remote branch deleted": {set: func(w *world, _ *push.Request) {
			thirdRead(w, func() error { delete(w.repo.remote, branch); return nil })
		}, contains: []string{"no longer exists at " + display}},
		"remote branch moved": {set: func(w *world, _ *push.Request) {
			thirdRead(w, func() error { w.repo.remote[branch] = "theirs"; return nil })
		}, contains: []string{"is now at theirs, not at the pushed and verified commit tip"}},
		"opening": {set: func(w *world, _ *push.Request) { w.forge.creating = broken }, contains: []string{"broken pipe"}},
		"opened without a number": {set: reports(func(p *forge.Pull) { p.Number = 0 }), asked: true,
			contains: []string{"it reported no number; it is not recorded"}},
		"opened without a URL": {set: reports(func(p *forge.Pull) { p.URL = "" }), asked: true, contains: []string{"it reported no URL"}},
		"opened from another branch": {set: reports(func(p *forge.Pull) { p.Head = "" }), asked: true,
			contains: []string{"it is from no branch, not " + branch}},
		"opened into another base": {set: func(w *world, req *push.Request) { req.PR.Base = "release" }, asked: true,
			contains: []string{"it is into main, not release"}},
		"opened at another commit": {set: reports(func(p *forge.Pull) { p.HeadCommit = "theirs" }), asked: true,
			contains: []string{"its head is theirs, not the pushed and verified commit tip", "it is not recorded"}},
		"not recorded": {set: func(w *world, _ *push.Request) { w.recs.appendErr[runmodel.EventPROpened] = errors.New("disk full") }, asked: true,
			contains: []string{"pull request #7 (" + pull(7, "").URL + ") is open but not recorded (disk full)"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			req := w.prRequest()
			c.set(w, &req)
			res, err := w.push(t.Context(), req)
			w.prFailed(t, res, err, c.contains...)
			if (len(w.forge.created) == 1) != c.asked {
				t.Errorf("asked to open %+v", w.forge.created)
			}
		})
	}
}

// A push that fails with --open-pr names the flag in the command to repeat,
// and does not go on to the pull request.
func TestNoPRWithoutARecordedPush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.recs.appendErr[runmodel.EventPushed] = errors.New("disk full")
	_, err := w.push(t.Context(), w.prRequest())
	failed(t, err, "not recorded (disk full)", "gogol push "+runID+" --remote origin --open-pr")
	if len(w.forge.created) != 0 {
		t.Errorf("opened %+v", w.forge.created)
	}
}
