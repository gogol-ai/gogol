//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func (e *env) groupLand(ctx context.Context, args []string) int {
	c := e.newCommand("group land", true)
	squash := c.fs.Bool("squash", false, "land every member by a squash commit, verified first on the merged tree")
	merge := c.fs.Bool("merge", false, "land every member by a merge commit, verified first on the merged tree")
	noSB := c.fs.Bool("no-sandbox", false, "with --squash or --merge: run the gates' checks unconfined with your privileges; recorded")
	expect := c.fs.String("expect-head", "", "a head of the group's journal saved earlier: must be an event of the verified chain")
	acceptC := c.fs.Bool("accept-changes", false, "not accepted by a group landing")
	acceptU := c.fs.Bool("accept-unverified", false, "not accepted by a group landing")
	reason := c.fs.String("reason", "", "not accepted by a group landing")
	const usage = "group land <group-id> [--squash|--merge] [--no-sandbox] [--expect-head HASH]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: "+format+"\nusage: gogol %s\n", append(a, usage)...)
		return ExitUsage
	}
	switch {
	case *acceptC || *acceptU || *reason != "":
		return usageErr("a group landing takes no override: an override is a decision about one member. Land that member alone with gogol land <run-id> and the override in the member's directory (gogol group status %s names the runs); the group then ends landed_outside_intent", pos[0])
	case *squash && *merge:
		return usageErr("--squash and --merge exclude each other")
	case *noSB && !*squash && !*merge:
		return usageErr("--no-sandbox needs --squash or --merge: a fast-forward runs no gate")
	}
	saved := strings.ToLower(*expect)
	if saved != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			return usageErr("--expect-head needs the full 64-digit hash as printed by group run")
		}
	}
	req := group.LandRequest{Mode: runmodel.LandModeFF, NoSandbox: *noSB}
	if *squash {
		req.Mode = runmodel.LandModeSquash
	} else if *merge {
		req.Mode = runmodel.LandModeMerge
	}
	gc, release, code, ok := e.openGroup(ctx, c, pos[0], true)
	if !ok {
		return code
	}
	defer release()
	if saved != "" {
		es, err := gc.Store.GroupChainEntries(ctx, gc.Group().ID)
		if err != nil {
			return e.fail("%v", err)
		}
		r := journal.Verify(es)
		if _, found := r.Find(saved); !found {
			fmt.Fprintf(e.stderr, "gogol: refused: the journal of group %s does not verify or does not hold the head given with --expect-head; nothing was checked or changed (gogol group journal %s)\n",
				gc.Group().ID, gc.Group().ID)
			return ExitUsage
		}
	}
	if gc.Group().Landing != group.LandingLanded && gc.Group().Landing != group.LandingOutside {
		if err := gc.Ops().Settle(); err != nil {
			return gc.refusedOr(err)
		}
	}
	code, err := group.Land(gc.Land(), req)
	if err != nil {
		var ref *refusal
		if errors.As(err, &ref) {
			fmt.Fprintf(e.stderr, "gogol: refused: %v\n", err)
			return ExitUsage
		}
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitFailure
	}
	if code != group.ExitRefused || gc.Group().Landing != "" {
		gc.printHead()
	}
	return code
}
