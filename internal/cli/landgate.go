//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/verify"
)

// landGate wires verify.Gate into a squash or merge landing:
// engine defines the interface and keeps the order, verify keeps every
// check, and neither imports the other's gate code.
type landGate struct{ d verify.Deps }

func (g landGate) Prepare(ctx context.Context, req land.GateRequest) (land.GateSession, error) {
	s, err := verify.Gate(ctx, g.d, verify.GateRequest{RunID: req.RunID, Dir: req.Dir, Workflow: req.Workflow, Mode: req.Mode,
		NoSandbox: req.NoSandbox})
	if err != nil {
		return nil, gateError(err)
	}
	return gateSession{s: s}, nil
}

// gateError turns verify's refusals into refusals of the landing.
func gateError(err error) error {
	var r *verify.Error
	switch {
	case errors.As(err, &r):
		return &land.Refusal{Kind: land.KindGateUnavailable, Msg: "the gate cannot verify the run: " + r.Msg + "; nothing was landed"}
	case errors.Is(err, verify.ErrInterrupted):
		return &land.Refusal{Kind: land.KindInterrupted, Msg: "the gate was interrupted; nothing was landed, committed or recorded"}
	}
	return err
}

type gateSession struct{ s *verify.GateSession }

func (g gateSession) Source() (string, string) { return g.s.Source() }

func (g gateSession) Run(ctx context.Context, candidate, head string) (land.GateResult, error) {
	o, err := g.s.RunGate(ctx, candidate, head)
	if err != nil {
		return land.GateResult{}, gateError(err)
	}
	var b strings.Builder
	o.Report.Render(&b)
	r := land.GateResult{Passed: o.Passed, Overridable: o.Overridable, Result: o.Result, RunResult: o.RunResult,
		Counts: o.Counts, CandidateCounts: o.CandidateCounts, Sandbox: o.Sandbox, SandboxDisabled: o.SandboxDisabled, Report: b.String(), JournalHead: o.EventHash,
		CountsText: fmt.Sprintf("run %s (%s); candidate %s: %s", verify.ResultWord(o.RunResult, false), verify.CountsText(o.Counts),
			short12(candidate), verify.CountsText(o.CandidateCounts))}
	for _, p := range o.Problems {
		r.Problems = append(r.Problems, land.GateProblem{Text: p.Text, Overridable: p.Overridable})
	}
	return r, nil
}

// gateLine is the "Gate:" line of a squash or merge landing.
func gateLine(res land.Result) string {
	g := res.Gate
	prefix := ""
	if res.Overridden {
		prefix = "overridden: "
	}
	where := "branch tip " + short12(res.Source)
	if res.SourceSnapshot != "" {
		where = "snapshot " + short12(res.SourceSnapshot)
	}
	sb := g.Sandbox
	if g.SandboxDisabled {
		sb = "none (--no-sandbox)"
	}
	return fmt.Sprintf("Gate:      %s%s run at %s (%s); candidate %s on %s: %s   Sandbox: %s", prefix, verify.ResultWord(g.RunResult, false), where,
		verify.CountsText(g.Counts), short12(res.GatedCommit), res.Branch, verify.CountsText(g.CandidateCounts), sb)
}

// pushVerifier wires the run-level part of verify.Gate into gogol push: the
// run is verified at its branch tip or at a snapshot of
// its uncommitted worktree, under the lock push holds, and the
// verification is recorded as an ordinary run.verified event.
type pushVerifier struct{ d verify.Deps }

func (p pushVerifier) Prepare(ctx context.Context, req push.VerifyRequest) (push.Session, error) {
	s, err := verify.Gate(ctx, p.d, verify.GateRequest{RunID: req.RunID, Dir: req.Dir, Workflow: req.Workflow,
		NoSandbox: req.NoSandbox, ExpectHead: req.ExpectHead})
	if err != nil {
		return nil, pushVerifyError(err)
	}
	return pushSession{s: s}, nil
}

// pushVerifyError turns verify's refusals into refusals of the push.
func pushVerifyError(err error) error {
	var r *verify.Error
	switch {
	case errors.As(err, &r):
		return &push.Refusal{Kind: push.KindVerifyUnavailable, Msg: "the run cannot be verified: " + r.Msg + "; nothing was pushed"}
	case errors.Is(err, verify.ErrInterrupted):
		return &push.Refusal{Kind: push.KindInterrupted, Msg: "the verification was interrupted; nothing was committed, pushed or recorded"}
	}
	return err
}

type pushSession struct{ s *verify.GateSession }

func (p pushSession) Source() (string, string) { return p.s.Source() }

func (p pushSession) Run(ctx context.Context) (push.Verdict, error) {
	o, err := p.s.RunLevel(ctx)
	if err != nil {
		return push.Verdict{}, pushVerifyError(err)
	}
	var b strings.Builder
	o.Report.Render(&b)
	return push.Verdict{Result: o.Result, Counts: o.Counts, Sandbox: o.Sandbox, SandboxDisabled: o.SandboxDisabled,
		CountsText: verify.ResultWord(o.Result, false) + " (" + verify.CountsText(o.Counts) + ")", Report: b.String(), EventHash: o.EventHash}, nil
}
