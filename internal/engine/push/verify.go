package push

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Verifier verifies a run before it is pushed: the
// run-level part of the landing gate, under the run's lock push holds.
// The caller sets it to an adapter over verify.Gate (verify imports engine,
// so nothing below it can call it).
type Verifier interface {
	// Prepare reads, checks and resolves everything up to the target. A
	// *Refusal is returned as a refusal.
	Prepare(ctx context.Context, req VerifyRequest) (Session, error)
}

// VerifyRequest is what a push asks the verifier for.
type VerifyRequest struct {
	RunID      string
	Dir        string // the operator's checkout
	Workflow   string // --workflow FILE
	ExpectHead string // --expect-head
	NoSandbox  bool
}

// Session is a prepared verification.
type Session interface {
	// Source is the commit the verification judges: the branch tip (kind
	// runmodel.VerifySourceBranch) or the snapshot of the run's uncommitted
	// worktree (runmodel.VerifySourceSnapshot).
	Source() (commit, kind string)
	// Run verifies the run at its source and appends run.verified.
	Run(ctx context.Context) (Verdict, error)
}

// Verdict is what a verification found.
type Verdict struct {
	Result          string
	Counts          map[string]int
	Sandbox         string
	SandboxDisabled bool
	// CountsText describes the result and counts in one line; Report is the
	// verification report, printed on a refusal.
	CountsText string
	Report     string
	// EventHash is the hash of the appended run.verified event, "" if none
	// was appended.
	EventHash string
}

// Passed: verified, and recorded.
func (v Verdict) Passed() bool { return v.Result == runmodel.VerifyVerified && v.EventHash != "" }

// verify runs the verification (step 8), which must pass and be recorded.
func (p *pusher) verify() error {
	req, run, dirty, tip := p.req, p.run, p.dirty, p.tip
	wt := run.Worktree
	if req.Verifier == nil {
		return errors.New("no verifier is configured to verify the run before it is pushed")
	}
	sess, err := req.Verifier.Prepare(p.ctx, VerifyRequest{RunID: run.ID, Dir: req.CheckoutDir, Workflow: req.Workflow,
		ExpectHead: req.ExpectHead, NoSandbox: req.NoSandbox})
	if err != nil {
		return err
	}
	src, kind := sess.Source()
	p.src, p.kind = src, kind
	switch {
	case len(dirty) > 0 && kind != runmodel.VerifySourceSnapshot:
		return refuse(KindVerifyUnavailable, "the run's worktree has uncommitted changes (%s), but the verification judges the branch tip, so it cannot judge them; nothing was pushed",
			gitmodel.List(dirty, 10))
	case len(dirty) == 0 && kind != runmodel.VerifySourceBranch:
		return refuse(KindVerifyUnavailable, "the run's worktree is clean, but the verification judges a snapshot %s; nothing was pushed", shortSHA(src))
	case len(dirty) == 0 && src != tip:
		return refuse(KindChangedDuringVerify, "the run's branch %s moved from %s to %s before the verification; nothing was verified or pushed: run %s again",
			wt.Branch, shortSHA(tip), shortSHA(src), pushAgain(req))
	}
	p.at("before-verify")
	verdict, err := sess.Run(p.ctx)
	if err != nil {
		return err
	}
	p.verdict = verdict
	p.res.Verdict = &verdict
	if !verdict.Passed() {
		return unverifiedRefusal(run, verdict)
	}
	p.at("after-verify")
	return nil
}

// bind checks that what is pushed is what was verified (step 9).
func (p *pusher) bind() error {
	ctx, wt, src, req := p.ctx, p.run.Worktree, p.src, p.req
	p.toPush = src
	p.verifiedTip = p.tip
	if p.kind == runmodel.VerifySourceBranch {
		now, err := p.git.Head(ctx, wt.Root, wt.Branch)
		if err != nil {
			return err
		}
		if now != src {
			return refuse(KindChangedDuringVerify, "the run's branch %s moved during the verification: it was verified at %s and is now at %s; nothing was pushed or recorded: run %s again",
				wt.Branch, src, now, pushAgain(req))
		}
		return nil
	}
	parent, err := p.git.RevParse(ctx, wt.Root, src+"^1")
	if err != nil {
		return err
	}
	p.verifiedTip = parent
	if now, err := p.git.Head(ctx, wt.Root, wt.Branch); err != nil {
		return err
	} else if now != p.verifiedTip {
		return refuse(KindChangedDuringVerify, "the run's branch %s moved during the verification: the snapshot %s was verified on %s and the branch is now at %s; nothing was pushed or recorded: run %s again",
			wt.Branch, shortSHA(src), p.verifiedTip, now, pushAgain(req))
	}
	return nil
}

// unverifiedRefusal: the run did not verify, or the verification was not
// recorded. No override.
func unverifiedRefusal(run runmodel.RunRecord, v Verdict) error {
	var b strings.Builder
	if v.Result == runmodel.VerifyVerified {
		fmt.Fprintf(&b, "the run verified (%s), but the verification could not be recorded, so nothing would back the push\n", v.CountsText)
	} else {
		fmt.Fprintf(&b, "the run did not verify: %s\n", v.CountsText)
	}
	if v.Report != "" {
		b.WriteString(strings.TrimRight(v.Report, "\n"))
		b.WriteString("\n")
	}
	b.WriteString("Nothing was committed or pushed. There is no override: to publish the branch unverified, use git push yourself; gogol records nothing of it")
	return refuse(KindUnverified, "%s", b.String())
}
