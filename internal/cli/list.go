//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// listStatuses are the values of list --status: the stored run statuses and
// landed (a succeeded run that has been landed).
var listStatuses = []string{"running", "succeeded", "failed", "cancelled", "interrupted", "needs_human", "landed"}

// matchesStatus reports whether a run has the status a list --status names;
// it filters on the stored status, not on the label shown.
func matchesStatus(ctx context.Context, s landStore, r runmodel.RunRecord, want string) bool {
	if want == "landed" {
		_, ok := landedOf(ctx, s, r)
		return ok
	}
	return string(r.Status) == want
}

func (e *env) list(ctx context.Context, args []string) int {
	c := e.newCommand("list", false)
	status := c.fs.String("status", "", "show only runs with this status ("+strings.Join(listStatuses, ", ")+")")
	asJSON := c.fs.Bool("json", false, "print one JSON object (schema version 1) instead of the table")
	if _, code, ok := e.args(c, args, 0, "list [--status S] [--json]"); !ok {
		return code
	}
	// An explicit --status is checked even when its value is empty.
	given := false
	c.fs.Visit(func(f *flag.Flag) {
		given = given || f.Name == "status"
	})
	if given && !slices.Contains(listStatuses, *status) {
		fmt.Fprintf(e.stderr, "gogol: unknown status %q; allowed: %s\n", *status, strings.Join(listStatuses, ", "))
		return ExitUsage
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if errors.Is(err, errNoState) {
		if *asJSON {
			return e.printRunListJSON(ctx, nil, "", "")
		}
		if given {
			fmt.Fprintf(e.stdout, "no runs with status %s\n", *status)
			return ExitOK
		}
		fmt.Fprintf(e.stdout, "no runs (%v)\n", err)
		return ExitOK
	}
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	if *asJSON {
		return e.printRunListJSON(ctx, sqliteReader{s}, stateDir, *status)
	}
	runs, err := s.ListRuns(ctx)
	if err != nil {
		return e.fail("%v", err)
	}
	var shown []runmodel.RunRecord
	for _, r := range runs {
		if !given || matchesStatus(ctx, s, r, *status) {
			shown = append(shown, r)
		}
	}
	if len(shown) == 0 {
		if given {
			fmt.Fprintf(e.stdout, "no runs with status %s\n", *status)
		} else {
			fmt.Fprintln(e.stdout, "no runs")
		}
		return ExitOK
	}
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tWORKFLOW\tSTATUS\tSTARTED")
	for _, r := range shown {
		label := runStatusLabel(stateDir, r)
		if l, ok := landedOf(ctx, s, r); ok {
			if l.Mode == runmodel.LandModeFF {
				label += " (landed)"
			} else {
				label += " (landed, " + l.Mode
				if l.Gate != nil && l.Gate.Overridden {
					label += ", gate overridden"
				}
				label += ")"
			}
		}
		if r.Replay != nil {
			label += " (replayed)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.ID, r.Name, label, fmtTime(r.CreatedAt))
	}
	tw.Flush()
	return ExitOK
}
