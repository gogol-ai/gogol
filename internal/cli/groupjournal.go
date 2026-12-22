//go:build unix

package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/journal"
)

func (e *env) groupJournal(ctx context.Context, args []string) int {
	c := e.newCommand("group journal", false)
	expect := c.fs.String("expect-head", "", "a head of the group's journal saved earlier (64 hex digits)")
	const usage = "group journal <group-id> [--expect-head HASH]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	saved := strings.ToLower(*expect)
	if saved != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			fmt.Fprintf(e.stderr, "gogol: --expect-head needs the full 64-digit hash as printed by group run\nusage: gogol %s\n", usage)
			return ExitUsage
		}
	}
	gc, release, code, ok := e.openGroup(ctx, c, pos[0], false)
	if !ok {
		return code
	}
	defer release()
	g := gc.Group()
	es, err := gc.Store.GroupChainEntries(ctx, g.ID)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: read the journal of group %s: %v\n", g.ID, err)
		return ExitUsage
	}
	r := journal.Verify(es)
	if r.Break != nil {
		fmt.Fprintf(e.stdout, "group journal broken at %s\n", r.Break)
		return ExitFailure
	}
	if !r.OK() || r.Old != 0 {
		fmt.Fprintf(e.stderr, "gogol: the journal of group %s cannot be checked: it has no chained events\n", g.ID)
		return ExitUsage
	}
	fmt.Fprintf(e.stdout, "ok: group %s, %s, head %s\n", g.ID, count(r.Total, "event"), r.Head)
	failed, cannot := false, false
	if saved != "" {
		if at, found := r.Find(saved); found {
			fmt.Fprintf(e.stdout, "saved head found: event %d of %d\n", at, r.Total)
		} else {
			fmt.Fprintln(e.stdout, "saved head not found in the group's journal: it was rewritten or truncated after you saved it")
			failed = true
		}
	}
	// Every recorded result against the member's own journal.
	type key struct{ member, run string }
	heads := map[key][]string{}
	var order []key
	for _, res := range g.Results {
		k := key{res.Member, res.RunID}
		if _, ok := heads[k]; !ok {
			order = append(order, k)
		}
		heads[k] = append(heads[k], res.JournalHead)
	}
	for _, k := range order {
		m := g.Member(k.member)
		st, err := readMember(ctx, *m, k.run)
		switch {
		case err != nil:
			fmt.Fprintf(e.stdout, "member %s: run %s cannot be checked: %v\n", k.member, k.run, err)
			cannot = true
			continue
		case !st.Exists:
			fmt.Fprintf(e.stdout, "member %s: run %s cannot be checked: it is not in the state of %s (looked in %s)\n", k.member, k.run, m.Dir, st.StateDir)
			cannot = true
			continue
		case st.Journal.Break != nil:
			fmt.Fprintf(e.stdout, "member %s: the journal of run %s is broken at %s\n", k.member, k.run, st.Journal.Break)
			failed = true
			continue
		}
		missing := 0
		for _, h := range heads[k] {
			if _, found := st.Journal.Find(h); !found {
				fmt.Fprintf(e.stdout, "member %s: the journal of run %s does not hold the recorded head %s: it was rewritten or truncated\n", k.member, k.run, h)
				missing++
			}
		}
		if missing > 0 {
			failed = true
			continue
		}
		if latest := g.LatestResult(k.member); latest != nil && latest.RunID == k.run && !latest.Same(st.State) {
			fmt.Fprintf(e.stdout, "member %s: run %s is past its latest recorded result (now %s, head %s); the next group command that changes the group reconciles it\n",
				k.member, k.run, st.Status, st.JournalHead)
			failed = true
			continue
		}
		fmt.Fprintf(e.stdout, "member %s: the journal of run %s verifies and holds %s\n", k.member, k.run, count(len(heads[k]), "recorded head"))
	}
	switch {
	case failed:
		return ExitFailure
	case cannot:
		return ExitUsage
	}
	if saved == "" {
		fmt.Fprintln(e.stdout, "This checks that the journals are consistent; compare the group's head with one you saved (--expect-head) to detect a rewrite or truncation.")
	}
	return ExitOK
}
