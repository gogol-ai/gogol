//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// landHint is the line naming gogol land for a succeeded run in a
// worktree that was not landed yet; "" otherwise.
func landHint(ctx context.Context, s landStore, run runmodel.RunRecord) string {
	if run.Status != runmodel.RunSucceeded || run.Worktree == nil || run.Replay != nil {
		return ""
	}
	if _, err := os.Stat(run.Worktree.Root); err != nil {
		return ""
	}
	if _, landed, err := s.LastEvent(ctx, run.ID, runmodel.EventLanded); err != nil || landed {
		return ""
	}
	return "land with: gogol land " + run.ID
}

// landStore reads a run's landing record.
type landStore interface {
	LastEvent(context.Context, string, string) (runmodel.EventRecord, bool, error)
}

// landUsage is the usage line of gogol land.
const landUsage = "land <run-id> [--expect-head HASH] [--accept-changes --reason TEXT | --squash|--merge [--workflow FILE] [--accept-unverified --reason TEXT] [--no-sandbox]] [--check] [--into BRANCH[@COMMIT]] [--require-tree DIR=HASH]... [--require-snapshot DIR=HASH]..."

// landFlags are the flags of gogol land as given, before validation.
type landFlags struct {
	accept, squash, merge, acceptUnverified, noSandbox, check bool
	reason, workflow, expectHead, into                        string
	requireTrees, requireSnaps                                stringList
}

// land lands a succeeded run's branch into the current branch of the
// operator's checkout: by fast-forward, or with --squash or
// --merge as one commit after a gate.
func (e *env) land(ctx context.Context, args []string) int {
	c := e.newCommand("land", false)
	f := defineLandFlags(c.fs)
	pos, code, ok := e.args(c, args, 1, landUsage)
	if !ok {
		return code
	}
	req, msg := f.request()
	if msg != "" {
		return e.landUsageErr(msg)
	}
	wd, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	if msg := f.resolveIn(&req, wd); msg != "" {
		return e.landUsageErr(msg)
	}
	req.RunID = pos[0]
	return e.landRun(ctx, *c.stateDir, req)
}

// defineLandFlags declares the flags of gogol land on fs.
func defineLandFlags(fs *flag.FlagSet) *landFlags {
	f := &landFlags{}
	fs.BoolVar(&f.accept, "accept-changes", false, "land by fast-forward although the tree changed since the run's evidence (or has no anchor); needs --reason")
	fs.StringVar(&f.reason, "reason", "", "why the changes or the unverified candidate are accepted: recorded in the journal")
	fs.BoolVar(&f.squash, "squash", false, "land as one new commit on your branch, after verifying the run and re-running its checks on the merged tree")
	fs.BoolVar(&f.merge, "merge", false, "land as a merge commit, after verifying the run and re-running its checks on the merged tree")
	fs.StringVar(&f.workflow, "workflow", "", "with --squash or --merge: the trusted workflow file (default: the run's workflow file in its base commit)")
	fs.BoolVar(&f.acceptUnverified, "accept-unverified", false, "with --squash or --merge: land although candidate checks diverged, were flaky or timed out; needs --reason")
	fs.BoolVar(&f.noSandbox, "no-sandbox", false, "with --squash or --merge: run the gate's checks unconfined with your privileges; recorded, not an override")
	fs.StringVar(&f.expectHead, "expect-head", "", "a journal head saved earlier (64 hex digits): land only if the run's verified journal holds it")
	fs.BoolVar(&f.check, "check", false, "run the preconditions and, with --squash or --merge, the gate of this landing, then stop: gogol commits and moves nothing. The checks the gate re-runs are your commands and can have effects of their own (unconfined with --no-sandbox); a passed check promises nothing about a later landing")
	fs.StringVar(&f.into, "into", "", "BRANCH or BRANCH@COMMIT: land only if this checkout is on BRANCH and, with COMMIT (a full hash), HEAD is COMMIT or the run's landing is already in BRANCH")
	fs.Var(&f.requireTrees, "require-tree", "DIR=HASH, repeatable: after the gate and before anything is committed or moved, refuse unless DIR hashes to HASH (the tree hash of an evidence anchor)")
	fs.Var(&f.requireSnaps, "require-snapshot", "DIR=HASH, repeatable: after the gate and before anything is committed or moved, refuse unless DIR is an intact dependency snapshot of a group (checked against its manifest, without git) of the tree HASH")
	return f
}

// landUsageErr reports a usage error of gogol land.
func (e *env) landUsageErr(msg string) int {
	fmt.Fprintf(e.stderr, "gogol: %s\nusage: gogol %s\n", msg, landUsage)
	return ExitUsage
}

// request checks the flags that need no working directory and returns
// the landing request they make; the message is non-empty for a usage
// error.
func (f *landFlags) request() (land.Request, string) {
	saved := strings.ToLower(f.expectHead)
	if f.expectHead != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			return land.Request{}, "--expect-head needs the full 64-digit hash as printed by run, resume, land, journal or verify"
		}
	}
	mode := runmodel.LandModeFF
	switch {
	case f.squash && f.merge:
		return land.Request{}, "--squash and --merge exclude each other"
	case f.squash:
		mode = runmodel.LandModeSquash
	case f.merge:
		mode = runmodel.LandModeMerge
	}
	var msg string
	switch {
	case f.accept && mode != runmodel.LandModeFF:
		msg = "--accept-changes cannot be combined with --squash or --merge: no evidence judged a changed tree, so no gate could pass; commit the change through a new run, or land by fast-forward"
	case f.acceptUnverified && mode == runmodel.LandModeFF:
		msg = "--accept-unverified needs --squash or --merge: landing by fast-forward is not gated"
	case f.workflow != "" && mode == runmodel.LandModeFF:
		msg = "--workflow needs --squash or --merge: it names the trusted workflow of the gate"
	case f.noSandbox && mode == runmodel.LandModeFF:
		msg = "--no-sandbox needs --squash or --merge: landing by fast-forward runs no checks"
	case f.accept && f.reason == "":
		msg = "--accept-changes needs --reason: the journal records why the changes were accepted"
	case f.acceptUnverified && f.reason == "":
		msg = "--accept-unverified needs --reason: the journal records why the unverified candidate was accepted"
	case f.reason != "" && !f.accept && !f.acceptUnverified:
		msg = "--reason needs --accept-changes or --accept-unverified"
	}
	if msg != "" {
		return land.Request{}, msg
	}
	return land.Request{AcceptChanges: f.accept, Reason: f.reason, Mode: mode, Workflow: f.workflow,
		AcceptUnverified: f.acceptUnverified, NoSandbox: f.noSandbox, ExpectHead: saved, Check: f.check}, ""
}

// resolveIn checks the flags that name a branch or a directory, resolves
// them against the checkout wd and adds them to req; the message is
// non-empty for a usage error.
func (f *landFlags) resolveIn(req *land.Request, wd string) string {
	intoBranch, intoCommit, ok := parseInto(f.into)
	if !ok {
		return "--into needs BRANCH or BRANCH@COMMIT, with COMMIT a full commit hash (git rev-parse HEAD)"
	}
	trees, msg := requiredTrees("--require-tree", f.requireTrees, "tree hash", wd)
	if msg != "" {
		return msg
	}
	snaps, msg := requiredTrees("--require-snapshot", f.requireSnaps, "tree hash of the snapshot", wd)
	if msg != "" {
		return msg
	}
	req.CheckoutDir, req.IntoBranch, req.IntoCommit = wd, intoBranch, intoCommit
	req.RequireTrees, req.RequireSnapshots = trees, snaps
	return ""
}

// requiredTrees parses the DIR=HASH values of a repeatable flag, with a
// relative DIR taken from wd; the message is non-empty for a usage error.
func requiredTrees(name string, values []string, what, wd string) ([]land.RequiredTree, string) {
	var out []land.RequiredTree
	for _, v := range values {
		i := strings.LastIndex(v, "=")
		if i <= 0 {
			return nil, fmt.Sprintf("%s %q: needs DIR=HASH", name, v)
		}
		hash := strings.ToLower(v[i+1:])
		if _, ok := journal.ParseHex(hash); !ok {
			return nil, fmt.Sprintf("%s %q: HASH must be the full 64-digit %s", name, v, what)
		}
		dir := v[:i]
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(wd, dir)
		}
		out = append(out, land.RequiredTree{Dir: filepath.Clean(dir), Hash: hash})
	}
	return out, ""
}

// landRun opens the state, lands the run of req with the gate its mode
// needs and reports the outcome as an exit code.
func (e *env) landRun(ctx context.Context, stateFlag string, req land.Request) int {
	s, stateDir, err := openStore(ctx, stateFlag, false)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	req.For = os.Getenv(land.EnvFor)
	if req.Mode != runmodel.LandModeFF {
		req.Gate = landGate{d: verifyDeps(s, stateDir)}
	}
	res, err := e.engines.newEngine(s, stateDir, false).Land(ctx, req)
	return e.reportLand(ctx, s, req, res, err)
}

// reportLand prints the outcome of a landing and returns its exit code.
func (e *env) reportLand(ctx context.Context, s chainReader, req land.Request, res land.Result, err error) int {
	id := req.RunID
	var refusal *land.Refusal
	switch {
	case errors.As(err, &refusal):
		e.reportLandRefusal(ctx, s, id, res, refusal)
		return ExitUsage
	case err != nil:
		return e.fail("land %s: %v", id, err)
	case res.AlreadyLanded:
		e.reportAlreadyLanded(id, res)
		e.printJournalHead(ctx, s, id)
		return ExitOK
	case res.Checked:
		e.reportLandCheck(id, res)
		e.printJournalHead(ctx, s, id)
		return ExitOK
	}
	e.reportLanded(id, res, req.Reason)
	e.printJournalHead(ctx, s, id)
	fmt.Fprintf(e.stdout, "The worktree and branch remain; when you no longer need them: gogol worktree remove %s\n", id)
	return ExitOK
}

// reportLandRefusal prints a refused landing: the gate's report first when
// the gate failed.
func (e *env) reportLandRefusal(ctx context.Context, s chainReader, id string, res land.Result, refusal *land.Refusal) {
	if res.Gate != nil && refusal.Kind == land.KindGateFailed {
		fmt.Fprint(e.stdout, res.Gate.Report)
		if res.Gate.JournalHead != "" {
			e.printJournalHead(ctx, s, id)
		}
	}
	fmt.Fprintf(e.stderr, "gogol: land %s refused: %s\n", id, refusal.Msg)
}

// reportAlreadyLanded prints a landing that was recorded before.
func (e *env) reportAlreadyLanded(id string, res land.Result) {
	where := ""
	if res.NoLongerIn {
		where = fmt.Sprintf(" (no longer in %s)", res.Branch)
	}
	fmt.Fprintf(e.stdout, "Run %s already landed into %s at %s on %s by %s%s; nothing was changed\n",
		id, res.Branch, short(res.Commit), fmtTime(res.At), modeWord(res.Mode), where)
}

// reportLandCheck prints a check: what a landing would do now. gogol
// changed nothing; the gate, if it ran, recorded its verification.
func (e *env) reportLandCheck(id string, res land.Result) {
	if res.Gate != nil && !res.AlreadyContained {
		fmt.Fprintln(e.stdout, gateLine(res))
	}
	leftovers := ""
	if res.WouldCommit > 0 {
		leftovers = fmt.Sprintf(", after committing leftover changes (%s) on %s", count(res.WouldCommit, "path"), worktree.Branch(id))
	}
	switch {
	case res.AlreadyContained:
		fmt.Fprintf(e.stdout, "Check: run %s is already contained in %s at %s; a landing would record it and move nothing\n", id, res.Branch, short(res.HeadBefore))
	case res.Mode == runmodel.LandModeFF:
		fmt.Fprintf(e.stdout, "Check: run %s would land into %s by fast-forward: %s..%s%s\n", id, res.Branch, short(res.HeadBefore), short(res.Tip), leftovers)
	default:
		fmt.Fprintf(e.stdout, "Check: run %s would land into %s at %s by %s%s\n", id, res.Branch, short(res.HeadBefore), res.Mode, leftovers)
	}
	if res.Overridden {
		fmt.Fprintln(e.stdout, "The gate did not pass; the landing would override it with --accept-unverified")
	}
	fmt.Fprintln(e.stdout, "Nothing was landed: no commit was made and no branch, index or file was changed by gogol; a landing runs its own checks")
}

// reportLanded prints a landing done now, or recorded for a run its
// branch already contained; reason is the --reason given.
func (e *env) reportLanded(id string, res land.Result, reason string) {
	switch {
	case res.AlreadyContained && res.Mode != runmodel.LandModeFF:
		fmt.Fprintf(e.stdout, "Run %s was already contained in %s at %s (%s commit %s of the run); recorded the landing, nothing was moved and no gate ran\n",
			id, res.Branch, short(res.HeadBefore), res.Mode, short(res.Commit))
		return
	case res.AlreadyContained:
		fmt.Fprintf(e.stdout, "Run %s was already contained in %s at %s; recorded the landing, nothing was moved\n", id, res.Branch, short(res.HeadBefore))
		return
	}
	if res.Gate != nil {
		fmt.Fprintln(e.stdout, gateLine(res))
	}
	if res.LandCommitNew {
		tree := "tree verified at " + short12(res.TreeSHA256)
		if res.AcceptedChanges {
			tree = fmt.Sprintf("tree %s accepted (anchor %s)", short12(res.CurrentTree), nonEmpty(short12(res.TreeSHA256), "none"))
		}
		fmt.Fprintf(e.stdout, "Committed leftover changes on %s: %s (%s, %s)\n", worktree.Branch(id), short(res.LandCommit), count(res.LandPaths, "path"), tree)
	}
	switch res.Mode {
	case runmodel.LandModeFF:
		runCommits, landCommits := res.Commits, 0
		if res.LandCommit != "" {
			runCommits, landCommits = res.Commits-1, 1
		}
		fmt.Fprintf(e.stdout, "Landed run %s into %s by fast-forward: %s..%s (%s, %s)\n",
			id, res.Branch, short(res.HeadBefore), short(res.Commit), count(max(runCommits, 0), "run commit"), count(landCommits, "land commit"))
	default:
		fmt.Fprintf(e.stdout, "Landed run %s into %s by %s: %s..%s (1 %s commit of %s at %s)\n",
			id, res.Branch, res.Mode, short(res.HeadBefore), short(res.Commit), res.Mode, worktree.Branch(id), short(res.Source))
	}
	if res.Overridden {
		fmt.Fprintf(e.stdout, "Gate overridden with --accept-unverified: %q (recorded in the journal, not in the commit)\n", reason)
	}
}

// modeWord names a landing mode in output.
func modeWord(mode string) string {
	if mode == runmodel.LandModeFF || mode == "" {
		return "fast-forward"
	}
	return mode
}
