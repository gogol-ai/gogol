//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// reportCmd is "report <run-id> [--format markdown]": a summary of a run for
// a reviewer, from the stored records only. It runs no check and no git
// command and adds nothing to the records. 0 printed, 1 printed but the
// journal chain is broken, 2 nothing printed.
func (e *env) reportCmd(ctx context.Context, args []string) int {
	c := e.newCommand("report", false)
	format := c.fs.String("format", "markdown", "output format (only markdown)")
	const usage = "report <run-id> [--format markdown]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	if *format != "markdown" {
		fmt.Fprintf(e.stderr, "gogol: unknown format %q; the only format is markdown\nusage: gogol %s\n", *format, usage)
		return ExitUsage
	}
	cannot := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		return ExitUsage
	}
	s, _, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return cannot("%v", err)
	}
	defer s.Close()
	id := pos[0]
	// Every record of the report, the journal head included, from one
	// snapshot of the database: a run, resume, verify or land writing
	// meanwhile cannot pair a head with an older state of the tasks.
	var r *runReport
	err = sqliteReader{s}.InSnapshot(ctx, func(v runReader) error {
		var err error
		r, err = gatherReport(ctx, v, id)
		return err
	})
	if errors.Is(err, runmodel.ErrNotFound) {
		return cannot("run %q is not recorded", id)
	} else if err != nil {
		return cannot("report run %s: %v", id, err)
	}
	// Rendered whole before anything is printed: a failure prints nothing.
	var b strings.Builder
	r.markdown(&b)
	if _, err := io.WriteString(e.stdout, b.String()); err != nil {
		fmt.Fprintf(e.stderr, "gogol: the report of run %s could not be written: %v\n", id, err)
		return ExitFailure
	}
	if r.chain.Break != nil {
		fmt.Fprintf(e.stderr, "gogol: journal of run %s is broken at %s; check with gogol journal %s\n", id, r.chain.Break, id)
		return ExitFailure
	}
	return ExitOK
}

// runReport is what a report shows, read from the store.
type runReport struct {
	run      runmodel.RunRecord
	wf       workflow.Workflow
	tasks    map[string]runmodel.TaskRecord
	atts     map[string][]runmodel.AttemptRecord
	checks   map[string][]runmodel.CheckRecord // of the last finished attempt
	events   []runmodel.EventRecord
	landed   *runmodel.Landed
	verified *runmodel.Verified
	chain    journal.Report
}

// reportRead is a test seam: called after the tasks are read and before
// the journal is.
var reportRead func(runID string)

// gatherReport reads a run's report from s, which should be a read
// snapshot (runReader.InSnapshot). The landing and the verification
// come from the same events as the journal head.
func gatherReport(ctx context.Context, s runReader, id string) (*runReport, error) {
	run, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	r := &runReport{run: run, tasks: map[string]runmodel.TaskRecord{},
		atts: map[string][]runmodel.AttemptRecord{}, checks: map[string][]runmodel.CheckRecord{}}
	if err := json.Unmarshal(run.Snapshot, &r.wf); err != nil {
		return nil, fmt.Errorf("decode workflow snapshot: %w", err)
	}
	trs, err := s.TaskRuns(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range trs {
		r.tasks[t.TaskID] = t
		atts, err := s.Attempts(ctx, run.ID, t.TaskID)
		if err != nil {
			return nil, err
		}
		r.atts[t.TaskID] = atts
		if last := lastFinished(atts); last != nil {
			if r.checks[t.TaskID], err = s.Checks(ctx, last.ID); err != nil {
				return nil, err
			}
		}
	}
	if reportRead != nil {
		reportRead(run.ID)
	}
	if r.events, err = s.Events(ctx, run.ID); err != nil {
		return nil, err
	}
	for _, ev := range r.events {
		switch ev.Type {
		case runmodel.EventVerified:
			if v, err := runmodel.ParseVerified(ev); err == nil {
				r.verified = &v
			}
		case runmodel.EventLanded:
			if l, err := runmodel.ParseLanded(ev); err == nil && run.Status == runmodel.RunSucceeded && run.Worktree != nil {
				r.landed = &l
			}
		}
	}
	es, err := s.ChainEntries(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("read the journal: %w", err)
	}
	r.chain = journal.Verify(es)
	return r, nil
}

// lastFinished is a task's last attempt that has an outcome, nil if none.
func lastFinished(atts []runmodel.AttemptRecord) *runmodel.AttemptRecord {
	for i := len(atts) - 1; i >= 0; i-- {
		if atts[i].Outcome != "" {
			return &atts[i]
		}
	}
	return nil
}

// fmtUTC is the time format of a report: UTC, so that the same records give
// the same report wherever it is printed.
func fmtUTC(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") + " UTC" }

// mdText makes text gogol did not write (an operator's reason, a branch
// name) safe in Markdown: one line, clipped to n runes, control characters
// shown escaped, and every ASCII punctuation character backslash-escaped, so
// that it cannot open a link, an image, HTML, a mention or a table cell.
func mdText(s string, n int) string {
	s = clipText(printable(strings.Join(strings.Fields(s), " ")), n)
	var b strings.Builder
	for _, r := range s {
		if r < 0x80 && strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// mdSafe escapes the characters with a meaning in Markdown in text gogol
// wrote itself ("~$0.03", "≥ $1.00 (...)"), keeping it readable as text.
func mdSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("\\`*_~|<>[]", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// mdCode is a code span for an identifier or a hash; text that could end
// the span is escaped instead.
func mdCode(s string) string {
	if s == "" || strings.ContainsAny(s, "`\n\r") {
		return mdText(s, 200)
	}
	return "`" + s + "`"
}

// reasonMax is how much of an operator's reason a report shows.
const reasonMax = 500

func (r *runReport) markdown(w *strings.Builder) {
	run := r.run
	fmt.Fprintf(w, "# gogol run %s\n\n", mdCode(run.ID))
	if r.chain.Break != nil {
		fmt.Fprintf(w, "> **Warning:** the journal of this run is broken at %s. Do not rely on this report; check with `gogol journal`.\n\n",
			mdText(r.chain.Break.String(), reasonMax))
	}
	if run.Replay != nil {
		fmt.Fprintf(w, "> Replayed from cassette %s (recorded run %s): no agent ran; costs and tokens are the recording's.\n\n",
			mdCode(run.Replay.Short()), mdCode(run.Replay.SourceRun))
	}
	fmt.Fprintf(w, "- **Workflow:** %s, snapshot sha256 %s\n", mdCode(run.Name), mdCode(run.SHA256))
	fmt.Fprintf(w, "- **Status:** %s\n", mdSafe(string(run.Status)))
	fmt.Fprintf(w, "- **Started:** %s\n", fmtUTC(run.CreatedAt))
	if run.FinishedAt != nil {
		fmt.Fprintf(w, "- **Finished:** %s\n", fmtUTC(*run.FinishedAt))
	}
	if wt := run.Worktree; wt != nil {
		fmt.Fprintf(w, "- **Base commit:** %s\n", mdCode(wt.BaseCommit))
	} else {
		fmt.Fprintf(w, "- **Base commit:** none (the run did not use a worktree)\n")
	}
	fmt.Fprintf(w, "- **Final commit:** %s\n", r.finalCommit())
	if wt := run.Worktree; wt != nil {
		fmt.Fprintf(w, "- **Branch:** %s\n", mdCode(wt.Branch))
	}
	if l := r.landed; l != nil {
		fmt.Fprintf(w, "- **Landed:** %s\n", landedText(*l))
	}

	r.taskSection(w)
	r.checkSection(w)
	r.decisionSection(w)
	r.costSection(w)
	r.journalSection(w)
	fmt.Fprintf(w, "\n---\nGenerated by gogol %s from the run's records.\n", mdSafe(Version))
}

// finalCommit is the run commit of the run's final anchor, the rule land
// and verify use, or why there is none.
func (r *runReport) finalCommit() string {
	ref := runmodel.FinalAnchorOf(r.events, r.atts)
	if ref == nil {
		return "none recorded (no task succeeded on a recorded tree)"
	}
	where := fmt.Sprintf("task %s, attempt %d", mdCode(ref.Task), ref.Attempt)
	for _, a := range r.atts[ref.Task] {
		// An approval that accepted changes anchors a tree the attempt's
		// run commit does not hold.
		if a.N == ref.Attempt && a.CommitSHA != "" && ref.Tree == a.TreeSHA256 {
			return fmt.Sprintf("%s (run commit of %s)", mdCode(a.CommitSHA), where)
		}
	}
	line := fmt.Sprintf("not committed; final tree sha256 %s (%s)", mdCode(ref.Tree), where)
	if a := lastRunCommit(r.wf, r.atts); a != nil {
		line += fmt.Sprintf("; last run commit %s (task %s, attempt %d)", mdCode(a.CommitSHA), mdCode(a.TaskID), a.N)
	}
	return line
}

// lastRunCommit is the attempt with the latest run commit, nil if none.
func lastRunCommit(wf workflow.Workflow, atts map[string][]runmodel.AttemptRecord) *runmodel.AttemptRecord {
	var last *runmodel.AttemptRecord
	for _, def := range wf.Tasks {
		for i, a := range atts[def.ID] {
			if a.CommitSHA == "" || a.FinishedAt == nil {
				continue
			}
			if last == nil || a.FinishedAt.After(*last.FinishedAt) {
				last = &atts[def.ID][i]
			}
		}
	}
	return last
}

func landedText(l runmodel.Landed) string {
	how := []string{nonEmpty(l.Mode, runmodel.LandModeFF)}
	if how[0] == runmodel.LandModeFF {
		how[0] = "fast-forward"
	}
	if l.Mode != "" && l.Mode != runmodel.LandModeFF {
		switch {
		case l.Gate == nil:
			how = append(how, "gate not recorded")
		case l.Gate.Overridden:
			how = append(how, "gate overridden")
		default:
			how = append(how, "gate verified")
		}
	}
	if l.LandCommit != "" {
		how = append(how, "land commit "+mdCode(l.LandCommit))
	}
	if l.AlreadyContained {
		how = append(how, "already contained")
	}
	return fmt.Sprintf("into %s at %s (%s), %s", mdText(l.Branch, 200), mdCode(l.Commit), strings.Join(how, ", "), fmtUTC(l.At))
}

func (r *runReport) taskSection(w *strings.Builder) {
	// Checks, Verdict and Review are those of the last finished attempt,
	// named in "Last finished".
	fmt.Fprintf(w, "\n## Tasks\n\n| Task | Executor | State | Attempts | Last finished | Checks | Verdict | Review | Cost |\n|---|---|---|---|---|---|---|---|---|\n")
	var total costTotal
	for _, def := range r.wf.Tasks {
		t, ok := r.tasks[def.ID]
		if !ok {
			continue
		}
		atts := r.atts[def.ID]
		last := lastFinished(atts)
		attempts := taskAttemptsCell(t.Attempts, def)
		finished, verdict, review, cost := "—", "—", "—", "—"
		if last != nil {
			finished = fmt.Sprintf("attempt %d", last.N)
		}
		if def.Caps().Metered {
			attempts = agentAttemptsCell(atts, def)
			if c := total.add(atts); c != "" {
				cost = mdSafe(c)
			}
			if last != nil && last.Verdict != "" {
				verdict = mdText(string(last.Verdict), 40)
			}
		}
		if last != nil && last.Review != nil {
			review = "did not finish"
			if v := last.Review.Verdict; v != "" {
				review = mdText(string(v), 40)
			}
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", mdCode(def.ID), mdText(string(def.Executor), 40),
			mdSafe(string(t.State)), mdSafe(attempts), finished, r.checksCell(def), verdict, review, cost)
	}
}

// checksCell is a task's checks that passed on its last finished attempt,
// out of those it declares.
func (r *runReport) checksCell(def workflow.Task) string {
	if len(def.Checks) == 0 {
		return "—"
	}
	cs := r.checks[def.ID]
	if len(cs) == 0 {
		return "not run"
	}
	passed := 0
	for _, c := range cs {
		if c.Passed() {
			passed++
		}
	}
	return fmt.Sprintf("%d/%d passed", passed, len(def.Checks))
}

func (r *runReport) checkSection(w *strings.Builder) {
	fmt.Fprintf(w, "\n## Checks\n\n")
	n := 0
	for _, def := range r.wf.Tasks {
		last := lastFinished(r.atts[def.ID])
		for _, c := range r.checks[def.ID] {
			if n == 0 {
				fmt.Fprintf(w, "| Task | Attempt | Check | Result | Exit |\n|---|---|---|---|---|\n")
			}
			n++
			exit := "—"
			if c.ExitCode != nil {
				exit = fmt.Sprint(*c.ExitCode)
			}
			result := "passed"
			if !c.Passed() {
				result = mdSafe(string(c.Outcome))
			}
			fmt.Fprintf(w, "| %s | %d | %s | %s | %s |\n", mdCode(def.ID), last.N, mdText(c.Name, 100), result, exit)
		}
	}
	if n == 0 {
		fmt.Fprintf(w, "No check ran on the tasks' last attempts.\n")
	}
	fmt.Fprintln(w)
	v := r.verified
	if v == nil {
		fmt.Fprintf(w, "Not verified: no `gogol verify` and no gated landing is recorded. Re-run the checks with `gogol verify %s`.\n", r.run.ID)
		return
	}
	target := "no target"
	if v.Target != "" {
		target = mdCode(v.Target)
		if src := map[string]string{"at": "a commit given with --at", "snapshot": "uncommitted snapshot", "branch": "branch tip",
			"landed": "landed commit", "candidate": "land gate candidate"}[v.TargetSource]; src != "" {
			target += " (" + src + ")"
		}
	}
	what := mdSafe(verify.CountsText(v.Counts))
	if v.Task != "" {
		what += ", task " + mdCode(v.Task)
	}
	if v.TargetSource == "candidate" {
		what += "; candidate: " + mdSafe(verify.CountsText(v.CandidateCounts))
	}
	switch {
	case v.SandboxDisabled:
		what += "; checks unsandboxed (--no-sandbox)"
	case v.Sandbox == "none":
		what += "; checks unsandboxed: no sandbox available"
	}
	fmt.Fprintf(w, "Latest verification: **%s** at %s: %s, %s.\n", verify.ResultWord(v.Result, false), target, what, fmtUTC(v.At))
}

// decision is one operator decision recorded in the journal.
type decision struct {
	at         time.Time
	task, what string
	reason     string
}

// operatorDecisions lists the operator's decisions in journal order:
// resume's --approve, --reject, --retry and --fail, decisions on
// assumptions, raised run limits, and a landing with an override.
func operatorDecisions(evs []runmodel.EventRecord) []decision {
	type limit struct {
		Old *float64 `json:"old"`
		New float64  `json:"new"`
	}
	var out []decision
	for _, ev := range evs {
		var p struct {
			Reason             string   `json:"reason"`
			OperatorReason     string   `json:"operator_reason"`
			Overrides          string   `json:"overrides_verdict"`
			AcceptedChanges    bool     `json:"accepted_changes"`
			AcceptedUnverified *bool    `json:"accepted_unverified"`
			Attempt            *int     `json:"attempt"`
			MaxSpend           *limit   `json:"max_spend_usd"`
			MaxRuns            *limit   `json:"max_agent_runs"`
			Rejected           []string `json:"rejected"`
			Decisions          []struct {
				Decision string `json:"decision"`
			} `json:"decisions"`
		}
		if json.Unmarshal([]byte(ev.Payload), &p) != nil {
			continue
		}
		d := decision{at: ev.At, task: ev.TaskID, reason: p.OperatorReason}
		over := ""
		if p.Overrides != "" {
			over = " over verdict " + mdText(p.Overrides, 40)
		}
		switch {
		case ev.Type == "task.assumptions_decided":
			acc, rej := 0, 0
			for _, x := range p.Decisions {
				if x.Decision == "accept" {
					acc++
				} else {
					rej++
				}
			}
			d.what = fmt.Sprintf("decided assumptions: %d accepted, %d rejected", acc, rej)
			if p.Attempt != nil {
				d.what += fmt.Sprintf(" (attempt %d)", *p.Attempt)
			}
		case ev.Type == "run.limits":
			var parts []string
			if l := p.MaxSpend; l != nil {
				parts = append(parts, "max spend "+limitText(l.Old, money)+" → "+money(l.New))
			}
			if l := p.MaxRuns; l != nil {
				runs := func(v float64) string { return fmt.Sprint(int64(v)) }
				parts = append(parts, "agent runs "+limitText(l.Old, runs)+" → "+runs(l.New))
			}
			d.what = "set run limits: " + strings.Join(parts, ", ")
		case ev.Type == runmodel.EventLanded:
			var how []string
			if p.AcceptedChanges {
				how = append(how, "--accept-changes")
			}
			if p.AcceptedUnverified != nil && *p.AcceptedUnverified {
				how = append(how, "--accept-unverified")
			}
			if len(how) == 0 {
				continue
			}
			d.what, d.reason = "landed with "+strings.Join(how, " and "), p.Reason
		case p.Reason == "operator_approve":
			d.what = "approved" + over
			if p.AcceptedChanges {
				d.what += ", accepting changes to its tree"
			}
		case p.Reason == "operator_reject":
			d.what = "rejected" + over
		case p.Reason == "operator_retry":
			d.what = "retried (one more attempt)" + over
		case p.Reason == "operator_fail":
			d.what = "failed" + over
		default:
			continue
		}
		out = append(out, d)
	}
	return out
}

// limitText is a limit's former value, "none" when it had none.
func limitText(v *float64, f func(float64) string) string {
	if v == nil {
		return "none"
	}
	return f(*v)
}

func (r *runReport) decisionSection(w *strings.Builder) {
	fmt.Fprintf(w, "\n## Operator decisions\n\n")
	ds := operatorDecisions(r.events)
	if len(ds) == 0 {
		fmt.Fprintf(w, "None recorded.\n")
		return
	}
	fmt.Fprintf(w, "| When | Task | Decision | Reason |\n|---|---|---|---|\n")
	for _, d := range ds {
		task, reason := "—", "—"
		if d.task != "" {
			task = mdCode(d.task)
		}
		if d.reason != "" {
			reason = mdText(d.reason, reasonMax)
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s |\n", fmtUTC(d.at), task, d.what, reason)
	}
}

func (r *runReport) costSection(w *strings.Builder) {
	fmt.Fprintf(w, "\n## Cost\n\n")
	suffix := ""
	if r.run.Replay != nil {
		suffix = mdSafe(replayedCost)
	}
	agentAtts := map[string][]runmodel.AttemptRecord{}
	var total costTotal
	for _, def := range r.wf.Tasks {
		if def.Caps().Metered {
			agentAtts[def.ID] = r.atts[def.ID]
			total.add(r.atts[def.ID])
		}
	}
	if len(agentAtts) == 0 {
		fmt.Fprintf(w, "No agent task: nothing was spent on agents.\n")
	} else {
		fmt.Fprintf(w, "- **Total:** %s%s\n", mdSafe(total.String()), suffix)
		if line := total.tokens.String(); line != "" {
			fmt.Fprintf(w, "- **Tokens:** %s%s\n", mdSafe(line), suffix)
		}
	}
	if line := budgetLine(engine.EffectiveLimits(r.run, &r.wf), engine.BudgetFrom(&r.wf, agentAtts)); line != "" {
		fmt.Fprintf(w, "- **Budget:** %s%s\n", mdSafe(line), suffix)
	}
}

func (r *runReport) journalSection(w *strings.Builder) {
	fmt.Fprintf(w, "\n## Journal\n\n")
	c := r.chain
	switch {
	case c.Break != nil:
		fmt.Fprintf(w, "**Broken** at %s. No head is given for a broken chain; check with `gogol journal %s`.\n",
			mdText(c.Break.String(), reasonMax), r.run.ID)
		return
	case c.Unchained():
		fmt.Fprintf(w, "%s, recorded before journal chaining: there is no head to check.\n", count(c.Total, "event"))
		return
	}
	before := ""
	if c.Old > 0 {
		before = fmt.Sprintf(" (%d recorded before chaining)", c.Old)
	}
	fmt.Fprintf(w, "%s%s, chain verified when this report was made. Head:\n\n`%s`\n\n", count(c.Total, "event"), before, c.Head)
	fmt.Fprintf(w, "To check later that the journal was not rewritten or truncated since:\n\n```sh\ngogol journal %s --expect-head %s\n```\n", r.run.ID, c.Head)
}
