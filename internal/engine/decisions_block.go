package engine

import (
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The operator's decisions on a task's assumptions as later attempts are
// told them.

const (
	decisionsHeader = "--- gogol: operator decisions for this task ---"
	decisionsEnd    = "--- end of operator decisions ---"
	// MaxDecisionsBytes bounds the decisions block. It is enforced when
	// decisions are given, so the block is never cut; preparation reserves
	// it for runners that pass the prompt as an argument.
	MaxDecisionsBytes = 32 << 10
)

// writeDecisionLines writes a line per decided assumption of rows, in the
// order given (by attempt, the worker's before the reviewer's), with the
// answer of a rejection under it. Texts are flattened to one line each, so
// nothing an agent or an operator wrote can end the block. It reports
// whether it wrote any.
func writeDecisionLines(b *strings.Builder, rows []runmodel.Assumption) bool {
	any := false
	for _, r := range rows {
		if !r.State.Decided() {
			continue
		}
		any = true
		fmt.Fprintf(b, "%s %s: %s\n", r.State, r.ID, oneLine(r.Decision))
		if r.State == runmodel.AssumptionRejected {
			fmt.Fprintf(b, "  answer: %s\n", oneLine(r.Answer))
		}
	}
	return any
}

// decisionsBlock renders the decisions block of a task from its stored
// assumptions, or "" when none was decided. It says whose decisions these
// are and gives no instruction: what to do with them is the prompt
// author's text.
func decisionsBlock(rows []runmodel.Assumption) string {
	var b strings.Builder
	b.WriteString(decisionsHeader + "\n")
	b.WriteString("The operator of this run decided the assumptions earlier attempts of this task reported.\n")
	if !writeDecisionLines(&b, rows) {
		return ""
	}
	b.WriteString(decisionsEnd + "\n")
	return b.String()
}

// DecisionsBlock is the decisions block in an attempt's prompt as it was
// sent, from its header line through its end line, or "" when the prompt
// has none (for gogol logs).
func DecisionsBlock(prompt string) string {
	i := strings.Index(prompt, decisionsHeader)
	if i < 0 || (i > 0 && prompt[i-1] != '\n') {
		return ""
	}
	rest := prompt[i:]
	j := strings.Index(rest, "\n"+decisionsEnd)
	if j < 0 {
		return ""
	}
	return rest[:j+1+len(decisionsEnd)]
}

// writeReviewAssumptions writes the two sections of a review block that a
// task under assumption approval has: what the worker
// reported in the reviewed attempt, and every decision recorded for the
// task. They are never cut; it returns the bytes written, by which the
// block's bound is raised.
func writeReviewAssumptions(b *strings.Builder, attempt int, reported *runmodel.AssumptionReport, rows []runmodel.Assumption) int {
	start := b.Len()
	b.WriteString("## assumptions the worker reported in this attempt\n")
	if reported == nil || len(reported.Entries) == 0 {
		b.WriteString("none\n")
	} else {
		for i, e := range reported.Entries {
			fmt.Fprintf(b, "%s: %s\n  reason: %s\n  impact: %s\n", runmodel.AssumptionID(runmodel.AssumptionWorker, attempt, i+1),
				oneLine(e.Decision), oneLine(e.Reason), oneLine(e.Impact))
		}
	}
	b.WriteString("## operator decisions recorded for this task\n")
	if !writeDecisionLines(b, rows) {
		b.WriteString("none\n")
	}
	return b.Len() - start
}
