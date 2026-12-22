//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runstart"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func (e *env) run(ctx context.Context, args []string) int {
	c := e.newCommand("run", true)
	useWT := c.fs.Bool("worktree", false, "run in a git worktree of its own (overrides execution.worktree)")
	noWT := c.fs.Bool("no-worktree", false, "run in the current directory (overrides execution.worktree)")
	useSB := c.fs.Bool("sandbox", false, "confine agent tasks with the OS sandbox (overrides execution.sandbox)")
	noSB := c.fs.Bool("no-sandbox", false, "do not confine agent tasks (overrides execution.sandbox)")
	replay := c.fs.String("replay", "", "replay the cassette in this directory: no agent runs")
	givenID := c.fs.String("run-id", "", "create the run with this id (of the form gogol generates) instead of a new one")
	allowDrift := c.fs.Bool("allow-prompt-drift", false, "with --replay: serve an attempt whose prompt differs from the recorded one, and say so")
	pos, err := parse(c.fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	if err != nil {
		return ExitUsage
	}
	given := map[string]bool{}
	c.fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["run-id"] && !engine.ValidRunIDForm(*givenID) {
		fmt.Fprintf(e.stderr, "gogol: --run-id %q does not have the form of a run id (YYYYMMDD-HHMMSS-xxxxxx, as gogol list shows them)\n", *givenID)
		return ExitUsage
	}
	if given["replay"] {
		for _, name := range []string{"worktree", "no-worktree", "sandbox", "no-sandbox"} {
			if given[name] {
				fmt.Fprintf(e.stderr, "gogol: --%s cannot be combined with --replay: a replay always runs in a worktree of its own, and starts no agent to confine\nusage: gogol %s\n", name, replayUsage)
				return ExitUsage
			}
		}
		if len(pos) > 1 || *replay == "" {
			fmt.Fprintf(e.stderr, "usage: gogol %s\n", replayUsage)
			return ExitUsage
		}
		return e.runReplay(ctx, c, *replay, pos, *allowDrift, *givenID)
	}
	if *allowDrift {
		fmt.Fprintf(e.stderr, "gogol: --allow-prompt-drift needs --replay\nusage: gogol %s\n", replayUsage)
		return ExitUsage
	}
	if len(pos) != 1 {
		fmt.Fprintf(e.stderr, "usage: gogol run <workflow.yaml> [--worktree | --no-worktree]\n")
		return ExitUsage
	}
	if *useWT && *noWT {
		fmt.Fprintf(e.stderr, "gogol: --worktree and --no-worktree exclude each other\n")
		return ExitUsage
	}
	if *useSB && *noSB {
		fmt.Fprintf(e.stderr, "gogol: --sandbox and --no-sandbox exclude each other\n")
		return ExitUsage
	}
	w, warnings, sum, err := loadWorkflowFrom(pos[0])
	if w != nil {
		// run has a worktree or refuses below: validate's warning about one
		// does not apply.
		warnings = slices.DeleteFunc(warnings, func(msg string) bool {
			return slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return msg == workflow.RollbackWorktreeWarning(w, t) })
		})
	}
	e.warn(warnings)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage // no run is created for an invalid workflow
	}
	src := workflowSource(ctx, pos[0], sum)
	workDir, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	var over runstart.Overrides
	if *useWT || *noWT {
		over.Worktree = useWT
	}
	if *useSB || *noSB {
		over.Sandbox = useSB
	}
	repo := gitrepo.New()
	plan, warnings, err := runstart.Decide(ctx, repo, w, workDir, over)
	e.warn(warnings)
	if err != nil {
		return e.notStarted(err)
	}
	if msg := local.Unconfined(w); msg != "" {
		e.warn([]string{msg})
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, true)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	st := runstart.Starter{Repo: repo, Sandbox: local.Sandbox(), Runs: s, StateDir: stateDir}
	r, warnings, err := st.Prepare(ctx, plan, *givenID)
	e.warn(warnings)
	if err != nil {
		return e.notStarted(err)
	}

	hook.AtMember("run:before-create")
	fmt.Fprintf(e.stdout, "Run %s started (state: %s)\n", r.ID, stateDir)
	if r.Worktree != nil {
		fmt.Fprintln(e.stdout, worktreeLine(*r.Worktree, false))
	}
	if line := sandboxLine(w); line != "" {
		fmt.Fprintln(e.stdout, line)
	}
	for _, line := range eligibilityLines(ctx, runmodel.RunRecord{ID: r.ID, Worktree: r.Worktree}, w, nil) {
		fmt.Fprintln(e.stdout, line)
	}
	res, warnings, err := st.Start(ctx, e.engines.newEngine(s, stateDir, *c.verbose), r, src)
	e.warn(warnings)
	var taken *runstart.IDTaken
	if errors.As(err, &taken) {
		return e.notStarted(err)
	}
	return e.finish(ctx, sqliteReader{s}, stateDir, res, err)
}

// notStarted reports a run that was not created: exit 2 when a condition
// does not hold or a given id is taken, 1 when the start itself failed.
func (e *env) notStarted(err error) int {
	var refused *runstart.Refusal
	var taken *runstart.IDTaken
	switch {
	case errors.As(err, &taken):
		fmt.Fprintf(e.stderr, "gogol: --run-id %s cannot be used, no run was created: %v\n", taken.ID, taken.Why)
		return ExitUsage
	case errors.As(err, &refused):
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	return e.fail("%v", err)
}

// parseInto splits the value of --into: BRANCH, or BRANCH@COMMIT with
// COMMIT a full hash (40 or 64 hex digits).
func parseInto(v string) (branch, commit string, ok bool) {
	if v == "" {
		return "", "", true
	}
	i := strings.LastIndex(v, "@")
	if i < 0 {
		return v, "", true
	}
	branch, commit = v[:i], strings.ToLower(v[i+1:])
	if branch == "" || (len(commit) != 40 && len(commit) != 64) {
		return "", "", false
	}
	for _, r := range commit {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return "", "", false
		}
	}
	return branch, commit, true
}

// finish prints the outcome of Run/Resume and maps it to an exit code.
func (e *env) finish(ctx context.Context, s runReader, stateDir string, res engine.Result, err error) int {
	if errors.Is(err, engine.ErrBadDecision) || errors.Is(err, engine.ErrStaleHead) {
		// Nothing changed: the decision is a usage error, and the run's
		// table would only bury the message.
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	if err != nil {
		if res.RunID != "" && !errors.Is(err, rundir.ErrOwned) {
			if _, serr := s.GetRun(context.WithoutCancel(ctx), res.RunID); serr == nil {
				e.printStatus(context.WithoutCancel(ctx), s, stateDir, res.RunID, false)
				worktreeHint(e.stdout, context.WithoutCancel(ctx), s, res.RunID)
				e.printJournalHead(ctx, s, res.RunID)
			}
		}
		return e.fail("%v", err)
	}
	// The journal line comes last, after the hints: it is the one to save.
	defer e.printJournalHead(ctx, s, res.RunID)
	e.printStatus(context.WithoutCancel(ctx), s, stateDir, res.RunID, false)
	worktreeHint(e.stdout, context.WithoutCancel(ctx), s, res.RunID)
	// A task whose rollback is pending is not to be retried: --retry is
	// refused until the rollback ends or --fail abandons it.
	awaiting := slices.DeleteFunc(slices.Clone(res.Awaiting), func(id string) bool {
		return slices.ContainsFunc(res.PendingRollbacks, func(p engine.PendingRollback) bool { return p.Task == id })
	})
	if len(res.PendingRollbacks) > 0 {
		fmt.Fprintf(e.stdout, "\nInterrupted attempt(s) not rolled back yet:\n")
		holds := false
		for _, p := range res.PendingRollbacks {
			fmt.Fprintf(e.stdout, "  %s attempt %d: %s\n", p.Task, p.Attempt, printable(p.Reason))
			holds = holds || p.HoldsRun
		}
		if holds {
			fmt.Fprintf(e.stdout, "No other task starts until then: it would change the tree the rollback restores.\n")
		}
		fmt.Fprintf(e.stdout, "Fix the cause, then run:\n  gogol resume %s                 # roll back and go on\n  gogol resume %s --fail <task>   # give up, leaving the tree as it is\n", res.RunID, res.RunID)
	}
	if len(awaiting) > 0 {
		// With what its done_if probe answered in this resume, if it has
		// one.
		names := awaiting
		for i, id := range names {
			for _, p := range res.Probes {
				if p.Task != id {
					continue
				}
				if p.Result == runmodel.ProbeNotDone {
					names[i] = id + " (done_if: not done)"
				} else if p.Result != runmodel.ProbeDone {
					names[i] = id + " (done_if: no answer: " + printable(p.Reason) + ")"
				}
			}
		}
		fmt.Fprintf(e.stdout, "\nOperator decision required for interrupted task(s): %s\n", strings.Join(names, ", "))
		fmt.Fprintf(e.stdout, "Their commands may have had side effects. Inspect them, then run:\n")
		fmt.Fprintf(e.stdout, "  gogol resume %s --retry <task>   # run again\n  gogol resume %s --fail <task>    # give up\n", res.RunID, res.RunID)
	}
	if res.Setup != nil {
		// The run ended in its setup: no task has started, so there is
		// none to retry (execution.setup).
		printSetupFailure(e.stdout, res.RunID, res.Setup)
		return ExitFailure
	}
	if res.Status == runmodel.RunFailed {
		fmt.Fprintf(e.stdout, "\nTo run a failed task again (its dependents follow):\n  gogol resume %s --retry <task> [--reason TEXT]\n", res.RunID)
	}
	// Tasks cancelled while running run again on any resume, also one that
	// only decides another task: say so whatever the run's status shows.
	cancelled := res.Status == runmodel.RunCancelled
	if recs, err := s.TaskRuns(context.WithoutCancel(ctx), res.RunID); err == nil {
		for _, r := range recs {
			cancelled = cancelled || r.State == runmodel.Cancelled
		}
	}
	if cancelled {
		fmt.Fprintf(e.stdout, "\nCancelled tasks run again on any resume:\n  gogol resume %s\n"+
			"To continue without running a cancelled task again:\n  gogol resume %s --fail <task>\n", res.RunID, res.RunID)
	}
	if res.Status == runmodel.RunSucceeded {
		return ExitOK
	}
	return ExitFailure
}
