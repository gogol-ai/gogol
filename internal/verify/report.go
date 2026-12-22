package verify

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Contribution is what an item does to the verdict.
type Contribution int

// Contributions, in increasing weight.
const (
	Neutral      Contribution = iota
	Unverifiable              // cannot verify: exit 2 unless something mismatches
	Mismatch                  // the record and the recomputation disagree: exit 1
)

// Result kinds of a re-run check and of the other rows.
const (
	KindReproduced    = "reproduced"
	KindDiverged      = "diverged"
	KindFailNowPasses = "recorded fail now passes"
	KindExitDiffers   = "exit code differs"
	KindFlaky         = "flaky"
	KindCouldNotRun   = "could not run"
	// KindCouldNotRunSetup: the checkout the check would run on could not
	// be prepared by the trusted setup.
	KindCouldNotRunSetup = "could not run (setup)"
	// KindFailed is a setup that did not prepare its checkout; the checks
	// it kept from running carry the verdict.
	KindFailed       = "failed"
	KindNotRecorded  = "not recorded"
	KindViolation    = "violation"
	KindUnattributed = "unattributed"
	KindHeld         = "held"
	KindMismatch     = "mismatch"
	KindNote         = "note"
	KindOK           = "ok"
	KindPermBits     = "reproduced (permission bits differ)"
	KindCannotVerify = "cannot verify"
)

// Count keys of the verdict line and the run.verified event
// (runmodel.VerifyCountKeys).
const (
	CountReproduced    = "reproduced"
	CountDiverged      = "diverged"
	CountFailNowPasses = "recorded_fail_now_passes"
	CountExitDiffers   = "exit_code_differs"
	CountFlaky         = "flaky"
	CountCouldNotRun   = "could_not_run"
	CountViolations    = "violations"
	CountUnattributed  = "unattributed"
	CountTree          = "tree_mismatches"
	CountRecord        = "record_mismatches"
	CountDefinition    = "definition_mismatches"
)

// Item is one row of the report.
type Item struct {
	Task     string // "" for a run-level row
	What     string // "check vet", "boundary", "commit 3f2a9c1d0b7e", "review", "record", "definition", ...
	Recorded string
	Now      string
	Kind     string
	Detail   string
	Contrib  Contribution
	Count    string // the count key it adds to, "" for none
	// Candidate: a check re-run on a landing's candidate,
	// counted apart from the run's own. Timeout: a check that could not
	// run because it timed out.
	Candidate bool
	Timeout   bool
}

// Report is the result of a verification.
type Report struct {
	RunID     string
	RunStatus runmodel.RunStatus
	Task      string // the --task filter
	// Order is the order of tasks in the table; run-level rows come first.
	Order  []string
	Header []string
	Items  []Item
	Notes  []string
	// Appended: a run.verified event was appended; JournalLine is then the
	// new head line.
	Appended    bool
	JournalLine string
	// Snapshot is the short id of the snapshot of the run's uncommitted
	// worktree that was the target, "" for none.
	Snapshot string
	// Candidate is the short id of a landing's candidate whose checks were
	// re-run, "" for none.
	Candidate string
	// EventHash is the hash of the run.verified event appended, "" if
	// none was.
	EventHash string
	// Replayed: the run was replayed from a cassette; the
	// verdict line says so.
	Replayed bool
}

// Add appends items.
func (r *Report) Add(items ...Item) { r.Items = append(r.Items, items...) }

// Note appends a note.
func (r *Report) Note(format string, a ...any) { r.Notes = append(r.Notes, fmt.Sprintf(format, a...)) }

// Result is the verdict: any mismatch, else anything that
// could not be verified, else verified. A gate's candidate checks count.
func (r *Report) Result() string { return r.result(true) }

// RunResult is the verdict of the run's own verification, without a
// gate's candidate checks.
func (r *Report) RunResult() string { return r.result(false) }

func (r *Report) result(candidates bool) string {
	worst := Neutral
	for _, it := range r.Items {
		if candidates || !it.Candidate {
			worst = max(worst, it.Contrib)
		}
	}
	switch worst {
	case Mismatch:
		return runmodel.VerifyMismatch
	case Unverifiable:
		return runmodel.VerifyUnverifiable
	}
	return runmodel.VerifyVerified
}

// Counts counts the run's items per count key, a gate's candidate checks
// left out.
func (r *Report) Counts() map[string]int { return r.counts(false) }

// CandidateCounts counts a gate's candidate checks per count key.
func (r *Report) CandidateCounts() map[string]int { return r.counts(true) }

func (r *Report) counts(candidate bool) map[string]int {
	out := map[string]int{}
	for _, k := range runmodel.VerifyCountKeys {
		out[k] = 0
	}
	for _, it := range r.Items {
		if it.Count != "" && it.Candidate == candidate {
			out[it.Count]++
		}
	}
	return out
}

// Problem is an item that keeps a gate from passing.
type Problem struct {
	Text        string
	Overridable bool
}

// GateVerdict judges a landing's gate: it passes when
// the run's verification is verified and every candidate check is
// neutral; it may be overridden when the run's verification is verified
// and every other candidate check diverged, was flaky or timed out.
// problems lists every item that is not neutral, run-level ones first.
func (r *Report) GateVerdict() (passed, overridable bool, problems []Problem) {
	runOK := r.RunResult() == runmodel.VerifyVerified
	passed, overridable = runOK, runOK
	for _, it := range r.sorted() {
		if it.Contrib == Neutral {
			continue
		}
		ok := it.Candidate && (it.Kind == KindDiverged || it.Kind == KindFlaky || (it.Kind == KindCouldNotRun && it.Timeout))
		passed = false
		if !ok {
			overridable = false
		}
		problems = append(problems, Problem{Text: it.problemText(), Overridable: ok})
	}
	return passed, overridable && !passed, problems
}

// problemText describes an item for a refusal.
func (it Item) problemText() string {
	var b strings.Builder
	if it.Candidate {
		b.WriteString("candidate: ")
	}
	if it.Task != "" {
		fmt.Fprintf(&b, "task %s, ", it.Task)
	}
	b.WriteString(it.What)
	if it.What == "journal" && it.Kind == KindMismatch {
		b.WriteString(": the journal's chain is broken or was rewritten")
	} else {
		b.WriteString(": " + it.Kind)
	}
	if it.Recorded != "" || it.Now != "" {
		fmt.Fprintf(&b, " (recorded %s, now %s)", dash(it.Recorded), dash(it.Now))
	}
	if it.Detail != "" {
		b.WriteString("; " + strings.TrimSpace(it.Detail))
	}
	return b.String()
}

// countWords are the words of the verdict line for each count key.
var countWords = map[string]string{
	CountReproduced: "reproduced", CountDiverged: "diverged", CountFailNowPasses: "recorded fail now passes",
	CountExitDiffers: "exit code differs", CountFlaky: "flaky", CountCouldNotRun: "could not run",
	CountViolations: "violation", CountUnattributed: "unattributed", CountTree: "tree mismatch",
	CountRecord: "record mismatch", CountDefinition: "definition mismatch",
}

// CountsText lists the non-zero counts: "3 reproduced, 1 diverged".
func CountsText(counts map[string]int) string {
	var parts []string
	for _, k := range runmodel.VerifyCountKeys {
		n := counts[k]
		if n == 0 {
			continue
		}
		w := countWords[k]
		if n > 1 && (k == CountViolations || k == CountTree || k == CountRecord || k == CountDefinition) {
			if strings.HasSuffix(w, "h") {
				w += "es"
			} else {
				w += "s"
			}
		}
		parts = append(parts, fmt.Sprintf("%d %s", n, w))
	}
	if len(parts) == 0 {
		return "nothing compared"
	}
	return strings.Join(parts, ", ")
}

// ResultWord is how the verdict line and status name a result.
func ResultWord(result string, line bool) string {
	switch result {
	case runmodel.VerifyMismatch:
		if line {
			return "not verified"
		}
		return "mismatch"
	case runmodel.VerifyUnverifiable:
		return "cannot verify"
	}
	return "verified"
}

// VerdictLine is the last line of the report; " (replayed run)" ends it
// for a replayed run.
func (r *Report) VerdictLine() string {
	if r.Replayed {
		return r.verdictLine() + " (replayed run)"
	}
	return r.verdictLine()
}

func (r *Report) verdictLine() string {
	task := ""
	if r.Task != "" {
		task = ", task " + r.Task
	}
	if r.Candidate != "" {
		return fmt.Sprintf("verify: %s: %s; candidate %s: %s (run %s, land gate)", ResultWord(r.Result(), true), CountsText(r.Counts()),
			r.Candidate, CountsText(r.CandidateCounts()), r.RunStatus)
	}
	if r.Snapshot != "" {
		return fmt.Sprintf("verify: %s at %s, uncommitted: %s (run %s%s)", ResultWord(r.Result(), true), r.Snapshot, CountsText(r.Counts()), r.RunStatus, task)
	}
	return fmt.Sprintf("verify: %s: %s (run %s%s)", ResultWord(r.Result(), true), CountsText(r.Counts()), r.RunStatus, task)
}

// Render writes the report: the header lines, the table, the notes, the
// verdict line and, when an event was appended, the journal line.
func (r *Report) Render(w io.Writer) {
	for _, h := range r.Header {
		fmt.Fprintln(w, h)
	}
	var own, cand []Item
	for _, it := range r.sorted() {
		if it.Candidate {
			cand = append(cand, it)
		} else {
			own = append(own, it)
		}
	}
	table(w, own)
	if r.Candidate != "" {
		fmt.Fprintf(w, "Candidate checks on %s:\n", r.Candidate)
		if len(cand) == 0 {
			fmt.Fprintln(w, "  none (no succeeded task has trusted checks)")
		}
		table(w, cand)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
	fmt.Fprintln(w, r.VerdictLine())
	if r.Appended && r.JournalLine != "" {
		fmt.Fprintln(w, r.JournalLine)
	}
}

// table writes items as the report's table; nothing for none.
func table(w io.Writer, items []Item) {
	if len(items) == 0 {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tITEM\tRECORDED\tNOW\tRESULT")
	for _, it := range items {
		result := it.Kind
		if it.Detail != "" {
			result += "  " + it.Detail
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", dash(it.Task), it.What, dash(it.Recorded), dash(it.Now), result)
	}
	tw.Flush()
}

// sorted is the items with run-level rows first, then each task's rows
// in Order, each in the order they were found.
func (r *Report) sorted() []Item {
	rank := map[string]int{"": 0}
	for i, t := range r.Order {
		if _, ok := rank[t]; !ok {
			rank[t] = i + 1
		}
	}
	out := slices.Clone(r.Items)
	slices.SortStableFunc(out, func(a, b Item) int {
		ra, ok := rank[a.Task]
		if !ok {
			ra = len(r.Order) + 1
		}
		rb, ok := rank[b.Task]
		if !ok {
			rb = len(r.Order) + 1
		}
		return ra - rb
	})
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// short12 abbreviates a hash for the report.
func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
