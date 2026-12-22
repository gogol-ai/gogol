//go:build unix

package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

// render writes the status of v to w: the run's header and notes, the task
// table, the totals and what an operator can do next.
func (v *statusView) render(w io.Writer) {
	v.renderHeader(w)
	v.renderTable(w)
	v.renderTotals(w)
	v.renderHints(w)
}

func (v *statusView) renderHeader(w io.Writer) {
	fmt.Fprintf(w, "\nRun:      %s\nWorkflow: %s\nStatus:   %s\nStarted:  %s\n",
		v.runID, v.workflow, v.status, fmtTime(v.started))
	if v.finished != nil {
		fmt.Fprintf(w, "Finished: %s\n", fmtTime(*v.finished))
	}
	for _, line := range v.notes {
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w)
}

func (v *statusView) renderTable(w io.Writer) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if v.agents {
		fmt.Fprintln(tw, "TASK\tSTATE\tATTEMPTS\tCOST\tDETAIL")
	} else {
		fmt.Fprintln(tw, "TASK\tSTATE\tATTEMPTS\tDETAIL")
	}
	for _, r := range v.tasks {
		if !v.agents {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.task, r.state, r.attempts, printable(r.detail))
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.task, r.state, r.attempts, r.cost, printable(r.detail))
	}
	tw.Flush()
}

func (v *statusView) renderTotals(w io.Writer) {
	if v.agents {
		// A replayed run's figures are the recording's.
		suffix := ""
		if v.replayed {
			suffix = replayedCost
		}
		fmt.Fprintf(w, "\nCost:     %s%s\n", v.cost, suffix)
		if line := v.cost.tokens.String(); line != "" {
			fmt.Fprintf(w, "Tokens:   %s%s\n", line, suffix)
		}
	}
	if line := budgetLine(v.limits, v.budget); line != "" {
		if v.replayed {
			line += replayedCost
		}
		fmt.Fprintf(w, "Budget:   %s\n", line)
	}
	if len(v.meterWarnings) > 0 {
		fmt.Fprintf(w, "\nWarning: the live spend stop did not cover all spending:\n")
		for _, m := range v.meterWarnings {
			fmt.Fprintf(w, "  %s\n", printable(m))
		}
	}
}

func (v *statusView) renderHints(w io.Writer) {
	runID := v.runID
	refused, limited, stopped := v.refused, v.limited, v.stopped
	if v.replayed {
		// Resuming is refused: no resume hints.
		refused, limited, stopped = nil, nil, nil
	}
	if len(stopped) > 0 {
		fmt.Fprintf(w, "\nStopped by gogol for its spending, at gogol's estimate of it. To continue:\n")
		for _, st := range stopped {
			fmt.Fprintf(w, "  %s\n", stopHint(runID, st.task, st.stop, v.budget, v.excessUSD, st.capUSD))
		}
	}
	if len(refused) > 0 {
		fmt.Fprintf(w, "\nRefused by the run budget (no attempt started). To continue with a higher limit:\n")
		for _, t := range refused {
			fmt.Fprintf(w, "  %s\n", resumeHint(runID, t))
		}
	}
	if len(limited) > 0 {
		fmt.Fprintf(w, "\nFailed for a rate limit. To continue once the limit has reset:\n")
		for _, l := range limited {
			fmt.Fprintf(w, "  gogol resume %s --retry %s   # after %s\n", runID, l.task, fmtWhen(l.reset))
		}
	}
	if len(v.waiting) == 0 {
		return
	}
	fmt.Fprintf(w, "\nWaiting for a person:\n")
	var plain, under, deciding []string
	for _, wt := range v.waiting {
		fmt.Fprintf(w, "  %s\n", printable(wt.line))
		for _, a := range wt.open {
			fmt.Fprintf(w, "    %s %s: %s\n", a.ID, a.Source, printable(a.Decision))
		}
		switch {
		case len(wt.open) > 0:
			deciding = append(deciding, wt.task)
			under = append(under, wt.task)
		case wt.under:
			under = append(under, wt.task)
		default:
			plain = append(plain, wt.task)
		}
	}
	if v.replayed {
		fmt.Fprintf(w, "A replayed run is not resumed; inspect it with gogol logs %s <task>\n", runID)
		return
	}
	fmt.Fprintf(w, "Inspect the work (gogol logs %s <task>), then decide:\n", runID)
	if len(plain) > 0 {
		fmt.Fprintf(w, "  gogol resume %s --approve <task> [--reason TEXT]   # accept it as succeeded\n", runID)
		fmt.Fprintf(w, "  gogol resume %s --reject <task> [--reason TEXT]    # fail it\n", runID)
		fmt.Fprintf(w, "  gogol resume %s --retry <task> [--reason TEXT]     # run it again\n", runID)
	}
	if len(under) > 0 {
		// A task under assumption approval is never approved.
		if len(plain) > 0 {
			fmt.Fprintf(w, "Under assumption approval (%s), a task is not approved:\n", strings.Join(under, ", "))
		}
		if len(deciding) > 0 {
			fmt.Fprintf(w, "  gogol resume %s --assumption-decisions FILE        # accept or reject each assumption (%s); the file is described in docs/recovery.md\n",
				runID, strings.Join(deciding, ", "))
		}
		fmt.Fprintf(w, "  gogol resume %s --reject <task> [--reason TEXT]    # fail it\n", runID)
		fmt.Fprintf(w, "  gogol resume %s --retry <task> [--reason TEXT]     # run it again\n", runID)
	}
}
