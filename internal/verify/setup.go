//go:build unix

package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The trusted setup in verify's temporary worktree: run after a
// clean checkout, before the first check that runs on it, under the
// checks' confinement.

// prepared is what the temporary worktree's current clean checkout has of
// the setup.
type prepared struct {
	// done: a setup ran, or was tried, on this checkout, for lane; why
	// says how it failed, "" when the checkout is prepared.
	done bool
	lane string
	why  string
}

// clean checks sha out clean in the temporary worktree: whatever a setup
// made there is gone.
func (v *verifier) clean(ctx context.Context, sha string) error {
	v.prep = prepared{}
	return v.git.CheckoutClean(ctx, v.tree, sha)
}

// prepare makes the temporary worktree, checked out clean at commit at,
// ready for a check of task: it runs the trusted setup there once, for the
// lane task how names. It returns "" when the checkout is prepared (or
// the trusted workflow has no setup), else why its checks cannot run. A
// checkout prepared for another lane task is made clean and set up anew:
// what a setup makes may depend on the task it is for.
func (v *verifier) prepare(ctx context.Context, task, at string, how rerunAs) string {
	st := v.trusted.Setup
	if st == nil {
		return ""
	}
	if v.prep.done && v.prep.lane == how.lane {
		return v.prep.why
	}
	if v.prep.done {
		if err := v.clean(ctx, at); err != nil {
			return "check out " + short12(at) + ": " + err.Error()
		}
	}
	v.setups++
	base := filepath.Join("logs", fmt.Sprintf("setup.%d", v.setups))
	work := filepath.Join(v.tree, filepath.FromSlash(v.subdir))
	state := v.d.StateDir
	if v.stateRel != "" {
		state = filepath.Join(work, v.stateRel)
	}
	co := SetupCheckout{Root: v.tree, Dir: work, StateDir: state}
	it := Item{Task: task, What: "setup", Candidate: how.candidate}
	where := "at " + short12(at)
	if how.lane != "" {
		where += " for lane task " + how.lane
	}
	fail := func(why string) string {
		it.Kind, it.Detail = KindFailed, where+": "+why
		v.rep.Add(it)
		v.prep = prepared{done: true, lane: how.lane, why: why}
		return why
	}
	var pol *SandboxPolicy
	if v.noSB == "" {
		// As the checks are confined, with the whole checkout writable:
		// a setup started in a subdirectory may prepare the checkout's top.
		pol = &SandboxPolicy{WorkDir: v.tree, StateDir: v.d.StateDir, Git: v.sb.FindGit(ctx, v.tree)}
		write := append([]string{}, v.trusted.SandboxWrite...)
		if cache, err := os.UserCacheDir(); err == nil && cache != "" {
			write = append(write, cache)
		}
		for _, path := range write {
			p, err := v.sb.ExpandHome(path)
			if err != nil {
				return fail("sandbox: " + err.Error())
			}
			pol.Write = append(pol.Write, p)
		}
	}
	start, err := v.setup.Begin(ctx, co, at)
	if err != nil {
		return fail(err.Error())
	}
	res := v.setup.Run(ctx, SetupRequest{
		Setup: st, Checkout: co, RunID: v.run.ID, For: workflow.SetupForVerify, LaneTask: how.lane,
		Environ:    rules.ResolveEnv(st.Env, os.LookupEnv),
		StdoutPath: filepath.Join(v.dir, base+".stdout.log"), StderrPath: filepath.Join(v.dir, base+".stderr.log"),
		Policy: pol,
	}, start)
	took := res.Took.Round(time.Millisecond).String()
	if res.Succeeded {
		it.Kind, it.Now, it.Detail = KindOK, took, where
		v.rep.Add(it)
		v.prep = prepared{done: true, lane: how.lane}
		return ""
	}
	why := res.Error
	if !res.NotStarted {
		why += "  " + base + ".stderr.log"
	}
	it.Now = took
	if res.Changed {
		// The checks did not run, so nothing judged the changed tree; the
		// checkout is put back for what compares it next.
		if err := v.clean(ctx, at); err != nil {
			why += "; check out " + short12(at) + " again: " + err.Error()
		}
	}
	return fail(strings.TrimSpace(why))
}
