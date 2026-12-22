//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
)

// verifyCmd verifies a run against recomputed evidence: 0
// verified, 1 a mismatch was found, 2 cannot verify.
func (e *env) verifyCmd(ctx context.Context, args []string) int {
	c := e.newCommand("verify", false)
	wf := c.fs.String("workflow", "", "the trusted workflow file (default: the run's workflow file in its base commit)")
	expect := c.fs.String("expect-head", "", "a journal head saved earlier (64 hex digits): must be an event of the verified chain")
	at := c.fs.String("at", "", "verify this commit instead of the run's branch tip (required for a run without a worktree)")
	task := c.fs.String("task", "", "verify only this task")
	noSB := c.fs.Bool("no-sandbox", false, "run the re-run checks unconfined with your privileges, as the run ran them; recorded, not an override")
	const usage = "verify <run-id> [--workflow FILE] [--expect-head HASH] [--at COMMIT] [--task T] [--no-sandbox]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	saved := strings.ToLower(*expect)
	if *expect != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			fmt.Fprintf(e.stderr, "gogol: --expect-head needs the full 64-digit hash as printed by run, resume, land, journal or verify\nusage: gogol %s\n", usage)
			return ExitUsage
		}
	}
	cannot := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: verify: "+format+"\n", a...)
		return ExitUsage
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return cannot("%v", err)
	}
	defer s.Close()
	wd, err := os.Getwd()
	if err != nil {
		return cannot("%v", err)
	}
	id := pos[0]
	rep, err := verify.Verify(ctx, verifyDeps(s, stateDir),
		verify.Request{RunID: id, Dir: wd, Workflow: *wf, ExpectHead: saved, At: *at, Task: *task, NoSandbox: *noSB})
	var refusal *verify.Error
	switch {
	case errors.As(err, &refusal):
		return cannot("%s", refusal.Msg)
	case errors.Is(err, verify.ErrInterrupted):
		return cannot("%v", err)
	case err != nil:
		return cannot("run %s: %v", id, err)
	}
	rep.Render(e.stdout)
	if rep.Appended {
		e.printJournalHead(ctx, s, id)
	}
	switch rep.Result() {
	case runmodel.VerifyVerified:
		return ExitOK
	case runmodel.VerifyMismatch:
		return ExitFailure
	}
	return ExitUsage
}

// verifiedLine describes a run's last verification; "" when
// it was never verified.
func verifiedLine(ctx context.Context, s landStore, run runmodel.RunRecord) string {
	ev, ok, err := s.LastEvent(ctx, run.ID, runmodel.EventVerified)
	if err != nil || !ok {
		return ""
	}
	v, err := runmodel.ParseVerified(ev)
	if err != nil {
		return ""
	}
	return verifiedText(v)
}

// verifiedText is the "Verified:" line of a recorded verification.
func verifiedText(v runmodel.Verified) string {
	what := verify.CountsText(v.Counts)
	if v.Task != "" {
		what += ", task " + v.Task
	}
	target := "-"
	if v.Target != "" {
		target = short12(v.Target)
	}
	switch v.TargetSource {
	case "snapshot":
		target += " (uncommitted snapshot)"
	case "candidate":
		// The gate of a squash or merge landing.
		target += " (land gate candidate)"
		what += "; candidate: " + verify.CountsText(v.CandidateCounts)
	}
	line := fmt.Sprintf("Verified: %s at %s (%s), %s", verify.ResultWord(v.Result, false), target, what, fmtTime(v.At))
	// How the checks ran, from the recorded fact only.
	switch {
	case v.SandboxDisabled:
		line += ", checks ran unconfined (--no-sandbox)"
	case v.Sandbox == "none":
		line += ", checks ran unconfined (no sandbox available)"
	}
	return line
}
