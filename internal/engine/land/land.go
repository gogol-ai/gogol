// Package land brings a successful run's branch into the current branch of
// the operator's checkout (gogol land). By default by
// fast-forward, after committing the worktree's leftover changes in one
// land commit, so that the landed tree is the tree the run's evidence
// judged (or one the operator accepted, with a reason in the journal). With
// --squash or --merge as one squash or merge commit, a candidate built from
// git objects alone and landed only after a gate verified the run and
// re-ran its checks on the candidate's tree.
//
// It is a use case of the engine in a package of its own: it
// declares the ports it needs, the engine supplies them, and it does not
// import the engine.
package land

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// ErrRefused wraps every refusal of a landing: a precondition did not
// hold and nothing was changed (exit code 2).
var ErrRefused = errors.New("land refused")

// EnvFor names, in the environment of gogol land, what the landing is
// made for (a group's landing operation). The command passes it to the
// engine as Request.For.
const EnvFor = "GOGOL_LAND_FOR"

// Request is what the operator asked for.
type Request struct {
	RunID string
	// CheckoutDir is a directory in the operator's checkout (the current
	// directory).
	CheckoutDir string
	// AcceptChanges lands a tree that differs from the run's final anchor
	// (or a run without one); Reason is recorded with it, and with
	// AcceptUnverified.
	AcceptChanges bool
	Reason        string
	// Mode is LandModeFF ("" too), LandModeSquash or LandModeMerge.
	Mode string
	// For a squash or merge: the trusted workflow (--workflow), the gate,
	// and AcceptUnverified, which lands although candidate checks diverged,
	// were flaky or timed out.
	Workflow         string
	Gate             Gate
	AcceptUnverified bool
	// NoSandbox runs the gate's checks unconfined: not an
	// override, independent of AcceptUnverified.
	NoSandbox bool
	// ExpectHead is a journal head saved earlier (64 lowercase hex
	// digits): land refuses unless the run's verified chain holds it.
	ExpectHead string
	// Check stops the landing where it would start to change something:
	// the preconditions and, for a squash or merge, the gate run (and the
	// gate records its verification), but no leftover commit is made, no
	// branch, index or working file is changed, and no landing is recorded.
	Check bool
	// IntoBranch binds the landing to its target: land refuses unless the
	// checkout is on it. With IntoCommit (a full commit hash) it also
	// refuses unless HEAD is that commit or the run's landing is found
	// already made on the branch. The branch is only ever moved from the
	// branch and commit that were checked.
	IntoBranch string
	IntoCommit string
	// RequireTrees are directories outside the run that must hash to a
	// given tree after the gate and before anything is committed or moved.
	RequireTrees []RequiredTree
	// RequireSnapshots are dependency snapshots of a group (their roots)
	// that must be intact and of a given tree after the gate and before
	// anything is committed or moved. A snapshot is never hashed as a
	// working directory instead.
	RequireSnapshots []RequiredTree
	// For names what the landing is made for (a group's landing
	// operation, EnvFor); it is recorded with the move of the branch,
	// in the reflog action of the fast-forward.
	For string
}

// RequiredTree is one --require-tree DIR=HASH: Dir, an absolute path, must
// hash to Hash as a working directory is hashed for an evidence anchor.
type RequiredTree struct {
	Dir  string
	Hash string
}

// checkRequiredTrees refuses unless every required directory hashes to its
// tree and every required snapshot is intact and of its tree.
func (l *lander) checkRequiredTrees() error {
	for _, rs := range l.req.RequireSnapshots {
		if err := l.repo.VerifyDepSnapshot(rs.Dir, rs.Hash); err != nil {
			return refuse(KindRequiredSnapshot, "the snapshot %s is not intact or not of the tree %s: %v; nothing was landed or committed", rs.Dir, rs.Hash, err)
		}
	}
	for _, rt := range l.req.RequireTrees {
		snap, err := l.repo.Scan(l.ctx, rt.Dir, l.stateDir)
		if err != nil {
			return refuse(KindRequiredTree, "the required tree of %s cannot be hashed (%v), required %s; nothing was landed or committed", rt.Dir, err, rt.Hash)
		}
		if got := snap.Hash(); got != rt.Hash {
			return refuse(KindRequiredTree, "%s changed: its tree is %s, required %s; nothing was landed or committed", rt.Dir, got, rt.Hash)
		}
	}
	return nil
}

// checkHead refuses unless the run's journal chain is intact and holds
// head.
func checkHead(ctx context.Context, j Records, runID, head string) error {
	es, err := j.ChainEntries(ctx, runID)
	if err != nil {
		return fmt.Errorf("read the journal of run %s: %w", runID, err)
	}
	short := head
	if len(short) > 12 {
		short = short[:12]
	}
	r := journal.Verify(es)
	switch {
	case r.Break != nil:
		return refuse(KindJournalHead, "the journal of run %s is broken at %s, so saved head %s cannot be checked; nothing was changed", runID, r.Break, short)
	case r.Unchained():
		return refuse(KindJournalHead, "the journal of run %s is not chained (recorded before journal chaining), so saved head %s cannot be checked; nothing was changed", runID, short)
	}
	if _, found := r.Find(head); !found {
		return refuse(KindJournalHead, "saved head %s is not in the journal of run %s: the journal was rewritten or truncated after you saved it; nothing was changed", short, runID)
	}
	return nil
}

// Result is what a landing did or found.
type Result struct {
	RunID string
	// AlreadyLanded: the journal already records the landing; nothing was
	// checked or changed. NoLongerIn: its commit is no longer in the
	// branch it was landed into.
	AlreadyLanded bool
	NoLongerIn    bool
	// AlreadyContained: the branch tip was already in HEAD; the landing was
	// recorded without moving anything.
	AlreadyContained bool
	// Checked: the request was a check (Request.Check) and stopped
	// before changing anything; WouldCommit is the number of leftover paths
	// a landing would commit first, Tip the run's branch tip.
	Checked         bool
	WouldCommit     int
	Tip             string
	Branch          string // the operator's branch
	Checkout        string // top level of the operator's checkout
	HeadBefore      string
	Commit          string // the landed commit
	LandCommit      string // the land commit, if the landed commit is one
	LandCommitNew   bool   // made by this invocation
	LandPaths       int    // paths the land commit changed
	Commits         int    // commits the branch moved by, the land commit included
	TreeSHA256      string // the final anchor; "" without one
	CurrentTree     string // the tree as hashed now
	AcceptedChanges bool
	At              time.Time
	// Mode is how it was (or is recorded as) landed: LandModeFF,
	// LandModeSquash or LandModeMerge.
	Mode string
	// For a squash or merge: Source is the commit the candidate
	// merged (the branch tip, or the land commit made after the gate),
	// SourceSnapshot the snapshot the gate judged, if any; Candidate the
	// landed squash or merge commit, GatedCommit the commit the gate judged
	// when it differs (a merge whose second parent became the land
	// commit); GitTree their tree.
	Source             string
	SourceSnapshot     string
	Candidate          string
	GatedCommit        string
	GitTree            string
	Gate               *GateResult
	Overridden         bool
	AcceptedUnverified bool
}

// Config is what the engine gives a landing. Every field is required.
type Config struct {
	Store Records
	Repo  Repo
	// Tree checks and commits the run's worktree, as a push does.
	Tree     runtree.Tree
	StateDir string
	Clock    Clock
	// Ownership is called when the landing has taken the run's lock, and
	// with end just before it gives the lock up.
	Ownership func(ctx context.Context, runID string, end bool)
	// At is called at the landing's named stages ("after-check",
	// "before-commit", "before-fast-forward", ...), for tests.
	At func(stage string)
}

// Records is what a landing uses of the store: it reads the run's records
// and appends run events, and never changes a task's or the run's state.
type Records interface {
	runtree.Records
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	LastEvent(ctx context.Context, runID, typ string) (ev runmodel.EventRecord, ok bool, err error)
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
}

// Clock stamps the commits a landing makes and its record.
type Clock interface {
	Now() time.Time
}

// lander is one landing: Run runs its steps in
// order, and its fields carry what one step found or decided to the next.
type lander struct {
	store    Records
	repo     Repo
	tree     runtree.Tree
	stateDir string
	clock    Clock
	at       func(stage string)
	ctx      context.Context
	req      Request
	// mode is req.Mode, LandModeFF for "".
	mode string
	run  runmodel.RunRecord
	// co is the operator's checkout as checked; the branch is moved only
	// from co.Head. gitOK is nil when git is recent enough for a squash or
	// merge landing.
	co    *gitmodel.CheckoutInfo
	gitOK error
	// tip is the run's branch tip, dirty the worktree's uncommitted paths.
	tip   string
	dirty []string
	// found is a squash or merge commit of the run already in HEAD, of
	// kind foundKind; contained: the tip is already in HEAD.
	found, foundKind string
	contained        bool
	// anchor is the run's final anchor, nil without one.
	anchor *runmodel.AnchorRef
	// res is what the landing did or found, returned with every error.
	res Result
}

// Repo is what a landing reads and changes of the repository: the
// operator's checkout and the run's branch, the hashes of working trees,
// the candidate commit of a squash or merge, and the move of the
// operator's branch.
type Repo interface {
	ChangedPaths(ctx context.Context, gitDir, a, b string) ([]string, error)
	Checkout(ctx context.Context, dir string) (*gitmodel.CheckoutInfo, error)
	// Commit makes the land commit of a run's leftovers.
	Commit(ctx context.Context, root, branch string, msg gitmodel.CommitMessage, at time.Time) (sha string, made bool, err error)
	CommitTreeCandidate(ctx context.Context, top, tree string, parents []string, msg gitmodel.CommitMessage, at time.Time) (string, error)
	CommitterDate(ctx context.Context, dir, sha string) (time.Time, error)
	CommonDir(ctx context.Context, dir string) (string, error)
	CountCommits(ctx context.Context, dir, from, to string) (int, error)
	CurrentBranch(ctx context.Context, dir string) (string, error)
	Dirty(ctx context.Context, root string) ([]string, error)
	FastForward(ctx context.Context, top, branch, from, to, action string) error
	FindCandidate(ctx context.Context, top, base, head, run string) (sha, kind string, ok bool, err error)
	GitVersionAtLeast(ctx context.Context, major, minor int) error
	Head(ctx context.Context, root, branch string) (string, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	IsAncestor(ctx context.Context, root, sha, ref string) (bool, error)
	MergeTree(ctx context.Context, top, head, source string) (tree string, conflicts []string, err error)
	RevParse(ctx context.Context, dir, rev string) (string, error)
	SameRepository(ctx context.Context, a, b string) (bool, error)
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	VerifyDepSnapshot(root, want string) error
}

// Run lands a run. Every refusal (*Refusal,
// wrapping ErrRefused) comes before anything changes, but for dangling
// objects and a gate's run.verified event; a later error leaves at most
// the land commit on the run's branch, and says so.
func Run(ctx context.Context, c Config, req Request) (Result, error) {
	mode := req.Mode
	if mode == "" {
		mode = runmodel.LandModeFF
	}
	l := &lander{store: c.Store, repo: c.Repo, tree: c.Tree, stateDir: c.StateDir, clock: c.Clock, at: c.At, ctx: ctx, req: req, mode: mode, res: Result{RunID: req.RunID, Mode: mode}}
	switch {
	case mode != runmodel.LandModeFF && mode != runmodel.LandModeSquash && mode != runmodel.LandModeMerge:
		return l.res, fmt.Errorf("unknown landing mode %q", mode)
	case mode != runmodel.LandModeFF && req.AcceptChanges:
		return l.res, errors.New("--accept-changes cannot be combined with --squash or --merge")
	case mode == runmodel.LandModeFF && (req.AcceptUnverified || req.Workflow != "" || req.NoSandbox):
		return l.res, errors.New("--accept-unverified, --workflow and --no-sandbox need --squash or --merge")
	}
	release, err := rundir.Lock(c.StateDir, req.RunID)
	if errors.Is(err, rundir.ErrOwned) {
		return l.res, refuse(KindRunOwned, "run %s is being executed by another gogol process", req.RunID)
	}
	if err != nil {
		return l.res, err
	}
	defer release()
	if l.run, err = l.store.GetRun(ctx, req.RunID); err != nil {
		return l.res, err
	}
	c.Ownership(ctx, l.run.ID, false)
	defer c.Ownership(ctx, l.run.ID, true) // before the lock is released
	err = l.land()
	return l.res, err
}

// land runs the landing's steps, under the run's lock.
func (l *lander) land() error {
	if l.req.ExpectHead != "" {
		if err := checkHead(l.ctx, l.store, l.run.ID, l.req.ExpectHead); err != nil {
			return err
		}
	}
	if m := l.run.Replay; m != nil {
		// No agent produced its change: refused in every mode,
		// with no override, before anything is read from git or changed.
		return refuse(KindReplayed, "run %s was replayed from cassette %s: no agent produced its change; land the original run, or make the change in a real run",
			l.run.ID, m.Short())
	}
	if done, err := l.alreadyLanded(); done || err != nil {
		return err
	}
	if err := l.checkRun(); err != nil {
		return err
	}
	if err := l.checkCheckout(); err != nil {
		return err
	}
	if err := l.survey(); err != nil {
		return err
	}
	if err := l.checkInto(); err != nil {
		return err
	}
	// 7. The base rule.
	if l.found == "" && !l.contained {
		if err := l.checkBase(); err != nil {
			return err
		}
	}
	if err := l.checkTree(); err != nil {
		return err
	}
	switch {
	case l.found != "":
		return l.recordFound()
	case l.contained:
		return l.recordContained()
	case l.mode != runmodel.LandModeFF:
		return l.landGated()
	}
	return l.landFastForward()
}

// alreadyLanded is step 3: when the journal already records the landing,
// nothing is checked or changed, and done is true.
func (l *lander) alreadyLanded() (done bool, err error) {
	ctx, req, run, res := l.ctx, l.req, l.run, &l.res
	ev, ok, err := l.store.LastEvent(ctx, run.ID, runmodel.EventLanded)
	if err != nil || !ok {
		return false, err
	}
	var p runmodel.LandedPayload
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return true, fmt.Errorf("read the landing record: %w", err)
	}
	res.AlreadyLanded, res.Branch, res.Commit, res.HeadBefore, res.At = true, p.Branch, p.Commit, p.HeadBefore, ev.At
	res.Checkout, res.LandCommit, res.AlreadyContained = p.Checkout, p.LandCommit, p.AlreadyContained
	res.Mode, res.Source, res.Candidate = nonEmpty(p.Mode, runmodel.LandModeFF), p.Source, p.Candidate
	if in, err := l.repo.IsAncestor(ctx, req.CheckoutDir, p.Commit, "refs/heads/"+p.Branch); err == nil && !in {
		res.NoLongerIn = true
	}
	if req.IntoBranch != "" {
		if p.Branch != req.IntoBranch {
			return true, refuse(KindInto, "run %s is already landed into %s, not into %s; nothing was changed", run.ID, p.Branch, req.IntoBranch)
		}
		if cur, err := l.repo.CurrentBranch(ctx, req.CheckoutDir); err != nil || cur != req.IntoBranch {
			return true, refuse(KindInto, "the checkout in %s is on %s, not on %s; nothing was changed", req.CheckoutDir, nonEmpty(cur, "no branch"), req.IntoBranch)
		}
	}
	return true, nil
}

// checkRun is step 4: the run succeeded and its worktree is intact.
func (l *lander) checkRun() error {
	if kind, msg := runtree.StatusRefusal(l.run, "landed"); kind != "" {
		return refuse(kind, "%s", msg)
	}
	if kind, msg := runtree.NoWorktreeRefusal(l.run, "land"); kind != "" {
		return refuse(kind, "%s", msg)
	}
	if kind, msg := l.tree.WorktreeRefusal(l.ctx, l.run); kind != "" {
		return refuse(kind, "%s", msg)
	}
	return nil
}

// checkCheckout is step 5: the operator's checkout, of the run's
// repository, on the branch to land into and clean; and, for a squash or
// merge, a recent enough git and a gate.
func (l *lander) checkCheckout() error {
	ctx, req, wt := l.ctx, l.req, l.run.Worktree
	co, err := l.repo.Checkout(ctx, req.CheckoutDir)
	if err != nil {
		return refuse(KindCheckout, "%v; run gogol land in a checkout of the run's repository, on the branch to land into", err)
	}
	if same, err := l.repo.SameRepository(ctx, co.Top, wt.Root); err != nil || !same {
		repo := wt.Root
		if c, err := l.repo.CommonDir(ctx, wt.Root); err == nil {
			repo = filepath.Dir(c)
		}
		return refuse(KindCheckout, "%s is not a checkout of the run's repository; the run's worktree belongs to %s", co.Top, repo)
	}
	switch {
	case samePath(co.Top, wt.Root):
		return refuse(KindCheckout, "%s is the run's own worktree; run gogol land in the checkout whose branch it should land into", co.Top)
	case req.IntoBranch != "" && co.Branch != req.IntoBranch:
		return refuse(KindInto, "%s is on %s, not on %s (--into); nothing was changed", co.Top, nonEmpty(co.Branch, "a detached HEAD"), req.IntoBranch)
	case co.Branch == "":
		return refuse(KindCheckout, "HEAD of %s is detached; check out the branch to land into (git switch <branch>)", co.Top)
	case strings.HasPrefix(co.Branch, gitmodel.BranchPrefix):
		return refuse(KindCheckout, "%s has %s checked out, a run's branch; check out the branch to land into", co.Top, co.Branch)
	case co.InProgress != "":
		return refuse(KindCheckout, "a %s is in progress in %s; finish or abort it first", co.InProgress, co.Top)
	case len(co.Tracked) > 0:
		return refuse(KindCheckout, "tracked files of %s have uncommitted changes (%s); commit or stash them first",
			co.Top, gitmodel.List(co.Tracked, 10))
	case co.VerifySignatures:
		return refuse(KindSignaturesRequired, "merge.verifySignatures is set in %s, and gogol's commits are not signed; "+
			"merge %s by hand if you accept them", co.Top, wt.Branch)
	}
	l.co = co
	l.res.Branch, l.res.Checkout, l.res.HeadBefore = co.Branch, co.Top, co.Head
	l.gitOK = l.repo.GitVersionAtLeast(ctx, gitmodel.MinGitMajor, gitmodel.MinGitMinor)
	if l.mode != runmodel.LandModeFF {
		if errors.Is(l.gitOK, gitmodel.ErrGitTooOld) {
			return refuse(KindGitVersion, "%v; nothing was changed (landing by fast-forward works with any git)", l.gitOK)
		} else if l.gitOK != nil {
			return l.gitOK
		}
		if req.Gate == nil {
			return errors.New("no gate is configured to verify a squash or merge landing")
		}
	}
	return nil
}

// survey is step 6: the branch tip and the worktree's leftovers; a landing
// that moved the branch and died before its record.
func (l *lander) survey() error {
	ctx, wt := l.ctx, l.run.Worktree
	var err error
	if l.tip, err = l.repo.Head(ctx, wt.Root, wt.Branch); err != nil {
		return err
	}
	if l.dirty, err = l.repo.Dirty(ctx, wt.Root); err != nil {
		return err
	}
	if len(l.dirty) == 0 {
		if l.gitOK == nil {
			if l.found, l.foundKind, err = l.findLanded(); err != nil {
				return err
			}
		}
		if l.found == "" {
			if l.contained, err = l.repo.IsAncestor(ctx, l.co.Top, l.tip, l.co.Head); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkInto checks the target commit of --into: HEAD is it, or the landing
// is already made on the branch. From here the branch is moved only from
// co.Head.
func (l *lander) checkInto() error {
	co, req := l.co, l.req
	l.res.Tip = l.tip
	if req.IntoCommit != "" && co.Head != req.IntoCommit && l.found == "" && !l.contained {
		return refuse(KindInto, "%s is at %s, not at %s (--into), and the landing of run %s is not in it; nothing was changed",
			co.Branch, co.Head, req.IntoCommit, l.run.ID)
	}
	return nil
}

// checkTree is step 8: the tree against the final anchor.
func (l *lander) checkTree() error {
	cmp, err := l.tree.Compare(l.ctx, l.store, l.run, l.dirty)
	if err != nil {
		return err
	}
	l.anchor = cmp.Anchor
	l.res.CurrentTree = cmp.Tree.Hash()
	if cmp.Anchor != nil {
		l.res.TreeSHA256 = cmp.Anchor.Tree
	}
	if cmp.Changed && !l.req.AcceptChanges {
		return l.treeRefusal(cmp)
	}
	l.res.AcceptedChanges = l.req.AcceptChanges && cmp.Changed
	return nil
}

// recordFound records a squash or merge commit of the run found in HEAD as
// already contained, with no gate.
func (l *lander) recordFound() error {
	ctx, req, co, res, found, tip := l.ctx, l.req, l.co, &l.res, l.found, l.tip
	res.AlreadyContained, res.Mode, res.Commit, res.Candidate, res.Source = true, l.foundKind, found, found, tip
	res.AcceptedUnverified = req.AcceptUnverified
	l.noteLandCommit()
	res.Gate = l.lastGate(found)
	res.Overridden = res.Gate != nil && !res.Gate.Passed
	// Found under --into BRANCH@COMMIT with the branch past COMMIT: the
	// landing started from COMMIT when that is the found commit's first
	// parent, and is recorded so.
	if req.IntoCommit != "" && co.Head != req.IntoCommit {
		if p1, err := l.repo.RevParse(ctx, co.Top, found+"^1"); err == nil && p1 == req.IntoCommit {
			res.HeadBefore = req.IntoCommit
		}
	}
	if req.Check {
		res.Checked = true
		return nil
	}
	return l.recordLanding()
}

// recordContained records a tip already in HEAD: moved by hand, or by an
// earlier land that died before its record.
func (l *lander) recordContained() error {
	ctx, req, co, res, tip := l.ctx, l.req, l.co, &l.res, l.tip
	res.AlreadyContained, res.Commit, res.Mode = true, tip, runmodel.LandModeFF
	// Under --into BRANCH@COMMIT with the branch past COMMIT: a
	// fast-forward from COMMIT gives this branch when COMMIT is in the
	// run's tip, and the landing is recorded as started there.
	if req.IntoCommit != "" && co.Head != req.IntoCommit {
		if in, err := l.repo.IsAncestor(ctx, co.Top, req.IntoCommit, tip); err == nil && in {
			res.HeadBefore = req.IntoCommit
		}
	}
	l.noteLandCommit()
	if req.Check {
		res.Checked = true
		return nil
	}
	return l.recordLanding()
}

// landFastForward is steps 9 to 12 of a fast-forward landing: the
// overwrite and required-tree checks, the land commit of the worktree's
// leftovers, the fast-forward and the record.
func (l *lander) landFastForward() error {
	ctx, run, co, res, tip, dirty := l.ctx, l.run, l.co, &l.res, l.tip, l.dirty
	wt := run.Worktree

	// 9. Untracked files of the operator's that the fast-forward would
	// overwrite.
	if err := l.checkOverwrite(tip, dirty); err != nil {
		return err
	}

	// Trees required outside the run, before anything is committed or
	// moved; a check stops here.
	if err := l.checkRequiredTrees(); err != nil {
		return err
	}
	if l.req.Check {
		res.Checked, res.WouldCommit = true, len(dirty)
		if n, err := l.repo.CountCommits(ctx, co.Top, co.Head, tip); err == nil {
			res.Commits = n
		}
		return nil
	}
	l.at("after-check")

	// 10. The land commit.
	l.at("before-commit")
	newTip := tip
	if len(dirty) > 0 {
		msg := gitmodel.LandMessage{Run: run.ID}
		if l.anchor != nil {
			msg.TreeSHA256 = l.anchor.Tree
		}
		if res.AcceptedChanges {
			msg.AcceptedTree = res.CurrentTree
		}
		sha, made, err := l.repo.Commit(ctx, wt.Root, wt.Branch, msg, l.clock.Now())
		if err != nil {
			return fmt.Errorf("the land commit could not be made; nothing was landed: %w", err)
		}
		newTip = sha
		if made {
			res.LandCommit, res.LandCommitNew = sha, true
			if paths, err := l.repo.ChangedPaths(ctx, co.CommonDir, tip, sha); err == nil {
				res.LandPaths = len(paths)
			}
		}
		left, err := l.repo.Dirty(ctx, wt.Root)
		if err != nil {
			return err
		}
		again, err := l.repo.Scan(ctx, run.WorkDir, l.stateDir)
		if err != nil {
			return fmt.Errorf("hash the worktree after the land commit: %w", err)
		}
		if len(left) > 0 || again.Hash() != res.CurrentTree {
			return fmt.Errorf("the worktree changed while landing (%s); the land commit %s stays on %s and %s was not moved: check the worktree, then run gogol land %s again",
				gitmodel.List(left, 10), shortSHA(sha), wt.Branch, co.Branch, run.ID)
		}
	} else {
		// Made by an earlier land that died before the fast-forward.
		l.noteLandCommit()
	}

	// 11. The operator's branch, unchanged since it was checked, then the
	// fast-forward.
	if err := l.fastForward(newTip); err != nil {
		return err
	}

	// 12. The record.
	l.at("before-record")
	err := l.recordLanding()
	l.at("after-record")
	return err
}

// noteLandCommit records the branch tip as the run's land commit when it is
// one.
func (l *lander) noteLandCommit() {
	if tr, err := l.repo.HeadTrailers(l.ctx, l.run.Worktree.Root, l.tip); err == nil && gitmodel.IsLandCommit(tr, l.run.ID) {
		l.res.LandCommit = l.tip
	}
}

// checkoutChanged reports whether the operator's checkout, read again as
// now, is not as it was when it was checked.
func (l *lander) checkoutChanged(now *gitmodel.CheckoutInfo) bool {
	return now.Branch != l.co.Branch || now.Head != l.co.Head || len(now.Tracked) > 0 || now.InProgress != ""
}

// fastForward re-reads the operator's checkout, which must be unchanged
// since it was checked, and fast-forwards its branch to newTip. An error
// names the land commit left, if any.
func (l *lander) fastForward(newTip string) error {
	ctx, run, co, res := l.ctx, l.run, l.co, &l.res
	l.at("before-fast-forward")
	left := func() string {
		if res.LandCommit != "" {
			return fmt.Sprintf("the land commit %s is on %s; ", shortSHA(res.LandCommit), run.Worktree.Branch)
		}
		return ""
	}
	again, err := l.repo.Checkout(ctx, co.Top)
	if err != nil {
		return fmt.Errorf("%sre-read %s: %w", left(), co.Top, err)
	}
	if l.checkoutChanged(again) {
		return fmt.Errorf("%s%s changed while landing (now %s at %s%s); it was not moved by gogol: run gogol land %s again",
			left(), co.Top, nonEmpty(again.Branch, "detached HEAD"), shortSHA(again.Head), dirtyNote(again.Tracked), run.ID)
	}
	if err := l.repo.FastForward(ctx, co.Top, co.Branch, co.Head, newTip, gitmodel.LandAction(run.ID, l.req.For)); err != nil {
		return fmt.Errorf("%sthe fast-forward of %s failed: %v; check git status in %s, then run gogol land %s again",
			left(), co.Branch, err, co.Top, run.ID)
	}
	res.Commit = newTip
	if n, err := l.repo.CountCommits(ctx, co.Top, co.Head, newTip); err == nil {
		res.Commits = n
	}
	return nil
}

// modeFlag is the flag of a landing mode, for messages.
func modeFlag(mode string) string {
	if mode == runmodel.LandModeFF {
		return ""
	}
	return " --" + mode
}

// checkBase refuses unless the run's base commit is HEAD or an ancestor of
// it and, for a fast-forward, HEAD is the tip or an ancestor of it.
func (l *lander) checkBase() error {
	ctx, run, co, tip, mode := l.ctx, l.run, l.co, l.tip, l.mode
	wt := run.Worktree
	baseIn, err := l.repo.IsAncestor(ctx, co.Top, wt.BaseCommit, co.Head)
	if err != nil {
		return err
	}
	headIn := true
	if mode == runmodel.LandModeFF {
		if headIn, err = l.repo.IsAncestor(ctx, co.Top, co.Head, tip); err != nil {
			return err
		}
	}
	if baseIn && headIn {
		return nil
	}
	var b strings.Builder
	if !baseIn {
		if in, err := l.repo.IsAncestor(ctx, co.Top, co.Head, wt.BaseCommit); err == nil && in {
			fmt.Fprintf(&b, "%s at %s is behind the run's base commit %s: landing would also bring in commits the run did not make\n",
				co.Branch, shortSHA(co.Head), shortSHA(wt.BaseCommit))
		} else {
			fmt.Fprintf(&b, "%s at %s does not contain the run's base commit %s: landing would also bring in commits the run did not make\n",
				co.Branch, shortSHA(co.Head), shortSHA(wt.BaseCommit))
		}
		if mode == runmodel.LandModeFF {
			fmt.Fprintf(&b, "To merge by hand (the result is not verified by gogol): git merge %s", wt.Branch)
		} else {
			fmt.Fprintf(&b, "Check out a branch that contains %s, or merge by hand (the result is not verified by gogol): git merge %s",
				shortSHA(wt.BaseCommit), wt.Branch)
		}
		return refuse(KindBaseMoved, "%s", b.String())
	}
	fmt.Fprintf(&b, "the base moved: %s is at %s, the run started from %s, and its branch %s is at %s\n",
		co.Branch, shortSHA(co.Head), shortSHA(wt.BaseCommit), wt.Branch, shortSHA(tip))
	if in, err := l.repo.IsAncestor(ctx, co.Top, wt.BaseCommit, tip); err == nil && !in {
		fmt.Fprintf(&b, "  the run's branch no longer contains its base commit\n")
	}
	fmt.Fprintf(&b, "By default gogol lands by fast-forward only, so that what you get is the tree that was verified.\n")
	fmt.Fprintf(&b, "Gated ways, which verify the run and re-run its checks on the merged tree first:\n")
	fmt.Fprintf(&b, "  gogol land %s --squash   (one commit)\n  gogol land %s --merge    (a merge commit)\n", run.ID, run.ID)
	fmt.Fprintf(&b, "To merge by hand (the result is not verified by gogol): git merge %s\n", wt.Branch)
	fmt.Fprintf(&b, "(gogol worktree remove %s still recognises a squash merge by content)", run.ID)
	return refuse(KindBaseMoved, "%s", b.String())
}

// checkOverwrite refuses when an untracked file of the operator's checkout
// is at (or under, or above) a path the fast-forward to commit to would
// write, or one of extra (leftovers a land commit will add).
func (l *lander) checkOverwrite(to string, extra []string) error {
	ctx, co := l.ctx, l.co
	if len(co.Untracked) == 0 {
		return nil
	}
	incoming := map[string]bool{}
	paths, err := l.repo.ChangedPaths(ctx, co.CommonDir, co.Head, to)
	if err != nil {
		return err
	}
	for _, p := range append(paths, extra...) {
		incoming[strings.TrimSuffix(p, "/")] = true
	}
	var hit []string
	for _, u := range co.Untracked {
		for p := u; p != "." && p != "/" && p != ""; p = filepath.ToSlash(filepath.Dir(p)) {
			if incoming[p] {
				hit = append(hit, u)
				break
			}
		}
	}
	for p := range incoming {
		for _, u := range co.Untracked {
			if strings.HasPrefix(p, u+"/") || (strings.HasSuffix(u, "/") && strings.HasPrefix(p, u)) {
				hit = append(hit, u)
			}
		}
	}
	if len(hit) == 0 {
		return nil
	}
	return refuse(KindWouldOverwrite, "untracked files of %s are where the landing writes (%s); move them away first",
		co.Top, gitmodel.List(hit, 10))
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

func dirtyNote(tracked []string) string {
	if len(tracked) == 0 {
		return ""
	}
	return ", with uncommitted changes to " + gitmodel.List(tracked, 5)
}

// samePath reports whether a and b name the same directory.
func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}
