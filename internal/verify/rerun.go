//go:build unix

package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// checkTasks re-runs each decided task's trusted checks on its judged tree
// (D5, D7, D8).
func (v *verifier) checkTasks(ctx context.Context) error {
	var cands []string
	ran := false
	for _, d := range v.decisions {
		if !v.inTask(d.Task) || v.p.States[d.Task] != runmodel.Succeeded {
			continue
		}
		t, ok := v.trusted.Task(d.Task)
		if !ok {
			continue
		}
		a, ok := v.p.attempt(d.Task, d.Attempt)
		if !ok {
			continue
		}
		rows := v.p.Checks[a.ID]
		if d.Approved && len(rows) == 0 {
			continue // approved by the operator; listed by the records
		}
		if d.Adopted {
			// Adopted by its probe: no attempt finished, so there is no
			// judged tree and nothing to re-run; the probe is not re-run.
			continue
		}
		for _, r := range rows {
			if !hasCheck(t, r.Name) {
				v.rep.Add(Item{Task: d.Task, What: "check " + r.Name, Recorded: checkText(string(r.Outcome), r.ExitCode),
					Kind: KindCouldNotRun, Detail: "no definition in the trusted workflow", Contrib: Unverifiable, Count: CountCouldNotRun})
			}
		}
		if len(t.Checks) == 0 {
			continue
		}
		anchor := Anchor(a)
		where := ""
		if anchor != "" {
			if cands == nil {
				var err error
				if cands, err = v.candidates(ctx); err != nil {
					return err
				}
			}
			list := cands
			if a.CommitSHA != "" && v.git.Contains(ctx, v.top, a.CommitSHA) && v.run.Worktree != nil {
				list = append([]string{a.CommitSHA}, cands...)
			}
			for _, c := range list {
				s, err := v.hash(ctx, c)
				if err != nil {
					return err
				}
				if exact, perm := v.matches(d.Task, a.N, anchor, s); exact || perm {
					where = c
					break
				}
			}
		}
		if where == "" {
			why := "judged tree not committed"
			if v.run.Worktree == nil {
				why = "judged tree not at " + short12(v.target)
			}
			for _, c := range t.Checks {
				v.rep.Add(Item{Task: d.Task, What: "check " + c.Name, Recorded: recordedText(rows, c.Name), Kind: KindCouldNotRun,
					Detail: why, Contrib: Unverifiable, Count: CountCouldNotRun})
			}
			continue
		}
		if err := v.clean(ctx, where); err != nil {
			return err
		}
		ran = true
		for _, c := range t.Checks {
			how := rerunAs{laneBase: v.laneBase(d)}
			if d.Lane() {
				how.lane = d.Task
			}
			if err := v.rerun(ctx, t, a, rows, c, where, how); err != nil {
				return err
			}
		}
	}
	if ran {
		v.rep.Note("a check that forges its own result (a test the work edited to pass) reproduces that result; only protected_files covering what the checks run, re-checked from git as the boundary, catch it")
	}
	return nil
}

func hasCheck(t workflow.Task, name string) bool {
	for _, c := range t.Checks {
		if c.Name == name {
			return true
		}
	}
	return false
}

func recordedText(rows []runmodel.CheckRecord, name string) string {
	for _, r := range rows {
		if r.Name == name {
			return checkText(string(r.Outcome), r.ExitCode)
		}
	}
	return ""
}

// rerunAs says how a check is re-run: a landing's candidate check, reported
// in the candidate section; a merged lane's check
// on its merge candidate, reported as a merge check; and the
// commit GOGOL_LANE_BASE names, "" for none.
type rerunAs struct {
	candidate bool
	merge     bool
	laneBase  string
	// lane is the lane task whose checkout this is (its lane commit or
	// its merge candidate), "" for none: the setup there gets it as
	// GOGOL_LANE_TASK.
	lane string
}

// rerun runs one check once or twice at commit at and reports it.
func (v *verifier) rerun(ctx context.Context, t workflow.Task, a runmodel.AttemptRecord, rows []runmodel.CheckRecord, c workflow.Check, at string, how rerunAs) error {
	candidate := how.candidate
	var rec *runmodel.CheckRecord
	for i := range rows {
		if rows[i].Name == c.Name {
			rec = &rows[i]
		}
	}
	// The checkout is prepared before the first check that runs on it; a
	// checkout that could not be prepared judges nothing.
	if why := v.prepare(ctx, t.ID, at, how); why != "" {
		if interrupted(ctx) {
			return ErrInterrupted
		}
		it := Item{Task: t.ID, What: "check " + c.Name, Kind: KindCouldNotRunSetup, Detail: why,
			Contrib: Unverifiable, Count: CountCouldNotRun, Candidate: candidate}
		if rec != nil {
			it.Recorded = Outcome{Outcome: rec.Outcome, Exit: rec.ExitCode}.Text()
		}
		if how.merge {
			it.What = "merge check " + c.Name
			it.Detail = "candidate " + short12(at) + ": " + it.Detail
		}
		v.rep.Add(it)
		return nil
	}
	first, log1 := v.runOnce(ctx, t, a, c, 1, how)
	if interrupted(ctx) {
		return ErrInterrupted
	}
	it := Item{Task: t.ID, What: "check " + c.Name, Now: first.Text(), Candidate: candidate}
	add := func() {
		if how.merge {
			it.What = "merge check " + c.Name
			if it.Kind != KindReproduced && it.Kind != KindFailNowPasses && it.Kind != KindExitDiffers && it.Kind != KindNotRecorded {
				it.Detail = "candidate " + short12(at) + ": " + it.Detail
			}
		}
		v.rep.Add(it)
	}
	if rec == nil {
		it.Kind, it.Detail = KindNotRecorded, "at "+short12(at)
		if !first.ran() {
			it.Kind, it.Detail, it.Contrib, it.Count = KindCouldNotRun, whyNotRun(first)+"  "+log1, Unverifiable, CountCouldNotRun
			it.Timeout = first.Outcome == executor.OutcomeTimeout
		}
		add()
		return nil
	}
	recorded := Outcome{Outcome: rec.Outcome, Exit: rec.ExitCode}
	it.Recorded = recorded.Text()
	var second *Outcome
	log := log1
	if NeedsRerun(recorded, first) {
		s, log2 := v.runOnce(ctx, t, a, c, 2, how)
		if interrupted(ctx) {
			return ErrInterrupted
		}
		second, log = &s, log2
		it.Now = first.Text() + " / " + s.Text()
	}
	it.Kind, it.Contrib, it.Count = Classify(recorded, first, second)
	switch it.Kind {
	case KindReproduced, KindFailNowPasses, KindExitDiffers:
		it.Detail = "at " + short12(at)
	case KindCouldNotRun:
		o := first
		if first.ran() && second != nil {
			o = *second
		}
		it.Detail = whyNotRun(o) + "  " + log
		it.Timeout = o.Outcome == executor.OutcomeTimeout
	default:
		it.Detail = log
	}
	add()
	return nil
}

// runOnce runs check c of task t (re-run k) in the temporary worktree, as
// D7 says, and returns its outcome and its stderr log relative to verify's
// directory.
func (v *verifier) runOnce(ctx context.Context, t workflow.Task, a runmodel.AttemptRecord, c workflow.Check, k int, how rerunAs) (Outcome, string) {
	if v.d.Hook != nil {
		v.d.Hook("check", t.ID, c.Name)
	}
	notes := filepath.Join(v.dir, "notes", t.ID)
	_ = os.RemoveAll(notes)
	if err := os.MkdirAll(notes, 0o700); err != nil {
		return Outcome{Outcome: executor.OutcomeInfraError, Error: err.Error()}, ""
	}
	req := executor.Request{RunID: v.run.ID, TaskID: t.ID, Attempt: a.N, Iteration: max(a.Iteration, 1),
		WorkDir: filepath.Join(v.tree, filepath.FromSlash(v.subdir)), NotesDir: notes, KillGrace: t.KillGrace,
		Environ: rules.ResolveEnv(t.Env, os.LookupEnv), LaneBase: how.laneBase}
	for _, in := range v.p.Inputs[a.ID] {
		if in.Path != "" {
			req.Inputs = append(req.Inputs, executor.Input{Name: in.Name, Producer: in.Producer, ProducerAttempt: in.ProducerAttempt,
				Kind: in.Kind, Path: in.Path, Size: in.Size})
		}
	}
	if v.noSB == "" {
		write := append([]string{}, v.trusted.SandboxWrite...)
		if cache, err := os.UserCacheDir(); err == nil && cache != "" {
			write = append(write, cache)
		}
		req.Sandbox = &executor.Sandbox{StateDir: v.d.StateDir, Write: write}
	}
	name := fmt.Sprintf("%s.%s.%d", t.ID, c.Name, k)
	switch {
	case how.candidate:
		name = "candidate." + name
	case how.merge:
		name = "merge." + name
	}
	base := filepath.Join("logs", name)
	recs := rules.RunChecksIn(ctx, v.d.Shell, []workflow.Check{c}, req, func(workflow.Check) (string, string) {
		return filepath.Join(v.dir, base+".stdout.log"), filepath.Join(v.dir, base+".stderr.log")
	})
	if len(recs) == 0 {
		return Outcome{Outcome: executor.OutcomeInfraError, Error: "the check did not run"}, ""
	}
	r := recs[0]
	return Outcome{Outcome: r.Outcome, Exit: r.ExitCode, Error: r.Error}, base + ".stderr.log"
}

// checkBoundaries re-checks the write boundary of guarded tasks from git (D9).
func (v *verifier) checkBoundaries(ctx context.Context) error {
	if v.run.Worktree == nil {
		guarded := false
		for _, d := range v.decisions {
			if t, ok := v.trusted.Task(d.Task); ok && t.Guarded() && v.inTask(d.Task) {
				guarded = true
			}
		}
		if guarded {
			v.rep.Note("write boundary not re-checked: a run without a worktree has no base commit to diff from")
		}
		return nil
	}
	var decided []Decision
	for _, d := range v.decisions {
		if v.p.States[d.Task] == runmodel.Succeeded {
			decided = append(decided, d)
		}
	}
	guarded := func(task string) bool {
		t, ok := v.trusted.Task(task)
		return ok && t.Guarded()
	}
	for _, r := range Ranges(v.p.Events, decided, guarded, v.commitOf, v.run.Worktree.BaseCommit, v.target) {
		if !v.inTask(r.Task) {
			continue
		}
		t, _ := v.trusted.Task(r.Task)
		if !v.git.Contains(ctx, v.top, r.From) || !v.git.Contains(ctx, v.top, r.To) {
			v.rep.Add(Item{Task: r.Task, What: "boundary", Kind: KindCannotVerify, Contrib: Unverifiable,
				Detail: fmt.Sprintf("the range %s..%s is not in the repository", short12(r.From), short12(r.To))})
			continue
		}
		changes, err := v.git.DiffRaw(ctx, v.top, r.From, r.To)
		if err != nil {
			return err
		}
		att := Attribute(v.p.Events, r.FromEvent, r.ToEvent, r.Task)
		if r.Lane {
			// The other tasks that ran meanwhile ran in their own
			// worktrees: the range's commits are the lane's own.
			att.Others = nil
		}
		v.rep.Add(Judge(r.Task, snapshot.Rules{Protected: t.ProtectedFiles, Writes: t.Writes}, changes, v.subdir, att)...)
	}
	return nil
}
