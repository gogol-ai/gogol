//go:build unix

package engine_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/forge"
	chain "github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
)

// Opening a pull request with a fake hosting service.

type fakeForge struct {
	name      string
	clientErr error
	readyErr  error
	repoErr   error
	open      []forge.Pull
	createErr error
	head      string            // the head commit Create reports; "" for the request's pushed commit
	mangle    func(*forge.Pull) // changes what Create reports
	calls     []string
	created   []forge.Request
	ready     atomic.Int32
}

// fakeForges are the hosting services an engine is given (UseForges).
type fakeForges []*fakeForge

func (fs fakeForges) Lookup(name string) (forge.Forge, bool) {
	for _, f := range fs {
		if f.name == name {
			return f, true
		}
	}
	return nil, false
}

func (fakeForges) ForHost(string) (forge.Forge, bool) { return nil, false }

func (fs fakeForges) Names() []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.name)
	}
	return out
}

// useForges gives eng the env's hosting services, if it has any.
func (e *env) useForges(eng *engine.Engine) {
	if len(e.forges) > 0 {
		eng.UseForges(e.forges)
	}
}

// fakeForge adds a hosting service to those of the env's pushing engines.
func (e *env) fakeForge() *fakeForge {
	f := &fakeForge{name: "fake"}
	e.forges = append(e.forges, f)
	return f
}

func (f *fakeForge) Name() string    { return f.name }
func (f *fakeForge) Hosts() []string { return nil }
func (f *fakeForge) Repository(string) (forge.Repo, error) {
	if f.repoErr != nil {
		return forge.Repo{}, f.repoErr
	}
	return forge.Repo{Host: "forge.example", Path: "acme/app"}, nil
}
func (f *fakeForge) Client() error { f.calls = append(f.calls, "client"); return f.clientErr }
func (f *fakeForge) Ready(context.Context, forge.Repo) error {
	f.ready.Add(1)
	f.calls = append(f.calls, "ready")
	return f.readyErr
}
func (f *fakeForge) OpenPulls(_ context.Context, _ forge.Repo, branch string) ([]forge.Pull, error) {
	f.calls = append(f.calls, "list "+branch)
	return f.open, nil
}
func (f *fakeForge) Create(_ context.Context, req forge.Request) (forge.Pull, error) {
	f.calls = append(f.calls, "create")
	if f.createErr != nil {
		return forge.Pull{}, f.createErr
	}
	f.created = append(f.created, req)
	n := len(f.created) + 10
	p := forge.Pull{Number: n, URL: fmt.Sprintf("https://forge.example/acme/app/pull/%d", n), Base: req.Base, Head: req.Head, HeadCommit: f.head, Draft: req.Draft}
	if p.Base == "" {
		p.Base = "main"
	}
	if f.mangle != nil {
		f.mangle(&p)
	}
	f.open = append(f.open, p)
	return p, nil
}

func (e *env) prEvents(t *testing.T, id string) []runmodel.PullRequest {
	t.Helper()
	evs, err := e.store.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []runmodel.PullRequest
	for _, ev := range evs {
		if ev.Type == runmodel.EventPROpened {
			p, err := runmodel.ParsePullRequest(ev)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		}
	}
	return out
}

func body(_ context.Context, p runmodel.Pushed) ([]byte, error) {
	return []byte("summary of " + p.Commit + "\n"), nil
}

func TestPushOpenPR(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	tip := p.head(t)
	f := e.fakeForge()
	f.head = tip
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: "main", Draft: true, Body: body}})
	if err != nil {
		t.Fatal(err)
	}
	if res.PR == nil || res.PR.Number != 11 || res.PR.Outcome != push.PROutcomeCreated || res.PRRecorded || res.PR.HeadCommit != tip {
		t.Fatalf("%+v", res.PR)
	}
	if strings.Join(f.calls, ",") != "client,ready,list x,create" {
		t.Errorf("calls %v", f.calls)
	}
	c := f.created[0]
	if c.Head != "x" || c.Base != "main" || !c.Draft || c.Title != "gogol run "+p.id || string(c.Body) != "summary of "+tip+"\n" ||
		c.Repo.String() != "forge.example/acme/app" {
		t.Errorf("request %+v", c)
	}
	ps, prs := e.pushedEvents(t, p.id), e.prEvents(t, p.id)
	if len(ps) != 1 || len(prs) != 1 {
		t.Fatalf("%d pushes, %d pull requests", len(ps), len(prs))
	}
	pr := prs[0]
	if pr.PushedEvent != ps[0].Hash || pr.PushedEvent == "" || pr.DestinationID != ps[0].DestinationID || pr.Branch != "x" ||
		pr.Forge != f.name || pr.Repository != "forge.example/acme/app" || pr.Base != "main" || !pr.Draft || pr.URL == "" {
		t.Errorf("event %+v", pr)
	}
	es, _ := e.db.ChainEntries(context.Background(), p.id)
	if r := chain.Verify(es); r.Break != nil || r.Unchained() {
		t.Errorf("chain: %+v", r)
	}

	// Again: printed from the record, the service not contacted, nothing sent.
	f.calls = nil
	n := netCount(t)
	again, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: "develop", Body: body}})
	if err != nil || !again.AlreadyPushed || !again.PRRecorded || again.PR.Number != 11 || n.Load() != 0 {
		t.Fatalf("again: %+v %v", again, err)
	}
	if len(f.calls) != 0 || len(e.prEvents(t, p.id)) != 1 || len(f.created) != 1 {
		t.Errorf("calls %v", f.calls)
	}
}

// Pushed without --open-pr, then with it: nothing sent or verified again.
func TestPushOpenPRAfterPush(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	if _, err := e.push(p, push.Request{Branch: "x"}); err != nil {
		t.Fatal(err)
	}
	f := e.fakeForge()
	f.head = p.head(t)
	refs := refsAt(t, p.bare)
	n := netCount(t)
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	// One read of the remote branch, nothing sent, nothing verified.
	if err != nil || !res.AlreadyPushed || res.PR == nil || res.PR.Outcome != push.PROutcomeCreated || n.Load() != 1 || p.v.prepared != 1 ||
		refsAt(t, p.bare) != refs {
		t.Fatalf("%+v %v net %d", res, err, n.Load())
	}
	if f.created[0].Base != "" || f.created[0].Draft {
		t.Errorf("%+v", f.created[0])
	}
}

// Every refusal of the service comes before anything is verified or sent.
func TestPushOpenPRRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setup func(f *fakeForge, pr *push.PRRequest)
		kind  string
		msg   string
	}{
		"unknown forge": {func(f *fakeForge, pr *push.PRRequest) { pr.Forge = "gitea" }, push.KindForgeUnknown, "no such hosting service"},
		"local path":    {func(f *fakeForge, pr *push.PRRequest) { pr.Forge = "" }, push.KindForgeUnknown, "is not on a hosting service"},
		"no client": {func(f *fakeForge, pr *push.PRRequest) {
			f.clientErr = fmt.Errorf("%w: gh is not on PATH", forge.ErrUnavailable)
		}, push.KindForgeUnavailable, "gh is not on PATH"},
		"not signed in": {func(f *fakeForge, pr *push.PRRequest) {
			f.readyErr = fmt.Errorf("%w: not signed in", forge.ErrUnavailable)
		}, push.KindForgeUnavailable, "not signed in"},
		"not a repo": {func(f *fakeForge, pr *push.PRRequest) { f.repoErr = forge.ErrNotRepository }, push.KindForgeRepository, "is not a"},
		"bad base":   {func(f *fakeForge, pr *push.PRRequest) { pr.Base = "a..b" }, push.KindBranchInvalid, "--base"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			f := e.fakeForge()
			pr := &push.PRRequest{Forge: f.name, Body: body}
			c.setup(f, pr)
			tip := p.head(t)
			n := netCount(t)
			_, err := e.push(p, push.Request{Branch: "x", PR: pr})
			r := pushRefused(t, err, c.kind)
			if !strings.Contains(r.Msg, c.msg) || !strings.Contains(r.Msg, "nothing was pushed") {
				t.Errorf("message %q", r.Msg)
			}
			if refsAt(t, p.bare) != "" || p.head(t) != tip || n.Load() != 0 || p.v.prepared != 0 || len(e.pushedEvents(t, p.id)) != 0 {
				t.Errorf("something happened: net %d, verified %d", n.Load(), p.v.prepared)
			}
		})
	}
}

func TestPushOpenPRFound(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	tip := p.head(t)
	f := e.fakeForge()
	f.open = []forge.Pull{{Number: 3, URL: "u3", Base: "main", Head: "x", HeadCommit: tip}}
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: "main", Body: body}})
	if err != nil || res.PR == nil || res.PR.Number != 3 || res.PR.Outcome != push.PROutcomeAlreadyOpen || len(f.created) != 0 {
		t.Fatalf("%+v %v", res.PR, err)
	}
}

func TestPushOpenPRNotChanged(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		pull forge.Pull
		base string
	}{
		"other commit": {forge.Pull{Number: 4, Base: "main", Head: "x", HeadCommit: strings.Repeat("b", 40)}, ""},
		"other base":   {forge.Pull{Number: 5, Base: "develop", Head: "x"}, "main"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			f := e.fakeForge()
			if c.pull.HeadCommit == "" {
				c.pull.HeadCommit = p.head(t)
			}
			f.open = []forge.Pull{c.pull}
			_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: c.base, Body: body}})
			var pf *push.PRFailure
			if !errors.As(err, &pf) || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), fmt.Sprintf("#%d", c.pull.Number)) ||
				!strings.Contains(err.Error(), "does not change") {
				t.Fatalf("err = %v", err)
			}
			if len(f.created) != 0 || len(e.prEvents(t, p.id)) != 0 || len(e.pushedEvents(t, p.id)) != 1 {
				t.Error("created, recorded, or the push not recorded")
			}
		})
	}
}

func TestPushOpenPRCreateFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	f := e.fakeForge()
	f.head = p.head(t)
	f.createErr = errors.New("gh pr create: Head sha can't be blank")
	_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	var pf *push.PRFailure
	if !errors.As(err, &pf) || !strings.Contains(err.Error(), "Head sha") {
		t.Fatalf("err = %v", err)
	}
	if len(e.pushedEvents(t, p.id)) != 1 || len(e.prEvents(t, p.id)) != 0 {
		t.Fatal("records")
	}
	// The next invocation sends and verifies nothing, and opens it.
	f.createErr = nil
	n := netCount(t)
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	if err != nil || res.PR == nil || res.PR.Outcome != push.PROutcomeCreated || n.Load() != 1 || p.v.prepared != 1 {
		t.Fatalf("%+v %v net %d", res, err, n.Load())
	}
}

// failPRAppend is a store whose run.pr_opened events cannot be written.
type failPRAppend struct{ *sqlite.Store }

func (f failPRAppend) AppendRunEvent(ctx context.Context, id, typ string, d map[string]any, at time.Time) error {
	if typ == runmodel.EventPROpened {
		return errors.New("disk full")
	}
	return f.Store.AppendRunEvent(ctx, id, typ, d, at)
}

func TestPushOpenPRRecordFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	f := e.fakeForge()
	f.head = p.head(t)
	eng := newEngine(failPRAppend{e.db}, map[string]engine.Executor{"shell": noAgent()}, e.stateDir, nil)
	e.useForges(eng)
	_, err := eng.Push(context.Background(), push.Request{RunID: p.id, CheckoutDir: p.top, Remote: "origin", Branch: "x", Verifier: p.v,
		PR: &push.PRRequest{Forge: f.name, Body: body}})
	var pf *push.PRFailure
	if !errors.As(err, &pf) || !strings.Contains(err.Error(), "open but not recorded") {
		t.Fatalf("err = %v", err)
	}
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	if err != nil || res.PR == nil || res.PR.Outcome != push.PROutcomeAlreadyOpen || res.PR.Number != 11 || len(f.created) != 1 {
		t.Fatalf("%+v %v", res.PR, err)
	}
}

func TestPullRequestsLastPerKey(t *testing.T) {
	t.Parallel()
	ev := func(dest, branch string, n int) runmodel.EventRecord {
		return runmodel.EventRecord{Type: runmodel.EventPROpened, Payload: fmt.Sprintf(`{"destination_id":%q,"branch":%q,"number":%d}`, dest, branch, n)}
	}
	got := runmodel.PullRequests([]runmodel.EventRecord{ev("d1", "x", 1), ev("d2", "x", 2), ev("d1", "x", 3), {Type: runmodel.EventPROpened, Payload: `{}`}})
	if len(got) != 2 || got[0].Number != 2 || got[1].Number != 3 {
		t.Fatalf("%+v", got)
	}
}

func prFailed(t *testing.T, err error, want string) {
	t.Helper()
	var pf *push.PRFailure
	if !errors.As(err, &pf) || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want a PRFailure with %q", err, want)
	}
}

// The remote branch moved after the push: no pull request is opened from
// it, whether it moved before a later --open-pr or during this command.
func TestPushOpenPRRemoteHeadMoved(t *testing.T) {
	t.Run("before a later --open-pr", func(t *testing.T) {
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		if _, err := e.push(p, push.Request{Branch: "x"}); err != nil {
			t.Fatal(err)
		}
		gitOut(t, p.bare, "update-ref", "refs/heads/x", gitOut(t, p.bare, "rev-parse", "x^"))
		f := e.fakeForge()
		_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
		prFailed(t, err, "not at the pushed and verified commit")
		if len(f.created) != 0 || len(e.prEvents(t, p.id)) != 0 {
			t.Error("a pull request was opened or recorded")
		}
		gitOut(t, p.bare, "update-ref", "-d", "refs/heads/x")
		_, err = e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
		prFailed(t, err, "no longer exists")
	})
	t.Run("during the command", func(t *testing.T) {
		e := newEnv(t)
		p := e.pushRun(t, guardedWF)
		f := e.fakeForge()
		engine.SetPushHook(func(stage string) {
			if stage == "before-pr" {
				gitOut(t, p.bare, "update-ref", "refs/heads/x", gitOut(t, p.bare, "rev-parse", "x^"))
			}
		})
		defer engine.SetPushHook(nil)
		_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
		prFailed(t, err, "not at the pushed and verified commit")
		if len(f.created) != 0 || len(e.prEvents(t, p.id)) != 0 || len(e.pushedEvents(t, p.id)) != 1 {
			t.Error("records")
		}
	})
}

// The service reports another head for the pull request it opened: the
// command fails naming it, records nothing, and does not change it.
func TestPushOpenPRCreatedWithUnexpectedHead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	f := e.fakeForge()
	f.head = strings.Repeat("b", 40)
	_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	prFailed(t, err, "#11")
	if !strings.Contains(err.Error(), "not recorded") || len(e.prEvents(t, p.id)) != 0 || len(f.created) != 1 {
		t.Fatalf("err = %v", err)
	}
	// Again: the open pull request is at another commit; it is not taken.
	_, err = e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	prFailed(t, err, "does not change")
	if len(f.created) != 1 || len(e.prEvents(t, p.id)) != 0 {
		t.Error("opened or recorded")
	}
}

// A recorded pull request is printed without the service: no client, no
// sign-in, not even a known --forge needed.
func TestPushOpenPRRecordedWithoutClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	f := e.fakeForge()
	f.head = p.head(t)
	if _, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}}); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	f.clientErr = fmt.Errorf("%w: gh is not on PATH", forge.ErrUnavailable)
	f.readyErr = f.clientErr
	for _, name := range []string{f.name, "gitea"} {
		res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: name, Body: body}})
		if err != nil || !res.PRRecorded || res.PR.Number != 11 {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %v", f.calls)
	}
}

// The repository cannot be seen by the service's account: refused before
// anything is published.
func TestPushOpenPRRepositoryInaccessible(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	f := e.fakeForge()
	f.readyErr = forge.Unavailable("the account gh uses on github.com cannot see github.com/acme/app")
	n := netCount(t)
	_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	r := pushRefused(t, err, push.KindForgeUnavailable)
	if !strings.Contains(r.Msg, "cannot see") || refsAt(t, p.bare) != "" || n.Load() != 0 || p.v.prepared != 0 {
		t.Fatalf("%v", r.Msg)
	}
}

// After a recorded push, a service that cannot be used is a failure of the
// pull-request step (exit 1), not a refusal saying nothing was pushed.
func TestPushOpenPRRetryAuthFailure(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(f *fakeForge){
		"signed out": func(f *fakeForge) { f.readyErr = forge.Unavailable("gh is not signed in to github.com") },
		"no client":  func(f *fakeForge) { f.clientErr = forge.Unavailable("gh is not on PATH") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			if _, err := e.push(p, push.Request{Branch: "x"}); err != nil {
				t.Fatal(err)
			}
			f := e.fakeForge()
			set(f)
			_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
			prFailed(t, err, "gh is not")
			if strings.Contains(err.Error(), "nothing was pushed") || len(e.prEvents(t, p.id)) != 0 {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// What the service reports as opened is checked before it is recorded.
func TestPushOpenPRCreatedMismatch(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		mangle func(*forge.Pull)
		want   string
	}{
		"other branch": {func(p *forge.Pull) { p.Head = "y" }, "it is from y, not x"},
		"other base":   {func(p *forge.Pull) { p.Base = "develop" }, "it is into develop, not main"},
		"no number":    {func(p *forge.Pull) { p.Number = 0 }, "no number"},
		"no URL":       {func(p *forge.Pull) { p.URL = "" }, "no URL"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			f := e.fakeForge()
			f.head, f.mangle = p.head(t), c.mangle
			_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: "main", Body: body}})
			prFailed(t, err, c.want)
			if !strings.Contains(err.Error(), "not recorded") || len(e.prEvents(t, p.id)) != 0 {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// Several open pull requests from the branch at the pushed commit, into
// different bases: without --base none is chosen; with it, that one is.
func TestPushOpenPRAmbiguous(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p := e.pushRun(t, guardedWF)
	tip := p.head(t)
	f := e.fakeForge()
	f.open = []forge.Pull{{Number: 3, URL: "u3", Base: "main", Head: "x", HeadCommit: tip}, {Number: 4, URL: "u4", Base: "release", Head: "x", HeadCommit: tip}}
	_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
	prFailed(t, err, "name the one to record with --base")
	if !strings.Contains(err.Error(), "#3 into main, #4 into release") || len(e.prEvents(t, p.id)) != 0 || len(f.created) != 0 {
		t.Fatalf("err = %v", err)
	}
	res, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Base: "release", Body: body}})
	if err != nil || res.PR == nil || res.PR.Number != 4 || res.PR.Outcome != push.PROutcomeAlreadyOpen {
		t.Fatalf("%+v %v", res.PR, err)
	}
}

// A pull request found open is checked like one opened: a forge that lists
// one without a number or URL gets nothing recorded.
func TestPushOpenPRFoundMismatch(t *testing.T) {
	t.Parallel()
	for name, pl := range map[string]forge.Pull{
		"no number": {Number: 0, URL: "u", Base: "main", Head: "x"},
		"no URL":    {Number: 3, Base: "main", Head: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			p := e.pushRun(t, guardedWF)
			f := e.fakeForge()
			pl.HeadCommit = p.head(t)
			f.open = []forge.Pull{pl}
			_, err := e.push(p, push.Request{Branch: "x", PR: &push.PRRequest{Forge: f.name, Body: body}})
			prFailed(t, err, "it is not recorded")
			if len(e.prEvents(t, p.id)) != 0 || len(f.created) != 0 {
				t.Error("recorded or created")
			}
		})
	}
}
