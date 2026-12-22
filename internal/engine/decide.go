package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The operator's decisions on a task's assumptions: a file
// per task, checked whole before anything changes and applied as one batch.

// MaxAnswerBytes bounds the answer of a rejection.
const MaxAnswerBytes = 2000

// DecisionsFile is a parsed decisions file: the decisions on the
// assumptions of one attempt of one task.
type DecisionsFile struct {
	// Path names the file in messages.
	Path      string
	Task      string
	Attempt   int
	Decisions []runmodel.AssumptionDecision
}

// ParseDecisionsFile reads a decisions file:
//
//	task: implement-api
//	attempt: 2
//	decisions:
//	  - id: a2.1
//	    decision: accept
//	  - id: a2.2
//	    decision: reject
//	    answer: Return 404 when the record does not exist
//
// Unknown keys, an identifier given twice, a rejection without an answer,
// an acceptance with one and an answer over MaxAnswerBytes are errors.
func ParseDecisionsFile(path string, data []byte) (DecisionsFile, error) {
	var raw struct {
		Task      *string `yaml:"task"`
		Attempt   *int    `yaml:"attempt"`
		Decisions []struct {
			ID       string  `yaml:"id"`
			Decision string  `yaml:"decision"`
			Answer   *string `yaml:"answer"`
		} `yaml:"decisions"`
	}
	bad := func(format string, args ...any) (DecisionsFile, error) {
		return DecisionsFile{}, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...))
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return bad("the file is empty")
		}
		return bad("%s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return bad("more than one YAML document")
	}
	switch {
	case raw.Task == nil || *raw.Task == "":
		return bad("task is required")
	case raw.Attempt == nil:
		return bad("attempt is required")
	case *raw.Attempt < 1:
		return bad("attempt must be 1 or more, got %d", *raw.Attempt)
	case len(raw.Decisions) == 0:
		return bad("decisions is required: one entry for every assumption of the attempt")
	}
	f := DecisionsFile{Path: path, Task: *raw.Task, Attempt: *raw.Attempt}
	seen := map[string]bool{}
	for i, d := range raw.Decisions {
		at := fmt.Sprintf("decisions[%d]", i)
		switch {
		case d.ID == "":
			return bad("%s: id is required", at)
		case seen[d.ID]:
			return bad("%s: %s is decided twice", at, d.ID)
		}
		seen[d.ID] = true
		ad := runmodel.AssumptionDecision{ID: d.ID}
		switch d.Decision {
		case "accept":
			if d.Answer != nil {
				return bad("%s (%s): an answer goes with reject only", at, d.ID)
			}
			ad.Accept = true
		case "reject":
			if d.Answer == nil || strings.TrimSpace(*d.Answer) == "" {
				return bad("%s (%s): reject needs an answer: what the agent is to do instead", at, d.ID)
			}
			ad.Answer = strings.TrimSpace(*d.Answer)
			if strings.ContainsRune(ad.Answer, 0) {
				return bad("%s (%s): the answer holds a NUL character", at, d.ID)
			}
			if len(ad.Answer) > MaxAnswerBytes {
				return bad("%s (%s): the answer is %d bytes, at most %d allowed", at, d.ID, len(ad.Answer), MaxAnswerBytes)
			}
		default:
			return bad("%s (%s): decision must be \"accept\" or \"reject\", got %q", at, d.ID, d.Decision)
		}
		f.Decisions = append(f.Decisions, ad)
	}
	return f, nil
}

// decided is a decisions file checked against the stored state: the
// waiting attempt it decides and its assumptions.
type decided struct {
	file    DecisionsFile
	task    workflow.Task
	attempt runmodel.AttemptRecord
	rows    []runmodel.Assumption // the open assumptions of the attempt
	// ap carries the anchor comparison and the run commit, as for an
	// approval.
	ap *approval
}

func (p *decided) allAccepted() bool {
	for _, d := range p.file.Decisions {
		if !d.Accept {
			return false
		}
	}
	return true
}

// waitText says what a waiting attempt waits for.
func waitText(cause string) string {
	switch cause {
	case runmodel.WaitAssumptions:
		return "a decision on its assumptions"
	case runmodel.WaitAgent:
		return "a person, as its agent asked"
	case runmodel.WaitReview:
		return "a person, as its review did not decide"
	case runmodel.WaitNoVerdict:
		return "a person, as its agent gave no verdict"
	}
	return "a person"
}

// checkAssumptionDecisions checks, before anything changes, the decisions
// that concern tasks under assumption approval: an approval of such a task
// is refused whatever it waits for (D6), and every decisions file must
// decide exactly the open assumptions of its task's waiting attempt and
// keep the task's decisions block within its bound. checkDecisions has
// checked that the tasks exist, wait for a person and are named once.
func (dc *decider) checkAssumptionDecisions(ctx context.Context, runID string, d Decisions, wf *workflow.Workflow) ([]*decided, error) {
	for _, id := range d.Approve {
		t, _ := wf.Task(id)
		if !t.UnderAssumptionApproval() {
			continue
		}
		cause := ""
		if atts, err := dc.store.Attempts(ctx, runID, id); err == nil && len(atts) > 0 {
			cause = atts[len(atts)-1].WaitCause
		}
		ways := fmt.Sprintf("run it again with --retry %s or reject it with --reject %s", id, id)
		if cause == runmodel.WaitAssumptions {
			ways = "decide them with --assumption-decisions FILE, or " + ways
		}
		return nil, fmt.Errorf("--approve %s: the task is under assumption approval and cannot be approved (it waits for %s): an approval would let it succeed without what assumption approval asks for; %s",
			id, waitText(cause), ways)
	}
	var out []*decided
	for _, f := range d.Assumptions {
		at := fmt.Sprintf("--assumption-decisions %s (task %s)", f.Path, f.Task)
		t, _ := wf.Task(f.Task)
		atts, err := dc.store.Attempts(ctx, runID, f.Task)
		if err != nil || len(atts) == 0 {
			return nil, fmt.Errorf("%s: its last attempt cannot be read", at)
		}
		last := atts[len(atts)-1]
		if last.WaitCause != runmodel.WaitAssumptions {
			return nil, fmt.Errorf("%s: the task waits for %s, not for a decision on assumptions; run it again with --retry %s or reject it with --reject %s",
				at, waitText(last.WaitCause), f.Task, f.Task)
		}
		if f.Attempt != last.N {
			return nil, fmt.Errorf("%s: the file decides attempt %d, but the task waits with attempt %d", at, f.Attempt, last.N)
		}
		all, err := dc.store.Assumptions(ctx, runID, f.Task)
		if err != nil {
			return nil, fmt.Errorf("%s: its assumptions cannot be read: %w", at, err)
		}
		p := &decided{file: f, task: t, attempt: last}
		open := map[string]bool{}
		for _, r := range all {
			if r.Attempt == last.N && r.State == runmodel.AssumptionOpen {
				p.rows = append(p.rows, r)
				open[r.ID] = true
			}
		}
		given := map[string]runmodel.AssumptionDecision{}
		for _, dec := range f.Decisions {
			if !open[dec.ID] {
				return nil, fmt.Errorf("%s: %s is not an assumption of attempt %d that waits for a decision (those are %s)",
					at, dec.ID, last.N, strings.Join(sortedKeys(open), ", "))
			}
			given[dec.ID] = dec
		}
		var missing []string
		for _, r := range p.rows {
			if _, ok := given[r.ID]; !ok {
				missing = append(missing, r.ID)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("%s: every assumption of attempt %d needs a decision; none given for %s", at, last.N, strings.Join(missing, ", "))
		}
		// The block later attempts are told, with these decisions in it.
		after := slices.Clone(all)
		for i, r := range after {
			if dec, ok := given[r.ID]; ok && r.Attempt == last.N {
				after[i].State, after[i].Answer = runmodel.AssumptionRejected, dec.Answer
				if dec.Accept {
					after[i].State = runmodel.AssumptionAccepted
				}
			}
		}
		if n := len(decisionsBlock(after)); n > MaxDecisionsBytes {
			return nil, fmt.Errorf("%s: with these decisions the task's operator decisions would take %d bytes, more than the %d a later attempt is given; "+
				"run the task again without deciding (--retry %s) or reject it (--reject %s)", at, n, MaxDecisionsBytes, f.Task, f.Task)
		}
		out = append(out, p)
	}
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// compareDecided compares the current tree with the anchor of every
// decided attempt: decisions on assumptions refer to the tree
// the evidence was given on, and a changed tree refuses them. There is no
// override.
func (dc *decider) compareDecided(ctx context.Context, run runmodel.RunRecord, plans []*decided) error {
	if len(plans) == 0 {
		return nil
	}
	if err := dc.repo.CheckWorkTree(ctx, run.WorkDir); err != nil {
		return fmt.Errorf("%w: --assumption-decisions: %s is not a git work tree, so the tree the decisions refer to cannot be compared: %v",
			ErrBadDecision, run.WorkDir, err)
	}
	cur, err := dc.repo.Scan(ctx, run.WorkDir, dc.stateDir)
	if err != nil {
		return fmt.Errorf("--assumption-decisions: hash the current tree: %w", err)
	}
	for _, p := range plans {
		p.ap = &approval{attempt: p.attempt, current: cur.Hash()}
		if p.attempt.TreeSHA256 == "" {
			return fmt.Errorf("%w: --assumption-decisions %s (task %s): attempt %d recorded no tree hash, so its assumptions cannot be decided; run the task again with --retry %s",
				ErrBadDecision, p.file.Path, p.file.Task, p.attempt.N, p.file.Task)
		}
		if p.ap.current == p.attempt.TreeSHA256 {
			continue
		}
		p.ap.changed = changedPaths(dc.repo, dc.stateDir, run.ID, p.file.Task, p.attempt.N, cur)
		return fmt.Errorf("%w: %s", ErrBadDecision, decidedRefusal(p))
	}
	return nil
}

// decidedRefusal explains decisions refused because the tree changed since
// the evidence of the waiting attempt.
func decidedRefusal(p *decided) string {
	var b strings.Builder
	fmt.Fprintf(&b, "--assumption-decisions %s (task %s) refused: the tree changed since its evidence was given\n", p.file.Path, p.file.Task)
	fmt.Fprintf(&b, "  anchor: tree %s (attempt %d)\n  now:    tree %s\n", p.attempt.TreeSHA256, p.attempt.N, p.ap.current)
	switch n := len(p.ap.changed); {
	case n == 0:
		b.WriteString("  changed paths: unknown (the judged tree was not saved)\n")
	case n <= 10:
		fmt.Fprintf(&b, "  changed paths (%d): %s\n", n, strings.Join(p.ap.changed, ", "))
	default:
		fmt.Fprintf(&b, "  changed paths (%d): %s and %d more\n", n, strings.Join(p.ap.changed[:10], ", "), n-10)
	}
	b.WriteString("Decisions on assumptions refer to the tree the checks and the review saw; they cannot be given for another one.\n")
	fmt.Fprintf(&b, "To run the task again on the current tree: --retry %s", p.file.Task)
	return b.String()
}

// liveProcesses names the tasks of the run with an attempt whose processes
// were left running and may still run: those this resume left (for --fail)
// and those an earlier one did.
func (oc *orphanCheck) liveProcesses(ctx context.Context, runID string, wf *workflow.Workflow, left map[string]int) ([]string, error) {
	var out []string
	for _, t := range wf.Tasks {
		if _, ok := left[t.ID]; ok {
			out = append(out, t.ID)
			continue
		}
		atts, err := oc.store.Attempts(ctx, runID, t.ID)
		if err != nil {
			return nil, fmt.Errorf("task %q: load attempts: %w", t.ID, err)
		}
		for _, a := range atts {
			if !a.LeftRunning || a.PGID == 0 {
				continue
			}
			marker := ""
			if a.ProcMarker != "" {
				marker = filepath.Join(oc.stateDir, a.ProcMarker)
			}
			if oc.procs.Classify(a.PGID, a.ProcStart, marker) != ProcessGone {
				out = append(out, t.ID)
				break
			}
		}
	}
	return out, nil
}

// checkDecided is the check the decisions files of a resume rest on, after
// orphan handling and reconciliation: it refuses while
// a process of the run may still run, and compares the tree with every
// anchor again. A refusal records no decision, and no commit of the
// resume was made before it.
func (dc *decider) checkDecided(ctx context.Context, run runmodel.RunRecord, wf *workflow.Workflow, plans []*decided, left map[string]int) error {
	live, err := dc.orphans.liveProcesses(ctx, run.ID, wf, left)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("%w: --assumption-decisions refused: processes of %s may still be running and could change the tree the decisions refer to; "+
			"stop them (resume with --kill-orphans), then give the decisions again", ErrBadDecision, strings.Join(live, ", "))
	}
	// The comparison the decisions rest on: nothing of the run runs now.
	return dc.compareDecided(ctx, run, plans)
}

// applyDecided makes the run commits of the fully accepted tasks and
// stores every decision of plans, with its task's transition, in one
// transaction. checkDecided has passed.
func (dc *decider) applyDecided(ctx context.Context, run runmodel.RunRecord, d Decisions, plans []*decided, state map[string]*runmodel.TaskRecord) error {
	// Run commits first: a failure here changes nothing in the state. A
	// commit made by a resume that then died is found and recorded now.
	for _, p := range plans {
		if !p.allAccepted() {
			continue
		}
		if err := dc.anchors.commitDecision(ctx, run, p.task, p.ap, "accept-assumptions", "--assumption-decisions "+p.file.Path); err != nil {
			return err
		}
	}
	now := dc.clock.Now()
	var batch []runmodel.AssumptionDecisions
	for _, p := range plans {
		sums := map[string]string{}
		for _, r := range p.rows {
			sums[r.ID] = r.SHA256
		}
		var list []map[string]any
		var rejected []string
		for _, dec := range p.file.Decisions {
			item := map[string]any{"id": dec.ID, "decision": "accept", "sha256": sums[dec.ID]}
			if !dec.Accept {
				item["decision"], item["answer"] = "reject", dec.Answer
				rejected = append(rejected, dec.ID)
			}
			list = append(list, item)
		}
		detail := map[string]any{"attempt": p.attempt.N, "tree_sha256": p.attempt.TreeSHA256, "decisions": list}
		then := runmodel.Transition{RunID: run.ID, TaskID: p.file.Task, From: runmodel.NeedsHuman, To: runmodel.DecidedState(p.file.Decisions), At: now}
		if then.To == runmodel.Succeeded {
			then.Event = "task.assumptions_accepted"
			then.Detail = map[string]any{"reason": "assumptions_accepted", "attempt": p.attempt.N,
				"tree_sha256": p.attempt.TreeSHA256, "accepted": len(list)}
			if sha := p.ap.attempt.CommitSHA; sha != "" {
				then.Detail["commit"], then.Detail["commit_new"] = sha, p.ap.attempt.CommitNew
				then.Attempts.Anchor = &runmodel.AttemptAnchor{N: p.attempt.N, CommitSHA: sha, CommitNew: p.ap.attempt.CommitNew}
			}
		} else {
			// One attempt, as an operator's retry grants it: if it fails,
			// the task fails.
			atts, err := dc.store.Attempts(ctx, run.ID, p.file.Task)
			if err != nil {
				return fmt.Errorf("task %q: load attempts: %w", p.file.Task, err)
			}
			limit := countedAttempts(atts) + 1
			then.Event, then.Task.MaxAttempts, then.Task.ResetRateLimitWait = "task.pending", &limit, true
			then.Detail = map[string]any{"reason": "assumption_rejected", "attempt": p.attempt.N, "rejected": rejected, "max_attempts": limit}
		}
		if d.Reason != "" {
			detail["operator_reason"], then.Detail["operator_reason"] = d.Reason, d.Reason
		}
		batch = append(batch, runmodel.AssumptionDecisions{Decisions: p.file.Decisions, Decided: detail, Then: then})
	}
	if err := dc.store.DecideAssumptions(ctx, batch); err != nil {
		return fmt.Errorf("store the decisions on assumptions: %w", err)
	}
	for _, b := range batch {
		rec := state[b.Then.TaskID]
		rec.State = b.Then.To
		if b.Then.Task.MaxAttempts != nil {
			rec.MaxAttempts = b.Then.Task.MaxAttempts
		}
		dc.log.Info("assumptions decided", "run", run.ID, "task", b.Then.TaskID, "state", b.Then.To)
	}
	return nil
}
