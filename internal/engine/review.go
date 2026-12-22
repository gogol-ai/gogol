package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The independent review: after the work of an attempt passed its
// verdict, its result check and every check, a reviewer agent in a fresh
// session judges the change. It is given only gogol's facts about the
// attempt, may not change the tree, and its verdict gates the task like a
// check.

// Bounds of the review block: the diff, and the whole block. The block is
// within runner.MaxReviewBytes, which preparation reserves.
const (
	MaxReviewDiffBytes  = 192 << 10
	MaxReviewBlockBytes = 256 << 10
	// maxReviewPromptBytes bounds the task's prompt (and follow-up) quoted in
	// the block; maxReviewPathsBytes the list of changed paths.
	maxReviewPromptBytes = 32 << 10
	maxReviewPathsBytes  = 16 << 10
)

// Files of a review directory.
const (
	reviewTreeName  = "tree.json"
	reviewBaseName  = "base.json"
	reviewDiffName  = "diff.patch"
	reviewAfterDir  = "after"
	reviewPromptMD  = "prompt.md"
	reviewReplyMD   = "reply.md"
	reviewBlockName = "facts.txt"
)

// reviewDirRel is where an attempt's review keeps the reviewed tree, the
// copies of the files the task changed, the diff and the reviewer's prompt
// and reply, relative to the state directory.
func reviewDirRel(runID, taskID string, attempt int) string {
	return filepath.Join("runs", runID, "review", fmt.Sprintf("%s.%d", taskID, attempt))
}

func reviewLogPaths(runID, taskID string, attempt int) (stdout, stderr string) {
	base := filepath.Join("runs", runID, "logs", fmt.Sprintf("%s.%d.review", taskID, attempt))
	return base + ".stdout.log", base + ".stderr.log"
}

// reviewer is the independent review of one attempt whose work has passed
// its verdict, result check and checks. The attempt's
// verification builds it and run runs its steps in order; its fields carry
// what one step found or decided to the next.
type reviewer struct {
	w *worker
	// ctx is the attempt's: cancelling it stops the reviewer. gctx is for
	// the tree, which is compared and restored whatever ctx says.
	ctx  context.Context
	gctx context.Context
	t    workflow.Task
	req  executor.Request
	// res and v are the attempt's result and verification, which the
	// review judges.
	res *executor.Result
	v   *verification

	start time.Time
	// in is what the review is built from; dirRel the review directory,
	// relative to the state directory, and dir the same absolute; tree the
	// reviewed tree's hash.
	in          *reviewInput
	dirRel, dir string
	tree        string
	// decided are the task's assumption decisions, facts of the review
	// under assumption approval.
	decided []runmodel.Assumption
	// block is the facts sent to the reviewer.
	block string
	// outRel and errRel are the reviewer's logs; rr is what it returned and
	// rec the review's record.
	outRel, errRel string
	rr             executor.Result
	rec            *runmodel.ReviewRecord
}

// run runs the reviewer of the attempt and judges the attempt by it:
//
//   - a pass leaves the attempt as it is, so it goes on to capture;
//   - a fail makes it a failure of class unmet ("review fail: <reason>");
//   - a human, missing or invalid verdict, and a reviewer that did not
//     finish, put the task in NeedsHuman (v.reviewHuman);
//   - a cancelled run cancels the attempt;
//   - any change to the tree during the review is restored and makes the
//     attempt a failure of class violation, whatever the verdict.
func (r *reviewer) run() {
	r.gctx = context.WithoutCancel(r.ctx)
	r.start = r.w.clock.Now()
	if !r.prepare() || !r.writeFacts() {
		return
	}
	r.runReviewer()
	r.record()
	r.judge()
}

// notFinished puts the task in NeedsHuman: the review did not finish.
func (r *reviewer) notFinished(format string, args ...any) {
	r.v.reviewHuman = true
	r.res.Error = "review did not finish: " + fmt.Sprintf(format, args...)
	r.res.FinishedAt = r.w.clock.Now()
}

// prepare records the reviewed tree (prepareInput); false: the review did
// not finish.
func (r *reviewer) prepare() bool {
	w, t, req := r.w, r.t, r.req
	// How long the preparation took is a duration, not a time of the run:
	// it is measured on the monotonic clock, as a snapshot's is.
	began := time.Now()
	in, err := r.prepareInput()
	var bad errBaseCopy
	switch {
	case errors.As(err, &bad):
		r.notFinished("%s", bad.Error())
		return false
	case err != nil:
		r.notFinished("the reviewed tree could not be recorded: %v", err)
		return false
	}
	w.log.Info("review prepared", "run", req.RunID, "task", t.ID, "attempt", req.Attempt,
		"took", time.Since(began), "base_attempt", in.baseAttempt, "changed", len(in.changes),
		"attempt_changed", len(in.own), "diff_bytes", in.diffBytes)
	if in.empty() {
		w.log.Warn("review of an empty diff: the task changed nothing since it started", "run", req.RunID,
			"task", t.ID, "attempt", req.Attempt, "base_attempt", in.baseAttempt)
	}
	r.in = in
	r.dirRel = reviewDirRel(req.RunID, t.ID, req.Attempt)
	r.dir = filepath.Join(w.stateDir, r.dirRel)
	r.tree = in.after.Hash()
	return true
}

// writeFacts reads the task's decisions and writes the facts sent to the
// reviewer; false: the review did not finish.
func (r *reviewer) writeFacts() bool {
	if r.t.UnderAssumptionApproval() {
		// The decisions of the task are facts of the review.
		var err error
		if r.decided, err = r.w.store.Assumptions(r.gctx, r.req.RunID, r.t.ID); err != nil {
			r.notFinished("the task's assumptions could not be read: %v", err)
			return false
		}
	}
	r.block = r.facts()
	// The exact facts sent, also when the reviewer cannot start.
	_ = os.WriteFile(filepath.Join(r.dir, reviewBlockName), []byte(r.block), 0o600)
	return true
}

// runReviewer runs the reviewer agent in a fresh session, in a sandbox
// that may not write the working tree.
func (r *reviewer) runReviewer() {
	w, t, req := r.w, r.t, r.req
	r.outRel, r.errRel = reviewLogPaths(req.RunID, t.ID, req.Attempt)
	rreq := req
	rreq.Config = t.Review.Config
	rreq.Agent.Review = r.block
	rreq.Agent.ContinueSession, rreq.Agent.Feedback, rreq.Agent.SessionCostUSD, rreq.Inputs, rreq.Agent.History, rreq.Agent.Decisions = "", "", nil, nil, "", ""
	rreq.Agent.StallTimeout = 0 // the task's stall_timeout is the work's: a reviewer has no stall detection
	rreq.NotesDir = ""          // no GOGOL_ARTIFACT_DIR: the reviewer has nowhere of gogol's to write
	rreq.ArtifactDir = r.dir
	rreq.Agent.HomeDir = filepath.Join(w.stateDir, homeDirRel(req.RunID, t.ID, roleReviewer))
	rreq.StdoutPath, rreq.StderrPath = filepath.Join(w.stateDir, r.outRel), filepath.Join(w.stateDir, r.errRel)
	if req.Sandbox != nil {
		sb := *req.Sandbox
		sb.ReadOnlyWorkDir = true
		rreq.Sandbox = &sb
	}
	// The review's own meter (live spend stop): its cap is the review's,
	// and while it runs the attempt's figure holds the work's cost.
	rreq.Agent.Spend = attemptSpendFrom(r.ctx).reviewMeter(t, r.res.Agent.CostUSD)
	// rreq.Started is the attempt's: the reviewer's process group is
	// recorded on the attempt, as each check's is.
	r.rr = w.runWith(r.ctx, w.reviewer, t.Review.Timeout, rreq)
}

// record builds the review's record from what the reviewer returned and
// reads its verdict.
func (r *reviewer) record() {
	t, rr, in, dirRel := r.t, r.rr, r.in, r.dirRel
	rec := &runmodel.ReviewRecord{
		Runner: t.Review.Config[workflow.ConfigRunner], Model: t.Review.Config[workflow.ConfigModel],
		Outcome: rr.Outcome, ExitCode: rr.ExitCode, Error: rr.Error, ErrorClass: rr.ErrorClass,
		SessionID: rr.Agent.SessionID, CostUSD: rr.Agent.CostUSD, Usage: rr.Agent.Usage, StartedAt: rr.StartedAt, FinishedAt: rr.FinishedAt,
		TreeSHA256: r.tree, DiffPath: filepath.Join(dirRel, reviewDiffName), DiffBytes: in.diffBytes,
		ChangedPaths: len(in.changes), StdoutPath: r.outRel, StderrPath: r.errRel,
		BaseAttempt: in.baseAttempt, BaseTreeSHA256: in.baseTree, AttemptChangedPaths: len(in.own),
		BetweenChangedPaths: betweenCount(in.between),
		PromptDrift:         rr.Agent.PromptDrift,
		SpendStop:           rr.Agent.SpendStop, LiveMeter: rr.Agent.LiveMeter,
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = r.start
	}
	for name, field := range map[string]*string{reviewPromptMD: &rec.PromptPath, reviewReplyMD: &rec.ReplyPath} {
		if _, err := os.Stat(filepath.Join(r.dir, name)); err == nil {
			*field = filepath.Join(dirRel, name)
		}
	}
	if rec.PromptPath == "" {
		rec.PromptPath = filepath.Join(dirRel, reviewBlockName)
	}
	if rr.Outcome == executor.OutcomeSucceeded {
		var raw json.RawMessage
		rec.Verdict, rec.Reason, _, raw = runmodel.ParseVerdictLine(rr.Agent.Reply)
		if t.UnderAssumptionApproval() && rec.Verdict != runmodel.VerdictMissing && rec.Verdict != runmodel.VerdictInvalid {
			// The reviewer reports by the worker's contract:
			// a pass without a valid list is no valid verdict; with a fail
			// or a human verdict a valid list is a record.
			rep, check := runmodel.ReadAssumptions(raw)
			r.v.reviewAssumptions = rep
			if check != nil && rec.Verdict == runmodel.VerdictPass {
				rec.Verdict, rec.Reason = runmodel.VerdictInvalid, "assumptions: "+check.Reason()
			}
		}
	}
	r.rec = rec
	r.v.review, r.v.reviewTree = rec, in.after
}

// judge restores the tree the reviewer was given and judges the attempt by
// the comparison and the verdict.
func (r *reviewer) judge() {
	w, t, req, res, v, in, rr, rec := r.w, r.t, r.req, r.res, r.v, r.in, r.rr, r.rec
	// Whatever the reviewer did, the tree must be the one it was given.
	vs, err := r.w.repo.Revert(r.gctx, req.WorkDir, w.stateDir, in.after, reviewSource(filepath.Join(r.dir, reviewAfterDir), in.baseDir, in.base, in.after))
	w.log.Info("review compared", "run", req.RunID, "task", t.ID, "attempt", req.Attempt, "violations", len(vs))
	res.FinishedAt = w.clock.Now()
	switch {
	case err != nil:
		res.Outcome, res.Error = executor.OutcomeInfraError,
			"review: comparing the tree after the review failed, so whether the reviewer changed it is unknown: "+err.Error()
	case len(vs) > 0:
		rec.Violations = vs
		if res.Outcome == executor.OutcomeSucceeded {
			res.Outcome = executor.OutcomeFailed
		}
		res.ErrorClass, res.Error = executor.ClassViolation, describeReviewViolations(vs)
	case rr.Outcome == executor.OutcomeCancelled:
		res.Outcome, res.Error = executor.OutcomeCancelled, "cancelled during the review"
	case rr.Outcome != executor.OutcomeSucceeded:
		what := string(rr.Outcome)
		if rr.ErrorClass != "" {
			what += " (" + string(rr.ErrorClass) + ")"
		}
		if rr.Outcome == executor.OutcomeTimeout {
			what += " after " + t.Review.Timeout.String()
		} else if rr.Error != "" {
			what += ": " + rr.Error
		}
		r.notFinished("%s", what)
	default:
		switch rec.Verdict {
		case runmodel.VerdictPass:
		case runmodel.VerdictFail:
			res.ErrorClass, res.Error = executor.ClassUnmet, "review fail"
			if rec.Reason != "" {
				res.Error += ": " + rec.Reason
			}
			v.unmet = true
		case runmodel.VerdictHuman:
			v.reviewHuman = true
			res.Error = "review asks for a person"
			if rec.Reason != "" {
				res.Error = "review: " + rec.Reason
			}
		case runmodel.VerdictInvalid:
			v.reviewHuman, res.Error = true, "review verdict invalid"
			if rec.Reason != "" {
				res.Error += ": " + rec.Reason
			}
		default:
			v.reviewHuman, res.Error = true, "review gave no verdict"
		}
	}
}

// describeReviewViolations is the error of an attempt whose reviewer
// changed the tree it was given.
func describeReviewViolations(vs []snapshot.Violation) string {
	paths := make([]string, 0, len(vs))
	restored := 0
	for _, v := range vs {
		paths = append(paths, v.Path)
		if v.Restored {
			restored++
		}
	}
	const show = 5
	more := ""
	if len(paths) > show {
		more = fmt.Sprintf(" and %d more", len(paths)-show)
		paths = paths[:show]
	}
	return fmt.Sprintf("review violation: the reviewer changed %d path(s) of the tree it was given (%d restored): %s%s",
		len(vs), restored, strings.Join(paths, ", "), more)
}

// recoverReview compares the working tree of an interrupted attempt with
// the tree its reviewer was given, if the attempt got that far, and
// restores any change. found is false when the attempt recorded no
// reviewed tree; rec is the review record to store when the tree changed.
func (sv *salvager) recoverReview(ctx context.Context, runID, workDir string, t workflow.Task, attempt int) (rec *runmodel.ReviewRecord, found bool, err error) {
	dirRel := reviewDirRel(runID, t.ID, attempt)
	after, err := sv.repo.LoadSnapshot(filepath.Join(sv.stateDir, dirRel, reviewTreeName))
	if errors.Is(err, snapshot.ErrNoSnapshot) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	own, err := sv.repo.LoadSnapshotDir(filepath.Join(sv.stateDir, guardDirRel(runID, t.ID, attempt)))
	if err != nil {
		return nil, true, fmt.Errorf("snapshot of the tree before the work: %w", err)
	}
	// The copies the review recorded: against its base, or, for a
	// review directory of an older binary without base.json, against the
	// attempt's own snapshot, which that binary diffed against.
	base, baseAttempt := own, attempt
	var bf reviewBaseFile
	data, err := os.ReadFile(filepath.Join(sv.stateDir, dirRel, reviewBaseName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// An older binary's review directory: no base.
	case err != nil:
		return nil, true, fmt.Errorf("diff base of the review: %w", err)
	default:
		if err := json.Unmarshal(data, &bf); err != nil || bf.BaseAttempt < 1 || bf.BaseAttempt > attempt {
			return nil, true, fmt.Errorf("diff base of the review: unreadable %s", reviewBaseName)
		}
		baseAttempt = bf.BaseAttempt
		if baseAttempt != attempt {
			if base, err = sv.repo.LoadSnapshotDir(filepath.Join(sv.stateDir, guardDirRel(runID, t.ID, baseAttempt))); err != nil {
				return nil, true, fmt.Errorf("snapshot of the tree at the start of the task: %w", err)
			}
		}
	}
	baseDir := filepath.Join(sv.stateDir, guardDirRel(runID, t.ID, baseAttempt))
	vs, err := sv.repo.Revert(ctx, workDir, sv.stateDir, after, reviewSource(filepath.Join(sv.stateDir, dirRel, reviewAfterDir), baseDir, base, after))
	if err != nil {
		return nil, true, fmt.Errorf("compare the working tree with the tree the reviewer was given: %w", err)
	}
	if len(vs) == 0 {
		return nil, true, nil
	}
	outRel, errRel := reviewLogPaths(runID, t.ID, attempt)
	rec = &runmodel.ReviewRecord{
		Runner: t.Review.Config[workflow.ConfigRunner], Model: t.Review.Config[workflow.ConfigModel],
		Outcome: executor.OutcomeUnknown, Error: "orchestrator terminated during the review",
		StartedAt: sv.clock.Now(), TreeSHA256: after.Hash(), DiffPath: filepath.Join(dirRel, reviewDiffName),
		ChangedPaths: len(snapshot.Changes(base, after)), StdoutPath: outRel, StderrPath: errRel,
		PromptPath: filepath.Join(dirRel, reviewBlockName), Violations: vs,
	}
	if bf.BaseAttempt > 0 {
		rec.BaseAttempt, rec.BaseTreeSHA256 = bf.BaseAttempt, bf.BaseTreeSHA256
		rec.AttemptChangedPaths, rec.BetweenChangedPaths = len(snapshot.Changes(own, after)), betweenCount(bf.Between)
	}
	if st, err := os.Stat(filepath.Join(sv.stateDir, rec.DiffPath)); err == nil {
		rec.DiffBytes = st.Size()
	}
	if st, err := os.Stat(filepath.Join(sv.stateDir, dirRel, reviewTreeName)); err == nil {
		rec.StartedAt = st.ModTime()
	}
	return rec, true, nil
}
