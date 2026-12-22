//go:build unix

package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
)

func (e *env) groupResume(ctx context.Context, args []string) int {
	var resumeArgs []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, resumeArgs = args[:i], args[i+1:]
	}
	c := e.newCommand("group resume", true)
	newRun := c.fs.Bool("new-run", false, "start a new run for the first member that is not done, in place of resuming its run")
	const usage = "group resume <group-id> [--new-run] [-v] [-- RESUME-ARGS...]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	if *newRun && len(resumeArgs) > 0 {
		fmt.Fprintf(e.stderr, "gogol: --new-run starts a new run; RESUME-ARGS are for resuming one\nusage: gogol %s\n", usage)
		return ExitUsage
	}
	gc, release, code, ok := e.openGroup(ctx, c, pos[0], true)
	if !ok {
		return code
	}
	defer release()
	g := gc.Group()
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: refused: "+format+"\n", a...)
		return ExitUsage
	}
	if in := g.OpenIntent(); in != nil {
		landed, notLanded := group.Lists(g)
		return refuse("group %s has an open landing intent (landed: %s; not landed: %s), and no run of it is resumed or replaced under one. "+
			"The members left are landed with: gogol group land %s%s%s\n  or by hand in their directories when the group can no longer land them. Nothing was started.",
			g.ID, nonEmpty(strings.Join(landed, ", "), "none"), nonEmpty(strings.Join(notLanded, ", "), "none"),
			g.ID, group.ModeFlag(in.Mode), map[bool]string{true: " --no-sandbox"}[in.NoSandbox])
	}
	if g.Landing != "" {
		return refuse("group %s is %s; nothing was started", g.ID, g.Landing)
	}
	if err := gc.Ops().Settle(); err != nil {
		return gc.refusedOr(err)
	}
	if err := gc.Ops().ReconcileAll(); err != nil {
		return gc.refusedOr(err)
	}
	if err := gc.Ops().MarkChangedSnapshots(); err != nil {
		return gc.refusedOr(err)
	}
	g = gc.Group()
	m := group.FirstNotDone(g)
	if m == nil {
		if g.Status != group.StatusSucceeded {
			_ = gc.SetStatus(group.StatusSucceeded)
		}
		return refuse("every member of group %s is done; land it with: gogol group land %s", g.ID, g.ID)
	}
	member := *m
	runID := g.Run(member.ID)
	var err error
	switch {
	case *newRun:
		err = gc.Ops().Launch(member, lastRun(g, member.ID), gc.verbose)
	case runID == "":
		if len(resumeArgs) > 0 {
			return refuse("member %s has no run to resume, so %q cannot be passed to it; start it with: gogol group resume %s", member.ID, strings.Join(resumeArgs, " "), g.ID)
		}
		err = gc.Ops().Launch(member, "", gc.verbose)
	default:
		r := g.LatestResult(member.ID)
		way := fmt.Sprintf("replace it with a new run: gogol group resume %s --new-run", g.ID)
		switch {
		case r == nil:
			err = refusef("run %s of member %s has no recorded result", runID, member.ID)
		case r.Marks.Any():
			err = refusef("the result of run %s of member %s is marked %s, and a mark lasts as long as its run: resuming cannot make it done; %s",
				runID, member.ID, r.Marks.String(), way)
		case r.Status == group.StatusSucceeded:
			err = refusef("run %s of member %s succeeded against an earlier result of %s, which has another now: resuming cannot make it done; %s",
				runID, member.ID, strings.Join(group.StaleDeps(g, member.ID), ", "), way)
		default:
			err = gc.Ops().ResumeRun(member, resumeArgs, gc.verbose)
		}
	}
	if err == nil && group.Done(gc.Group(), member.ID) {
		err = gc.advance()
	}
	return gc.finish(err)
}
