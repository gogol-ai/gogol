// Package push publishes the branch of a succeeded run in a worktree to a
// remote the operator names (gogol push), after the run verified,
// by creating one branch there. The commit sent is the commit the
// verification judged (or the land commit of the leftovers it judged);
// nothing is forced, updated or deleted, and no local ref changes. With
// --open-pr it then opens one pull request from the pushed branch, or finds
// the one already open, and records it; it never changes a pull
// request.
//
// It is a use case of the engine in a package of its own: it
// declares the ports it needs, the engine supplies them, and it does not
// import the engine.
package push

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Outcomes of a push, as recorded.
const (
	OutcomeCreated       = gitmodel.PushCreated
	OutcomeAlreadyRemote = gitmodel.PushAlreadyRemote
)

// Request is what the operator asked for.
type Request struct {
	RunID string
	// CheckoutDir is a directory in a checkout of the run's repository (the
	// current directory).
	CheckoutDir string
	Remote      string // --remote, required
	Branch      string // --branch; "" for gogol/<run-id>
	Workflow    string
	ExpectHead  string
	NoSandbox   bool
	Verifier    Verifier
	// Announce, if set, is called once the destination is resolved and the
	// commit to send is known, before anything is sent.
	Announce func(dest gitmodel.Destination, branch, commit string)
	// PR, if set, opens a pull request once the push is recorded.
	PR *PRRequest
}

// Result is what a push did or found.
type Result struct {
	RunID       string
	Remote      string
	Branch      string
	Destination gitmodel.Destination
	// AlreadyPushed: the journal already records this push; nothing was
	// checked, verified or sent. Pushed is that record.
	AlreadyPushed bool
	Pushed        *runmodel.Pushed
	// Commit is the pushed commit; Outcome OutcomeCreated or
	// OutcomeAlreadyRemote.
	Commit        string
	Outcome       string
	LandCommit    string
	LandCommitNew bool
	// Anchor is the run's final anchor.
	Anchor *runmodel.AnchorRef
	// Verdict is the verification's, when one ran.
	Verdict *Verdict
	At      time.Time
	// PR is the pull request recorded with --open-pr; PRRecorded: it was
	// recorded by an earlier invocation and the service was not contacted.
	PR         *runmodel.PullRequest
	PRRecorded bool
}

// Config is what the engine gives a push. Every field is required.
type Config struct {
	Store  Records
	Repo   Repo
	Forges Forges
	// Tree checks and commits the run's worktree, as a landing does.
	Tree     runtree.Tree
	StateDir string
	Clock    Clock
	// Ownership is called when the push has taken the run's lock, and with
	// end just before it gives the lock up.
	Ownership func(ctx context.Context, runID string, end bool)
	// At is called at the push's named stages ("before-verify",
	// "after-verify", "before-transfer", "before-record", "before-pr"),
	// for tests.
	At func(stage string)
}

// Records is what a push uses of the store: it reads the run's records and
// appends run events, and never changes a task's or the run's state.
type Records interface {
	runtree.Records
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
}

// Clock stamps the land commit a push makes and its records.
type Clock interface {
	Now() time.Time
}

// Forges are the hosting services a push can open a pull request on: the one
// --forge names, or the one chosen for the push URL's
// host.
type Forges interface {
	// Lookup is the service named name.
	Lookup(name string) (forge.Forge, bool)
	// ForHost is the service chosen for host without --forge.
	ForHost(host string) (forge.Forge, bool)
	// Names are the services' names, sorted, for a refusal's message.
	Names() []string
}

// Run pushes a run. Every refusal (*Refusal, wrapping
// ErrRefused) comes before anything is committed or sent, but for the
// verification's run.verified event and dangling objects; a later error
// leaves at most the land commit on the run's branch, and says so.
func Run(ctx context.Context, c Config, req Request) (Result, error) {
	p := &pusher{store: c.Store, git: c.Repo, forges: c.Forges, tree: c.Tree, clock: c.Clock, at: c.At, ctx: ctx, req: req, res: Result{RunID: req.RunID, Remote: req.Remote, Branch: req.Branch}}
	if req.Remote == "" {
		return p.res, errors.New("--remote is required")
	}
	if p.res.Branch == "" {
		p.res.Branch = gitmodel.Branch(req.RunID)
	}
	release, err := rundir.Lock(c.StateDir, req.RunID)
	if errors.Is(err, rundir.ErrOwned) {
		return p.res, refuse(KindRunOwned, "run %s is being executed by another gogol process; nothing was pushed", req.RunID)
	}
	if err != nil {
		return p.res, err
	}
	defer release()
	run, err := p.store.GetRun(ctx, req.RunID)
	if err != nil {
		return p.res, err
	}
	p.run = run
	c.Ownership(ctx, run.ID, false)
	defer c.Ownership(ctx, run.ID, true) // before the lock is released

	err = p.push()
	return p.res, err
}

// Repo is what a push reads of the repository and does to the remote:
// it makes no commit and moves no local branch itself.
type Repo interface {
	PushDestination(ctx context.Context, dir, remote string) (gitmodel.Destination, error)
	LsRemoteHead(ctx context.Context, dir string, d gitmodel.Destination, branch string) (sha string, exists bool, err error)
	// PushCreate pushes sha to a new branch of d.
	PushCreate(ctx context.Context, dir string, d gitmodel.Destination, sha, branch string) (string, error)
	CommonDir(ctx context.Context, dir string) (string, error)
	Contains(ctx context.Context, dir, sha string) bool
	Dirty(ctx context.Context, root string) ([]string, error)
	Head(ctx context.Context, root, branch string) (string, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	PushGitVersion(ctx context.Context) error
	RevParse(ctx context.Context, dir, rev string) (string, error)
	SameRepository(ctx context.Context, a, b string) (bool, error)
	TopLevel(ctx context.Context, dir string) (string, error)
	ValidBranch(ctx context.Context, dir, name string) error
}

// pusher is one push, under the run's lock: Run builds it and push runs
// its numbered steps in order. Its fields carry what one step
// found or decided to the next.
type pusher struct {
	store  Records
	git    Repo
	forges Forges
	tree   runtree.Tree
	clock  Clock
	at     func(stage string)
	ctx    context.Context
	req    Request
	// res is what the push did or found, returned whatever the outcome.
	res Result
	run runmodel.RunRecord

	// top is the top level of the operator's checkout, dest the remote
	// resolved to its one push URL.
	top  string
	dest gitmodel.Destination
	// fg and repo are the hosting service and repository with --open-pr.
	fg   forge.Forge
	repo forge.Repo

	// tip is the run's branch tip and dirty its worktree's uncommitted
	// paths, read before the verification.
	tip   string
	dirty []string
	// anchor is the run's final anchor and cur the worktree's tree.
	anchor *runmodel.AnchorRef
	cur    *snapshot.Snapshot

	// src is the commit the verification judged, of kind runmodel.VerifySourceBranch
	// or runmodel.VerifySourceSnapshot, and verdict what it found.
	src, kind string
	verdict   Verdict
	// verifiedTip is the branch tip the verification judged on; toPush the
	// commit sent.
	verifiedTip, toPush string
}

// push runs the steps after the lock and the run are taken.
func (p *pusher) push() error {
	// 2. The journal, before any record of the run is used.
	if err := checkJournal(p.ctx, p.store, p.run.ID, p.req.ExpectHead); err != nil {
		return err
	}
	if err := p.resolve(); err != nil {
		return err
	}
	if done, err := p.alreadyPushed(); done || err != nil {
		return err
	}
	for _, step := range []func() error{
		p.checkForge, p.checkRun, p.checkTree, p.checkRemote, p.verify, p.bind, p.checkRemoteAgain, p.landCommit, p.transfer,
	} {
		if err := step(); err != nil {
			return err
		}
	}
	if err := p.record(); err != nil || p.req.PR == nil {
		return err
	}
	return p.pullRequest()
}

// checkJournal refuses unless the run's journal chain is intact and
// chained and, with head, holds head.
func checkJournal(ctx context.Context, j Records, runID, head string) error {
	es, err := j.ChainEntries(ctx, runID)
	if err != nil {
		return fmt.Errorf("read the journal of run %s: %w", runID, err)
	}
	r := journal.Verify(es)
	switch {
	case r.Break != nil:
		return refuse(KindJournal, "the journal of run %s is broken at %s: its chain does not verify, so no record of the run is trusted; nothing was pushed (gogol journal %s shows the break)",
			runID, r.Break, runID)
	case r.Unchained():
		return refuse(KindJournal, "the journal of run %s is not chained (recorded before journal chaining), so its records cannot be trusted for a push; nothing was pushed",
			runID)
	}
	if head != "" {
		if _, found := r.Find(head); !found {
			return refuse(KindJournalHead, "saved head %s is not in the journal of run %s: the journal was rewritten or truncated after you saved it; nothing was pushed",
				shortSHA(head), runID)
		}
	}
	return nil
}

// resolve checks the repository and resolves the destination (step 3) and
// checks --base like --branch (3a); the service waits until step 4 has
// looked for a recorded pull request.
func (p *pusher) resolve() error {
	ctx, run, req := p.ctx, p.run, p.req
	if kind, msg := runtree.NoWorktreeRefusal(run, "push"); kind != "" {
		return refuse(kind, "%s", msg)
	}
	top, err := p.repository()
	if err != nil {
		return err
	}
	p.top = top
	if err := p.git.PushGitVersion(ctx); errors.Is(err, gitmodel.ErrGitTooOld) {
		return refuse(KindGitVersion, "%v; nothing was pushed", err)
	} else if err != nil {
		return err
	}
	dest, err := p.git.PushDestination(ctx, top, req.Remote)
	var de *gitmodel.DestinationError
	if errors.As(err, &de) {
		return refuse(de.Kind, "%s; nothing was pushed", de.Msg)
	} else if err != nil {
		return err
	}
	p.dest = dest
	p.res.Destination = dest
	if err := p.git.ValidBranch(ctx, top, p.res.Branch); err != nil {
		return refuse(KindBranchInvalid, "--branch: %v; nothing was pushed", err)
	}
	if req.PR != nil && req.PR.Base != "" {
		if err := p.git.ValidBranch(ctx, top, req.PR.Base); err != nil {
			return refuse(KindBranchInvalid, "--base: %v; nothing was pushed", err)
		}
	}
	return nil
}

// repository is the top level of the operator's checkout, which must
// belong to the run's repository.
func (p *pusher) repository() (string, error) {
	ctx, dir := p.ctx, p.req.CheckoutDir
	wt := p.run.Worktree
	top, err := p.git.TopLevel(ctx, dir)
	if err != nil {
		return "", refuse(KindRepository, "%s is not in a git checkout; run gogol push in a checkout of the run's repository", dir)
	}
	repo := wt.Root
	if c, err := p.git.CommonDir(ctx, wt.Root); err == nil {
		repo = strings.TrimSuffix(c, "/.git")
	}
	if _, err := os.Stat(wt.Root); err == nil {
		if same, err := p.git.SameRepository(ctx, top, wt.Root); err == nil && same {
			return top, nil
		}
	} else if p.git.Contains(ctx, top, wt.BaseCommit) {
		// The worktree was removed: the base commit stands for the repository.
		return top, nil
	}
	return "", refuse(KindRepository, "%s is not a checkout of the run's repository; the run's worktree belongs to %s; nothing was pushed", top, repo)
}

// remoteHead reads the branch at the destination.
func (p *pusher) remoteHead(ctx context.Context) (string, bool, error) {
	return p.git.LsRemoteHead(ctx, p.top, p.dest, p.res.Branch)
}

// alreadyPushed ends the push when the journal records it (step 4): no
// network, no verification, no worktree needed; with --open-pr it opens or
// reports the pull request. done: nothing else is to be done.
func (p *pusher) alreadyPushed() (done bool, err error) {
	pushed, ok, err := p.lastPush()
	if err != nil {
		return true, err
	}
	if !ok {
		return false, nil
	}
	res := &p.res
	res.AlreadyPushed, res.Pushed = true, &pushed
	res.Commit, res.Outcome, res.LandCommit, res.At = pushed.Commit, pushed.Outcome, pushed.LandCommit, pushed.At
	if p.req.PR == nil {
		return true, nil
	}
	// A recorded pull request needs no hosting service at all.
	if pr, ok, err := p.lastPR(); err != nil {
		return true, err
	} else if ok {
		res.PR, res.PRRecorded = &pr, true
		return true, nil
	}
	// The branch is published: the service's problems are failures of
	// the pull-request step (exit 1), not refusals.
	var prob *forgeProblem
	if p.fg, p.repo, prob = p.prepareForge(); prob != nil {
		return true, prFailure("%s", prob.msg)
	}
	return true, p.openPR(pushed)
}

// checkForge checks the service, its client, its sign-in and the
// repository with --open-pr, before anything is verified or sent (step 4a).
func (p *pusher) checkForge() error {
	if p.req.PR == nil {
		return nil
	}
	var prob *forgeProblem
	if p.fg, p.repo, prob = p.prepareForge(); prob != nil {
		return refuse(prob.kind, "%s; nothing was pushed", prob.msg)
	}
	return nil
}

// checkRun checks the run and its worktree (step 5) and reads the branch
// tip and the uncommitted paths.
func (p *pusher) checkRun() error {
	ctx, run := p.ctx, p.run
	if m := run.Replay; m != nil {
		return refuse(KindReplayed, "run %s was replayed from cassette %s: no agent produced its change; push the original run, or make the change in a real run",
			run.ID, m.Short())
	}
	if kind, msg := runtree.StatusRefusal(run, "pushed"); kind != "" {
		return refuse(kind, "%s", msg)
	}
	if kind, msg := p.tree.WorktreeRefusal(ctx, run); kind != "" {
		return refuse(kind, "%s", msg)
	}
	wt := run.Worktree
	tip, err := p.git.Head(ctx, wt.Root, wt.Branch)
	if err != nil {
		return err
	}
	p.tip = tip
	dirty, err := p.git.Dirty(ctx, wt.Root)
	if err != nil {
		return err
	}
	p.dirty = dirty
	return nil
}

// checkTree compares the tree with the final anchor; no --accept-changes
// (step 6).
func (p *pusher) checkTree() error {
	cmp, err := p.tree.Compare(p.ctx, p.store, p.run, p.dirty)
	if err != nil {
		return err
	}
	p.anchor, p.cur = cmp.Anchor, cmp.Tree
	p.res.Anchor = cmp.Anchor
	if cmp.Changed {
		return p.treeRefusal(cmp)
	}
	return nil
}

// checkRemote reads the remote a first time, only to spare a verification
// that could not end in a push (step 7).
func (p *pusher) checkRemote() error {
	if sha, ok, err := p.git.LsRemoteHead(p.ctx, p.top, p.dest, p.res.Branch); err != nil {
		return fmt.Errorf("read %s at %s: %w; nothing was pushed", p.res.Branch, p.dest.Display, err)
	} else if ok && (len(p.dirty) > 0 || sha != p.tip) {
		return p.remoteBranchRefusal(sha, p.tip, len(p.dirty) > 0)
	}
	return nil
}

// checkRemoteAgain reads the remote again: the verification may have taken
// minutes (step 10).
func (p *pusher) checkRemoteAgain() error {
	if sha, ok, err := p.git.LsRemoteHead(p.ctx, p.top, p.dest, p.res.Branch); err != nil {
		return fmt.Errorf("read %s at %s: %w; nothing was pushed", p.res.Branch, p.dest.Display, err)
	} else if ok {
		if p.kind == runmodel.VerifySourceSnapshot || sha != p.toPush {
			return p.remoteBranchRefusal(sha, p.toPush, p.kind == runmodel.VerifySourceSnapshot)
		}
		p.res.Outcome = OutcomeAlreadyRemote
	}
	return nil
}

// landCommit makes the land commit of the leftovers, bound to the verified
// tip and the verified snapshot's tree (step 11), and announces the commit
// to send.
func (p *pusher) landCommit() error {
	ctx, run, res := p.ctx, p.run, &p.res
	wt := run.Worktree
	if p.kind == runmodel.VerifySourceSnapshot {
		again := pushAgain(p.req)
		lc, err := p.tree.CommitLeftovers(ctx, run, runtree.Words{Doing: "pushing", Undone: "sent", NotMoved: "nothing was sent", Again: again},
			wt.Root, runtree.Verified{Tip: p.verifiedTip, Source: p.src, Tree: p.cur.Hash(), AnchorTree: anchorTree(p.anchor)})
		if lc.SHA != "" {
			res.LandCommit, res.LandCommitNew = lc.SHA, lc.Made
		}
		if err != nil {
			return err
		}
		if parent, err := p.git.RevParse(ctx, wt.Root, lc.SHA+"^1"); err != nil || parent != p.verifiedTip {
			return fmt.Errorf("the worktree changed while pushing (the land commit's parent %s is not the verified branch tip %s); the land commit %s stays on %s and nothing was sent: check the worktree, then run %s again",
				shortSHA(parent), shortSHA(p.verifiedTip), shortSHA(lc.SHA), wt.Branch, again)
		}
		p.toPush = lc.SHA
	} else if tr, err := p.git.HeadTrailers(ctx, wt.Root, p.toPush); err == nil && gitmodel.IsLandCommit(tr, run.ID) {
		// Made by an earlier push or land.
		res.LandCommit = p.toPush
	}
	res.Commit = p.toPush
	if p.req.Announce != nil {
		p.req.Announce(p.dest, res.Branch, p.toPush)
	}
	return nil
}

// transfer sends the commit, unless step 10 found the branch there (step
// 12).
func (p *pusher) transfer() error {
	res := &p.res
	if res.Outcome != "" {
		return nil
	}
	p.at("before-transfer")
	out, err := p.git.PushCreate(p.ctx, p.top, p.dest, p.toPush, res.Branch)
	if err != nil {
		left := ""
		if res.LandCommit != "" {
			left = fmt.Sprintf("the land commit %s stays on %s; ", shortSHA(res.LandCommit), p.run.Worktree.Branch)
		}
		return fmt.Errorf("%v\n%snothing was recorded: run %s again", err, left, pushAgain(p.req))
	}
	res.Outcome = out
	return nil
}

// pullRequest reads the push's record back and opens the pull request
// (step 14).
func (p *pusher) pullRequest() error {
	pushed, ok, err := p.lastPush()
	if err != nil || !ok {
		return prFailure("the push is recorded, but its record cannot be read back: %v", err)
	}
	p.res.Pushed = &pushed
	p.at("before-pr")
	return p.openPR(pushed)
}

func anchorTree(a *runmodel.AnchorRef) string {
	if a == nil {
		return ""
	}
	return a.Tree
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}
