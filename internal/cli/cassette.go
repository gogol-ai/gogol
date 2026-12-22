//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/cassette"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runstart"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Replaying a run: "cassette export" writes what a finished run's
// agents and reviewers did into a cassette, and "run --replay" runs a new
// run whose agent attempts and reviews are served from it.

const (
	exportUsage = "cassette export <run-id> DIR [--allow-incomplete] [--scrub TEXT]..."
	injectUsage = "cassette inject SRC DST --at TASK:N --insert|--replace --fault KIND [--resets-in DUR] [--exit N]"
	rehashUsage = "cassette rehash DIR"
	replayUsage = "run --replay DIR [<workflow.yaml>] [--allow-prompt-drift]"
)

// scrubWarning is what export says it did not scrub (D5).
const scrubWarning = `Not scrubbed: the agents' streams, prompts and replies and the output of checks are included as
recorded, apart from the worktree root, the state directory, the repository, the home directory and
the run id, which are replaced by placeholders. Session ids, model names, file contents and command
output in the streams, what the checks printed (checks/), commit SHAs and host or user names
elsewhere are kept: review the cassette before you commit it.`

// cassetteCommands are the subcommands of "gogol cassette", in the order
// the usage names them. A new one is its handler and a row here.
var cassetteCommands = []cmdEntry{
	{name: "export", run: (*env).cassetteExport},
	{name: "inject", run: withoutContext((*env).cassetteInject)},
	{name: "rehash", run: withoutContext((*env).cassetteRehash)},
}

// cassetteCmd is the "cassette" command group.
func (e *env) cassetteCmd(ctx context.Context, args []string) int {
	if len(args) > 0 {
		if c, ok := findCommand(cassetteCommands, args[0]); ok {
			return c.run(e, ctx, args[1:])
		}
	}
	fmt.Fprintf(e.stderr, "usage: gogol %s\n       gogol %s\n       gogol %s\n", exportUsage, injectUsage, rehashUsage)
	return ExitUsage
}

// cassetteExport is "cassette export": it writes a finished run's cassette.
func (e *env) cassetteExport(ctx context.Context, args []string) int {
	c := e.newCommand("cassette export", false)
	allow := c.fs.Bool("allow-incomplete", false, "write attempts that cannot be replayed as not replayable instead of refusing")
	var scrub stringList
	c.fs.Var(&scrub, "scrub", "replace this literal text (at least 4 bytes) by @@GOGOL_SCRUBBED@@ in the stored prompts, stdout, stderr and check output; repeatable")
	pos, code, ok := e.args(c, args, 2, exportUsage)
	if !ok {
		return code
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	defer s.Close()
	wd, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	home, _ := os.UserHomeDir()
	dir, err := filepath.Abs(pos[1])
	if err != nil {
		return e.fail("%v", err)
	}
	res, err := cassette.Export(ctx, s, cassette.ExportOptions{Repository: gitrepo.New(), StateDir: stateDir, RunID: pos[0], Dir: dir,
		Repo: wd, Home: home, AllowIncomplete: *allow, Scrub: scrub})
	var ref *cassette.RefusedError
	switch {
	case errors.As(err, &ref):
		for _, l := range ref.Incomplete {
			fmt.Fprintf(e.stderr, "  %s\n", l)
		}
		fmt.Fprintf(e.stderr, "gogol: cassette export refused: %s\n", ref.Msg)
		return ExitUsage
	case err != nil:
		return e.fail("cassette export failed, nothing was written to %s: %v", dir, err)
	}
	for _, l := range res.Incomplete {
		fmt.Fprintf(e.stderr, "gogol: warning: not replayable: %s\n", l)
	}
	for _, l := range res.CheckLogsMissing {
		fmt.Fprintf(e.stderr, "gogol: warning: check output not recorded: %s\n", l)
	}
	fmt.Fprintf(e.stdout, "Cassette %s written to %s: %d agent attempt(s), %d review(s), %d blob(s), %d check output(s), %d bytes, from run %s\n",
		shortID(res.ID), dir, res.Recordings, res.Reviews, res.Blobs, res.CheckOutputs, res.Bytes, pos[0])
	if len(res.Incomplete) > 0 {
		fmt.Fprintf(e.stdout, "%d recording(s) are not replayable (--allow-incomplete): a replay that reaches one fails it\n", len(res.Incomplete))
	}
	if res.Scrubbed > 0 {
		fmt.Fprintf(e.stdout, "Scrubbed %s from prompts, stdout, stderr and check output (replaced by %s)\n", count(res.Scrubbed, "value"), cassette.PhScrubbed)
		for _, f := range res.Remaining {
			fmt.Fprintf(e.stderr, "gogol: warning: a --scrub value still occurs in %s (blobs, the workflow and the manifest are not scrubbed)\n", f)
		}
	}
	fmt.Fprintln(e.stdout, scrubWarning)
	fmt.Fprintf(e.stdout, "Replay it with: gogol run --replay %s\n", dir)
	return ExitOK
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// runReplay is "run --replay DIR [workflow]".
func (e *env) runReplay(ctx context.Context, c *command, dir string, pos []string, allowDrift bool, givenID string) int {
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: replay refused, no run was created: "+format+"\n", a...)
		return ExitUsage
	}
	cas, err := cassette.Open(dir)
	if err != nil {
		return refuse("%v", err)
	}
	m := cas.Manifest
	// The workflow: the cassette's frozen snapshot, validated as a stored
	// one is on resume, or a file loaded as by run (D12).
	var w *workflow.Workflow
	var src runmodel.WorkflowSource
	if len(pos) == 0 {
		raw, err := cas.Workflow()
		if err != nil {
			return refuse("%v", err)
		}
		w = &workflow.Workflow{}
		if err := json.Unmarshal(raw, w); err != nil {
			return refuse("the cassette's workflow.json: %v", err)
		}
		if problems := workflow.Validate(w); len(problems) > 0 {
			return refuse("the cassette's workflow is not valid for this gogol: %s", strings.Join(problems, "; "))
		}
	} else {
		var warnings []string
		var sum string
		w, warnings, sum, err = loadWorkflowFrom(pos[0])
		if w != nil {
			warnings = slices.DeleteFunc(warnings, func(msg string) bool {
				return slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return msg == workflow.RollbackWorktreeWarning(w, t) })
			})
		}
		e.warn(warnings)
		if err != nil {
			return refuse("%v", err)
		}
		src = workflowSource(ctx, pos[0], sum)
	}
	if t, ok := cassette.LaneTask(w); ok {
		return refuse("task %s works in a lane (isolation: %s): lanes are not replayed", t, workflow.IsolationWorktree)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	top, err := worktree.TopLevel(ctx, cwd)
	if err != nil {
		return refuse("a replay needs the git repository of the recorded run: %v", err)
	}
	// From the recorded base commit, never HEAD: the operator's checkout
	// and its uncommitted changes do not matter (D4).
	if !worktree.Contains(ctx, cwd, m.BaseCommit) {
		return refuse("the cassette's base commit %s is not in the repository of the current directory (%s); fetch it, or replay in a clone that has it", m.BaseCommit, top)
	}
	if tree, err := worktree.RevParse(ctx, cwd, m.BaseCommit+"^{tree}"); err != nil || tree != m.BaseTree {
		return refuse("the base commit %s has tree %s here, the cassette records %s", m.BaseCommit, nonEmpty(tree, "none"), m.BaseTree)
	}
	if m.Prefix != "" && !filepath.IsLocal(filepath.FromSlash(m.Prefix)) {
		return refuse("the cassette's working-directory prefix %q is not a relative path", m.Prefix)
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, true)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	home, _ := os.UserHomeDir()
	repo := gitrepo.New()
	st := runstart.Starter{Repo: repo, Sandbox: local.Sandbox(), Runs: s, StateDir: stateDir}
	id, err := st.ID(ctx, cwd, givenID)
	if err != nil {
		return e.notStarted(err)
	}
	wt := engine.NewRunWorktree(stateDir, id, m.BaseCommit)
	rp, err := cassette.NewReplayer(cas, cassette.Values{Worktree: wt.Root, State: stateDir, Repo: top, Home: home, Run: id}, stateDir, allowDrift, repo)
	if err != nil {
		return refuse("%v", err)
	}
	if err := st.MakeWorktree(ctx, top, id, wt, givenID != ""); err != nil {
		return e.notStarted(err)
	}
	workDir := filepath.Join(wt.Root, filepath.FromSlash(m.Prefix))

	fmt.Fprintf(e.stdout, "Run %s started (state: %s)\n", id, stateDir)
	fmt.Fprintf(e.stdout, "Replaying cassette %s (recorded run %s): no agent runs; replies, reviews, costs and tokens are the recording's\n", cas.Short(), m.SourceRun)
	fmt.Fprintln(e.stdout, "The cassette is trusted executable configuration: its shell tasks and checks run with your privileges")
	fmt.Fprintln(e.stdout, worktreeLine(*wt, false))
	marker := &runmodel.ReplayMarker{Cassette: cas.ID, SourceRun: m.SourceRun, AllowPromptDrift: allowDrift}
	res, err := e.engines.newEngineWith(s, stateDir, *c.verbose, rp).RunReplay(ctx, id, w, workDir, wt, src, marker)
	if err != nil {
		discarded, warnings := st.Discard(ctx, id, *wt)
		e.warn(warnings)
		var taken *runstart.IDTaken
		if err = runstart.Taken(id, err); discarded || errors.As(err, &taken) {
			return e.notStarted(err)
		}
		e.printStatus(context.WithoutCancel(ctx), s, stateDir, id, false)
		e.printJournalHead(ctx, s, id)
		return e.fail("%v", err)
	}
	if res.Setup != nil {
		// No task started, so there is nothing to compare with the
		// recording; and a replayed run is never resumed.
		e.printStatus(context.WithoutCancel(ctx), s, stateDir, res.RunID, false)
		printSetupFailure(e.stdout, res.RunID, res.Setup)
		e.printJournalHead(ctx, s, id)
		return ExitFailure
	}
	e.printStatus(context.WithoutCancel(ctx), s, stateDir, res.RunID, false)
	fmt.Fprintf(e.stdout, "\n%s\nreview with: git -C %s diff %s   (a replayed run is never landed or resumed)\n",
		worktreeLine(*wt, false), wt.Root, wt.BaseCommit)
	cmp, err := cassette.Compare(context.WithoutCancel(ctx), s, cas, id, cwd, repo, rp)
	if err != nil {
		e.printJournalHead(ctx, s, id)
		return e.fail("compare the replay with the recording: %v", err)
	}
	fmt.Fprintln(e.stdout)
	for _, l := range cmp.Lines() {
		fmt.Fprintln(e.stdout, l)
	}
	e.printJournalHead(ctx, s, id)
	if cmp.Matches {
		return ExitOK
	}
	return ExitFailure
}

// replayLine is the line status prints after the run line of a replayed
// run (D13); "" for a real run.
func replayLine(run runmodel.RunRecord) string {
	m := run.Replay
	if m == nil {
		return ""
	}
	line := fmt.Sprintf("Replayed from cassette %s (recorded run %s): no agent ran; replies, reviews, costs and tokens are the recording's", m.Short(), m.SourceRun)
	if m.AllowPromptDrift {
		line += " (prompt drift allowed)"
	}
	return line
}

// replayedCost is the suffix of money and token lines of a replayed run
// (D10).
const replayedCost = " recorded in the cassette (replayed: nothing was spent)"

// cassetteInject is "cassette inject SRC DST".
func (e *env) cassetteInject(args []string) int {
	fs := flag.NewFlagSet("gogol cassette inject", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	at := fs.String("at", "", "the agent attempt to inject the fault at, as TASK:N")
	insert := fs.Bool("insert", false, "put the fault before attempt N, which becomes N+1")
	replace := fs.Bool("replace", false, "put the fault in place of attempt N")
	kind := fs.String("fault", "", "the fault: "+strings.Join(cassette.FaultKinds, ", "))
	resets := fs.Duration("resets-in", 0, "for rate-limit: when the limit resets after the attempt's end")
	exit := fs.Int("exit", -1, "for cut: the exit code (default 1)")
	pos, err := parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	usage := func(format string, a ...any) int {
		if format != "" {
			fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		}
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", injectUsage)
		return ExitUsage
	}
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 2 {
		return usage("")
	}
	if *insert == *replace {
		return usage("give exactly one of --insert and --replace")
	}
	task, n, ok := strings.Cut(*at, ":")
	num, nerr := strconv.Atoi(n)
	if !ok || nerr != nil || num < 1 || task == "" {
		return usage("--at must be TASK:N with N at least 1")
	}
	if *kind == "" {
		return usage("--fault is required: %s", strings.Join(cassette.FaultKinds, ", "))
	}
	o := cassette.InjectOptions{Task: task, Attempt: num, Kind: *kind, Mode: cassette.ModeInsert, ResetsIn: *resets}
	if *replace {
		o.Mode = cassette.ModeReplace
	}
	exitSet := false
	fs.Visit(func(f *flag.Flag) { exitSet = exitSet || f.Name == "exit" })
	if exitSet {
		o.Exit = exit
	}
	src, err := cassette.Open(pos[0])
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: cassette inject refused, nothing was written: %v\n", err)
		return ExitUsage
	}
	dst, err := filepath.Abs(pos[1])
	if err != nil {
		return e.fail("%v", err)
	}
	res, err := cassette.Inject(src, dst, o)
	var ref *cassette.RefusedError
	switch {
	case errors.As(err, &ref):
		fmt.Fprintf(e.stderr, "gogol: cassette inject refused, nothing was written: %s\n", ref.Msg)
		return ExitUsage
	case err != nil:
		return e.fail("cassette inject failed, nothing was written to %s: %v", dst, err)
	}
	fmt.Fprintf(e.stdout, "Injected %s at %s attempt %d (%s); cassette %s written to %s, from cassette %s\n",
		o.Kind, o.Task, o.Attempt, o.Mode, shortID(res.ID), dst, src.Short())
	if res.Renumbered > 0 {
		fmt.Fprintf(e.stdout, "Recorded attempts %d and later of %s are now one number higher (%d moved)\n", o.Attempt, o.Task, res.Renumbered)
	}
	if res.EndsTask {
		fmt.Fprintf(e.stdout, "The fault ends task %s: its later attempts, the facts of the tasks after it and the final status are not compared, only the task states it predicts\n", o.Task)
	}
	fmt.Fprintf(e.stdout, "Replay it with: gogol run --replay %s\n", dst)
	return ExitOK
}

// cassetteRehash is "cassette rehash DIR".
func (e *env) cassetteRehash(args []string) int {
	fs := flag.NewFlagSet("gogol cassette rehash", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	pos, err := parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 1 {
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", rehashUsage)
		return ExitUsage
	}
	res, err := cassette.Rehash(pos[0])
	var ref *cassette.RefusedError
	switch {
	case errors.As(err, &ref):
		fmt.Fprintf(e.stderr, "gogol: cassette rehash refused, nothing was changed: %s\n", ref.Msg)
		return ExitUsage
	case err != nil:
		return e.fail("cassette rehash failed: %v", err)
	}
	if len(res.Changes) == 0 {
		fmt.Fprintln(e.stdout, "No file changed since the manifest was written")
	}
	for _, c := range res.Changes {
		fmt.Fprintf(e.stdout, "  %s\n", c)
	}
	fmt.Fprintf(e.stdout, "Cassette %s re-hashed as %s and marked as edited by hand: its recorded facts were not updated by gogol\n",
		shortID(res.OldID), shortID(res.NewID))
	return ExitOK
}
