//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const groupUsage = `usage: gogol group <command>

  gogol group validate <group.yaml>
  gogol group run <group.yaml> [-v]
  gogol group status <group-id>
  gogol group list
  gogol group resume <group-id> [--new-run] [-v] [-- RESUME-ARGS...]
  gogol group land <group-id> [--squash|--merge] [--no-sandbox] [--expect-head HASH]
  gogol group journal <group-id> [--expect-head HASH]

` + groupNotes

// groupNotes is what the usage says about groups, in "gogol --help" and
// under the group commands.
const groupNotes = `"gogol group run <group.yaml>" coordinates one change across several repositories: a
group file names members (id, dir, workflow, depends_on), each a git repository of its
own, and the group starts one ordinary worktree run per member in dependency order, one
at a time, stopping at the first member that is not done. A member's tasks and checks get
GOGOL_GROUP_ID, GOGOL_GROUP_MEMBER and GOGOL_GROUP_DIR_<ID> with a read-only snapshot of
the run tree of every member it depends on, made for the launch in the member's own state
directory (group-deps/): the files the evidence anchor hashes, without .git and ignored
files, links only inside the tree; gogol removes none. The group lives in the state directory of the directory it
was started in; each member's run is in the member's own. "gogol group resume" goes on
with the first member that is not done and passes what follows "--" to "gogol resume"
(--approve, --retry, ...); --new-run gives that member a new run and keeps the old one.
"gogol group land <group-id>" checks every member before it lands any ("gogol land
--check" with the same mode for each), records what it intends, then lands the members in
order, each into the branch its directory was on and only from the commit that was
checked. Landing is not atomic across repositories: a landing that stops is recorded
(partially_landed), nothing is undone, and the same command continues it into the same
branches with the same mode. A member landed by hand ends the group
landed_outside_intent, not landed. A later member's checks see a snapshot of the earlier
member's run tree, not its merged commit; a snapshot is checked against its recorded tree
before and after each use, so a change made by restoring its write bits and reverted in
between is not seen; a check that uses GOGOL_GROUP_DIR_* reproduces only through the
group, while the snapshot exists. A member whose snapshot changed during its run is
dependency_changed: run it again with "gogol group resume <group-id> --new-run". Overrides are not accepted:
land such a member alone with "gogol land".
For group run and group resume: 0 every member is done, 1 the group stopped at a member
(also a run that could not be created), 2 a usage error or the next member may not start
(members before it may have run). For group land: 0 the group is landed, 2 refused and no
new landing was started, 1 a landing stopped or the group is landed_outside_intent. For
group journal: as journal, and 1 also when a member's run is past its latest recorded
result. For group status and group list: 0, and 2 for an unknown group.
`

// groupCommands are the subcommands of "gogol group", in the order its
// usage names them. A new one is its handler and a row here. run, resume
// and land start a member's command and wait for it, so they pass its
// signals on.
var groupCommands = []cmdEntry{
	{name: "validate", run: withoutContext((*env).groupValidate)},
	{name: "run", run: (*env).groupRun, forwardsSignals: true},
	{name: "status", run: (*env).groupStatus},
	{name: "list", run: (*env).groupList},
	{name: "resume", run: (*env).groupResume, forwardsSignals: true},
	{name: "land", run: (*env).groupLand, forwardsSignals: true},
	{name: "journal", run: (*env).groupJournal},
	{name: "help", aliases: []string{"-h", "--help"}, run: (*env).groupHelp},
}

func (e *env) groupCmd(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, groupUsage)
		return ExitUsage
	}
	if c, ok := findCommand(groupCommands, args[0]); ok {
		return c.run(e, ctx, args[1:])
	}
	fmt.Fprintf(e.stderr, "gogol: unknown group command %q\n\n%s", args[0], groupUsage)
	return ExitUsage
}

func (e *env) groupHelp(context.Context, []string) int {
	fmt.Fprint(e.stdout, groupUsage)
	return ExitOK
}

// loadGroup reads a group file and checks every member's workflow as gogol
// validate does. data is the text it parsed. ok=false: the problems were
// printed.
func (e *env) loadGroup(path string) (f *group.File, data []byte, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return nil, nil, false
	}
	f, err = group.Parse(data, path)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return nil, nil, false
	}
	ok = true
	for _, m := range f.Members {
		_, warnings, err := loadWorkflow(m.Workflow)
		for _, w := range warnings {
			fmt.Fprintf(e.stderr, "gogol: warning: member %s: %s\n", m.ID, w)
		}
		if err != nil {
			fmt.Fprintf(e.stderr, "gogol: %s: member %s: workflow %s: %v\n", f.Path, m.ID, m.Workflow, err)
			ok = false
		}
	}
	return f, data, ok
}

// advance launches, in order, every member that was never launched, and
// stops at the first member that is not done.
func (gc *groupCtx) advance() error {
	for _, m := range gc.Group().Members {
		if gc.Group().LatestLaunch(m.ID) == nil {
			if gc.Ctx.Err() != nil {
				return nil // interrupted between two members
			}
			if err := gc.Ops().Launch(m, "", gc.verbose); err != nil {
				return err
			}
		}
		if !group.Done(gc.Group(), m.ID) {
			return nil
		}
	}
	return nil
}

// memberStatus is a member's status as the group has recorded it.
func memberStatus(g *group.Group, id string) string {
	launch := g.LatestLaunch(id)
	switch {
	case launch == nil:
		return "not started"
	case launch.Outcome == group.OutcomeLaunchFailed || launch.Outcome == group.OutcomeNotStarted:
		return "launch failed"
	case !launch.Ended():
		return "launching"
	}
	r := g.LatestResult(id)
	if r == nil {
		return "no result"
	}
	if r.Marks.Any() {
		return r.Status + ", marked " + r.Marks.String()
	}
	return r.Status
}

// finish records the group's verdict and prints it: each member's status,
// run id and directory, the way on and the group's journal head. err is
// what stopped the command, nil when it ran to a verdict.
func (gc *groupCtx) finish(err error) int {
	g := gc.Group()
	verdict := group.Verdict(g)
	if verdict == group.StatusRunning {
		verdict = group.StatusStopped
	}
	if verdict != g.Status {
		if terr := gc.SetStatus(verdict); terr != nil {
			return gc.e.fail("%v", terr)
		}
		g = gc.Group()
	}
	e := gc.e
	code := ExitFailure
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		fmt.Fprintf(e.stderr, "gogol: refused: %v\n", err)
		code = ExitUsage
	case err != nil:
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
	case verdict == group.StatusSucceeded:
		code = ExitOK
	}
	fmt.Fprintf(e.stdout, "\nGroup %s (%s): %s\n", g.ID, g.Name, verdict)
	for _, m := range g.Members {
		line := fmt.Sprintf("  %-12s %s", m.ID, memberStatus(g, m.ID))
		if l := g.LatestLaunch(m.ID); l != nil {
			line += "  run " + l.RunID
		}
		if r := g.LatestResult(m.ID); r != nil {
			line += "  " + r.Dir
		}
		fmt.Fprintln(e.stdout, line)
	}
	if hint := wayOn(gc.Ctx, g); hint != "" {
		fmt.Fprintln(e.stdout, hint)
	}
	gc.printHead()
	return code
}

// wayOn names the next command for a group.
func wayOn(ctx context.Context, g *group.Group) string {
	m := group.FirstNotDone(g)
	if m == nil {
		if g.Landing == "" {
			return "Every member is done. Land the group with: gogol group land " + g.ID + " [--squash|--merge]"
		}
		return ""
	}
	launch := g.LatestLaunch(m.ID)
	if launch == nil {
		return fmt.Sprintf("Member %s was not started. Go on with: gogol group resume %s", m.ID, g.ID)
	}
	if launch.Outcome == group.OutcomeLaunchFailed || launch.Outcome == group.OutcomeNotStarted {
		out := fmt.Sprintf("Member %s: no run was created by its launch %d (run id %s", m.ID, launch.Number, launch.RunID)
		if launch.ExitCode != nil {
			out += fmt.Sprintf(", exit code %d", *launch.ExitCode)
		}
		out += ")."
		if launch.Leftover != "" {
			out += fmt.Sprintf("\n  Left behind: %s; gogol does not remove it; %s", launch.Leftover, leftoverHint(ctx, *m, g.ID, launch.RunID))
		}
		return out + fmt.Sprintf("\nWhen the cause is removed, start it again with: gogol group resume %s", g.ID)
	}
	r := g.LatestResult(m.ID)
	if r == nil {
		return fmt.Sprintf("Member %s: its run %s has no recorded result. Go on with: gogol group resume %s", m.ID, launch.RunID, g.ID)
	}
	newRun := fmt.Sprintf("gogol group resume %s --new-run", g.ID)
	switch {
	case r.Marks.JournalMismatch:
		return fmt.Sprintf("Member %s: the journal of run %s does not continue the one the group recorded; the run cannot be used. Replace it with: %s", m.ID, r.RunID, newRun)
	case len(r.Marks.ChangedDeps) > 0:
		if len(launch.Deps) > 0 && launch.Deps[0].Snapshot != "" {
			return fmt.Sprintf("Member %s: its snapshot of %s changed while run %s used it. Run it again with: %s\n"+
				"  The new launch makes new snapshots; the changed one does not make the run usable again.",
				m.ID, strings.Join(r.Marks.ChangedDeps, ", "), r.RunID, newRun)
		}
		return fmt.Sprintf("Member %s: %s changed while run %s used it. Return the worktree of %s to its recorded tree and run: %s\n"+
			"  Restoring the tree alone does not make the run usable: it has seen another tree.",
			m.ID, strings.Join(r.Marks.ChangedDeps, ", "), r.RunID, strings.Join(r.Marks.ChangedDeps, ", "), newRun)
	case r.Marks.ContinuedOutside:
		return fmt.Sprintf("Member %s: run %s was continued outside the group, so the group cannot show which results of the members it depends on it used. Replace it with: %s",
			m.ID, r.RunID, newRun)
	case r.Status == group.StatusSucceeded:
		return fmt.Sprintf("Member %s: run %s used an earlier result of %s. Run it again with: %s", m.ID, r.RunID, strings.Join(group.StaleDeps(g, m.ID), ", "), newRun)
	case r.Status == string(runmodel.RunNeedsHuman):
		return fmt.Sprintf("Member %s: run %s waits for a person (gogol status %s in %s). Pass the decision through the group:\n"+
			"  gogol group resume %s -- --approve <task>     (or --reject <task> --reason TEXT)", m.ID, r.RunID, r.RunID, m.Dir, g.ID)
	}
	resume := "gogol group resume " + g.ID
	if r.Status == string(runmodel.RunFailed) {
		resume += " -- --retry <task>"
	}
	return fmt.Sprintf("Member %s: run %s is %s (gogol status %s in %s). Resume it with: %s\n"+
		"  or replace it with a new run: %s", m.ID, r.RunID, r.Status, r.RunID, m.Dir, resume, newRun)
}

// printHead prints the group's journal head and how to save it.
func (gc *groupCtx) printHead() {
	es, err := gc.Store.GroupChainEntries(context.WithoutCancel(gc.Ctx), gc.Group().ID)
	if err != nil {
		fmt.Fprintf(gc.e.stderr, "gogol: read the group's journal: %v\n", err)
		return
	}
	r := journal.Verify(es)
	if !r.OK() {
		fmt.Fprintf(gc.e.stderr, "gogol: the group's journal does not verify; see gogol group journal %s\n", gc.Group().ID)
		return
	}
	fmt.Fprintf(gc.e.stdout, "Group journal: %s, head %s\n  Save the head outside the state directory; check it later with: gogol group journal %s --expect-head %s\n",
		count(r.Total, "event"), r.Head, gc.Group().ID, r.Head)
}

// openGroup opens the state directory and the group id for a command;
// lock: the command changes the group. ok=false: the caller returns code.
func (e *env) openGroup(ctx context.Context, c *command, id string, lock bool) (gc *groupCtx, release func(), code int, ok bool) {
	refuse := func(format string, a ...any) (*groupCtx, func(), int, bool) {
		fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		return nil, nil, ExitUsage, false
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		if errors.Is(err, errNoState) {
			return refuse("%q is not a group of this working directory: %v", id, err)
		}
		return refuse("%v", err)
	}
	g, err := s.GetGroup(ctx, id)
	if err != nil {
		s.Close()
		if errors.Is(err, runmodel.ErrNotFound) {
			return refuse("%q is not a group of this working directory (state: %s); see gogol group list", id, stateDir)
		}
		return refuse("%v", err)
	}
	unlock := func() {}
	if lock {
		if unlock, err = group.Lock(stateDir, id); err != nil {
			s.Close()
			if errors.Is(err, group.ErrLocked) {
				return refuse("group %s is in use by another group command; wait for it to end", id)
			}
			return refuse("%v", err)
		}
	}
	gc = e.newGroupCtx(ctx, s, stateDir, g, *c.verbose)
	return gc, func() { unlock(); s.Close() }, 0, true
}

// lastRun is the latest run of a member that existed, "" if none.
func lastRun(g *group.Group, member string) string {
	for i := len(g.Operations) - 1; i >= 0; i-- {
		if o := g.Operations[i]; o.Member == member && o.Kind == group.KindLaunch && o.Outcome == group.OutcomeEnded {
			return o.RunID
		}
	}
	return ""
}

// refusedOr prints an error of a command that has started nothing: exit 2
// for a refusal, 1 otherwise.
func (gc *groupCtx) refusedOr(err error) int {
	var ref *refusal
	if errors.As(err, &ref) {
		fmt.Fprintf(gc.e.stderr, "gogol: refused: %v\n", err)
		return ExitUsage
	}
	return gc.e.fail("%v", err)
}
