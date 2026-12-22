package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Bounds of the failure feedback appended to a follow-up prompt. The total
// equals runner.MaxFeedbackBytes, which preparation reserves for runners
// that pass the prompt as an argument.
const (
	MaxCheckFeedbackBytes = 16 << 10
	MaxFeedbackBytes      = 64 << 10
)

// continues reports whether t continues its agent session across
// iterations: an agent task with a follow-up prompt, never one
// that rolls back, whose attempts start afresh (validation rejects
// the two together, this guards a snapshot it did not produce).
func continues(t workflow.Task) bool {
	_, ok := t.Config[workflow.ConfigFollowupPromptFile]
	return t.Caps().Session && ok && t.Iterations() > 1 && !t.RollsBack()
}

// continuationBase returns the attempt whose session an attempt of
// iteration continues: the last attempt of the previous iteration. ok is
// false in iteration 1 or when there is no such attempt.
func continuationBase(atts []runmodel.AttemptRecord, iteration int) (runmodel.AttemptRecord, bool) {
	if iteration < 2 {
		return runmodel.AttemptRecord{}, false
	}
	for i := len(atts) - 1; i >= 0; i-- {
		if atts[i].Iteration == iteration-1 {
			return atts[i], true
		}
	}
	return runmodel.AttemptRecord{}, false
}

// continuation fills the session to continue, the feedback and the cost
// already counted for that session for an attempt of t in the given
// iteration. It returns an empty session for a fresh start: iteration 1, a
// task without a follow-up, or a previous iteration whose agent reported no
// session.
func (q *requester) continuation(ctx context.Context, runID string, t workflow.Task, iteration int) (session, feedback string, cost *float64, err error) {
	if !continues(t) || iteration < 2 {
		return "", "", nil, nil
	}
	atts, err := q.store.Attempts(ctx, runID, t.ID)
	if err != nil {
		return "", "", nil, err
	}
	for _, a := range atts {
		// An earlier attempt of this iteration was interrupted and undone,
		// or left for the operator: the session went on past
		// what the tree now holds, so the attempt starts afresh with the
		// earlier-attempts block.
		if a.Iteration == iteration && interruptedEligible(a) {
			return "", "", nil, nil
		}
	}
	base, ok := continuationBase(atts, iteration)
	if !ok || base.SessionID == "" {
		return "", "", nil, nil
	}
	checks, err := q.store.Checks(ctx, base.ID)
	if err != nil {
		return "", "", nil, err
	}
	return base.SessionID, q.feedback(base, checks), sessionCost(atts, iteration), nil
}

// sessionCost is the cost counted so far for the session an attempt of
// iteration continues: the sum over the attempts that built it, the last
// attempt of each earlier iteration back to the one that started the
// session. Attempts that failed within an iteration and were retried are
// left out, so the sum never exceeds what the session itself reports. nil
// when a cost in the chain is unknown.
func sessionCost(atts []runmodel.AttemptRecord, iteration int) *float64 {
	base, ok := continuationBase(atts, iteration)
	if !ok || base.SessionID == "" {
		return nil
	}
	var sum float64
	for it := iteration; ; it-- {
		a, ok := continuationBase(atts, it)
		if !ok || a.SessionID != base.SessionID {
			break
		}
		if a.CostUSD == nil {
			return nil
		}
		sum += *a.CostUSD
		if a.ContinuedSession != base.SessionID {
			break // a started the session
		}
	}
	return &sum
}

// feedback states why the attempt base ended its iteration without passing:
// facts from gogol's own records (verdict, result check record, checks) and
// the check logs in the state directory,
// never from the notes directory the agent can write. It holds no
// instruction; the follow-up prompt says what to do with it.
func (q *requester) feedback(base runmodel.AttemptRecord, checks []runmodel.CheckRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--- gogol: why iteration %d did not pass (attempt %d) ---\n", base.Iteration, base.N)
	resultFailed, _ := writeAttemptFacts(&b, base, oneLine, false)
	if len(checks) == 0 {
		writeNoChecks(&b, base, resultFailed)
	}
	const end = "--- end of gogol block ---\n"
	budget := MaxFeedbackBytes - b.Len() - len(end) - 256
	for i, c := range checks {
		var cb strings.Builder
		fmt.Fprintf(&cb, "check %s: %s\n", c.Name, checkStatus(c))
		if !c.Passed() {
			writeCheckCommand(&cb, c, oneLine)
			limit := MaxCheckFeedbackBytes - cb.Len()
			if rest := budget - cb.Len() - 512*(len(checks)-i-1); rest < limit {
				limit = rest
			}
			writeCheckOutput(&cb, q.stateDir, c, limit)
		}
		if cb.Len() > budget {
			fmt.Fprintf(&b, "[further checks left out: the feedback is limited to %d bytes]\n", MaxFeedbackBytes)
			break
		}
		budget -= cb.Len()
		b.WriteString(cb.String())
	}
	b.WriteString(end)
	return b.String()
}

// writeAttemptFacts writes what gogol recorded about how an attempt was
// judged, in the words both of gogol's blocks use (the feedback of a
// continued session, and the earlier-attempts block): the
// verdict and its reason, a failed result check or the stored error that
// stands for it, and the review. line flattens (and may cap) each text
// written by an agent, a reviewer or a check. allReviews: state the
// reviewer's verdict whatever it was; otherwise only a review fail that
// failed the attempt, as the feedback does. It reports whether the result
// failed its check and whether it wrote the stored error.
func writeAttemptFacts(b *strings.Builder, a runmodel.AttemptRecord, line func(string) string, allReviews bool) (resultFailed, wroteError bool) {
	switch {
	case a.Verdict == runmodel.VerdictFail:
		fmt.Fprintf(b, "verdict: fail: %s\n", line(a.VerdictReason))
	case a.Verdict != "":
		fmt.Fprintf(b, "verdict: %s\n", a.Verdict)
	}
	// A result that failed its check: the typed record says what
	// was wrong. The class decides, not the error text.
	resultFailed = a.ErrorClass == executor.ClassSchemaUnmet
	switch {
	case resultFailed && a.AssumptionsCheck != nil:
		// The assumptions list of a pass was missing or invalid:
		// the typed record says what was wrong; the result was not checked.
		resultFailed = false
		fmt.Fprintf(b, "assumptions: %s\n", a.AssumptionsCheck.Reason())
		wroteError = true
	case resultFailed && a.ResultCheck != nil:
		writeResultCheck(b, *a.ResultCheck)
	case resultFailed:
		fmt.Fprintf(b, "error: %s\n", line(a.Error))
		wroteError = true
	case a.ErrorClass == executor.ClassUnmet && strings.HasPrefix(a.Error, "output "):
		// An output file that could not be captured: the stored
		// error says which and why. The one decision still read from the
		// error text; a class of its own would remove it.
		fmt.Fprintf(b, "error: %s\n", line(a.Error))
		wroteError = true
	case a.ErrorClass == executor.ClassUnmet && strings.HasPrefix(a.Error, "result: "):
		// A result failure stored before schema_unmet existed: no record,
		// so its stored error is shown as it was then.
		resultFailed = true
		fmt.Fprintf(b, "error: %s\n", line(a.Error))
		wroteError = true
	}
	// A review fail: every check passed, and the reviewer's reason
	// is the one fact of its reply the worker gets.
	r := a.Review
	failed := r != nil && r.Verdict == runmodel.VerdictFail && a.ErrorClass == executor.ClassUnmet
	if failed || (allReviews && r != nil && r.Verdict != "") {
		reason := string(r.Verdict)
		if r.Reason != "" {
			reason += ": " + line(r.Reason)
		}
		fmt.Fprintf(b, "review: %s\n", reason)
		if failed && r.BaseAttempt > 0 {
			// What that verdict judged.
			fmt.Fprintf(b, "review scope: the reviewer saw the diff of the whole task since it started (attempt %d), not only of attempt %d\n",
				r.BaseAttempt, a.N)
		}
	}
	return resultFailed, wroteError
}

// writeNoChecks states why an attempt has no check recorded.
func writeNoChecks(b *strings.Builder, a runmodel.AttemptRecord, resultFailed bool) {
	switch {
	case a.Verdict == runmodel.VerdictFail:
		b.WriteString("checks: not run (verdict fail)\n")
	case a.AssumptionsCheck != nil:
		b.WriteString("checks: not run (the verdict line had no valid assumptions list)\n")
	case resultFailed:
		b.WriteString("checks: not run (the result check failed)\n")
	default:
		b.WriteString("checks: none recorded\n")
	}
}

// checkStatus is how a check ended, as gogol's blocks state it.
func checkStatus(c runmodel.CheckRecord) string {
	if c.Passed() {
		return "passed"
	}
	switch {
	case c.Outcome == executor.OutcomeTimeout:
		return "timed out"
	case c.Outcome == executor.OutcomeFailed && c.ExitCode != nil:
		return fmt.Sprintf("failed (exit code %d)", *c.ExitCode)
	}
	return string(c.Outcome)
}

// writeCheckCommand writes the command of a check that did not pass and
// its error, if any.
func writeCheckCommand(b *strings.Builder, c runmodel.CheckRecord, line func(string) string) {
	fmt.Fprintf(b, "$ %s\n", line(c.Command))
	if c.Error != "" {
		fmt.Fprintf(b, "error: %s\n", line(c.Error))
	}
}

// writeCheckOutput writes the tail of a check's logs, kept under stateDir,
// within limit bytes: stderr gets at most half, stdout the rest.
func writeCheckOutput(b *strings.Builder, stateDir string, c runmodel.CheckRecord, limit int) {
	out, errOut := checkOutput(stateDir, c.StdoutPath), checkOutput(stateDir, c.StderrPath)
	errLimit := min(len(errOut.text), limit/2)
	outLimit := limit - errLimit
	writeOutput(b, "stdout", c.StdoutPath, out, outLimit)
	writeOutput(b, "stderr", c.StderrPath, errOut, errLimit)
}

// maxViolationLine bounds one violation line of the feedback block.
const maxViolationLine = 512

// writeResultCheck states what the check of a result found: its kind and
// detail, then each violation as "<path>: <rule>" on its own line, each
// flattened (a property name chosen by the agent cannot break the block's
// lines) and capped, stating any cut.
func writeResultCheck(b *strings.Builder, rc runmodel.ResultCheck) {
	fmt.Fprintf(b, "result: %s: %s\n", oneLine(rc.Kind), oneLine(rc.Detail))
	for _, v := range rc.Violations {
		line := "  " + oneLine(v.Path) + ": " + oneLine(v.Rule)
		if len(line) > maxViolationLine {
			cut := maxViolationLine
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = line[:cut] + fmt.Sprintf(" [cut: line over %d bytes]", maxViolationLine)
		}
		b.WriteString(line + "\n")
	}
	if rc.More {
		b.WriteString("[further violations left out]\n")
	}
}

type logText struct {
	text string
	size int // bytes in the log
	err  error
}

func checkOutput(stateDir, rel string) logText {
	if rel == "" {
		return logText{}
	}
	f, err := os.Open(filepath.Join(stateDir, rel))
	if err != nil {
		return logText{err: err}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8<<20))
	if err != nil {
		return logText{err: err}
	}
	size := len(data)
	if st, err := f.Stat(); err == nil {
		size = int(st.Size())
	}
	// NUL cannot travel in an argument; the block may be one.
	text := strings.ReplaceAll(strings.ToValidUTF8(string(data), "\uFFFD"), "\x00", "\uFFFD")
	return logText{text: text, size: size}
}

// writeOutput writes one log of a check, keeping its tail within limit
// bytes and stating any cut.
func writeOutput(b *strings.Builder, name, rel string, l logText, limit int) {
	switch {
	case l.err != nil:
		fmt.Fprintf(b, "[%s: output unavailable: %v]\n", name, l.err)
		return
	case l.text == "":
		return
	}
	text := l.text
	if limit < 0 {
		limit = 0
	}
	if len(text) > limit {
		cut := len(text) - limit
		for cut < len(text) && !utf8.RuneStart(text[cut]) {
			cut++
		}
		fmt.Fprintf(b, "[%s, last %d of %d bytes; full log: %s]\n", name, len(text)-cut, l.size, rel)
		text = text[cut:]
	} else {
		fmt.Fprintf(b, "[%s]\n", name)
	}
	b.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		b.WriteString("\n")
	}
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ToValidUTF8(s, "\uFFFD")), " ")
}
