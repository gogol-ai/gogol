//go:build unix

// Package setup runs the workflow's setup command (execution.setup) in a
// checkout gogol made, and holds its two rules.
//
// The checkout rule: the whole checkout, from its root, is hashed before
// and after the command, and any difference fails the setup whatever the
// command's exit status. What a setup makes must be ignored by git, so
// that it never enters a task's evidence, a run commit or a landed tree.
//
// The base rule: every setup starts from the checkout as made. The hash of
// a checkout right after it was made (its base) is recorded with its first
// setup, with a manifest of the files it covers; a later setup there runs
// only on a checkout that still has that hash, and is otherwise refused
// without starting the command, naming the paths that differ. Nothing is
// restored here.
package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// MaxPaths bounds the paths a failed or refused setup names.
const MaxPaths = 10

// The variables a setup gets besides GOGOL_RUN_ID.
const (
	EnvFor      = "GOGOL_SETUP_FOR"
	EnvRepoDir  = "GOGOL_REPO_DIR"
	EnvLaneTask = "GOGOL_LANE_TASK"
)

// Results of a setup.
const (
	OK        = "ok"        // exit status 0, checkout unchanged
	Failed    = "failed"    // another exit status or a signal
	Timeout   = "timeout"   // stopped at execution.setup.timeout
	Changed   = "changed"   // exit status 0, but the checkout changed
	Refused   = "refused"   // not started: the checkout differs from its base
	Cancelled = "cancelled" // stopped with the command that ran it
	Error     = "error"     // could not be started, or the checkout not read
	// Interrupted closes a setup whose orchestrator ended before recording
	// its result.
	Interrupted = "interrupted"
)

// Checkout is one checkout to prepare.
type Checkout struct {
	// Root is the top of the checkout: what is hashed.
	Root string
	// Dir is the working directory inside it, where the command runs: the
	// same subdirectory as the run's tasks.
	Dir string
	// StateDir is gogol's state directory, left out of every hash.
	StateDir string
}

// Base is a checkout as made: the hash of its tree before any setup ran in
// it, the commit it was made from, and where the manifest of that tree is
// kept ("" for a temporary checkout, which is made clean each time).
type Base struct {
	Tree     string
	Commit   string
	Manifest string
}

// Start is a checkout hashed before its setup: its base, taken now or as
// recorded, and whether the setup is refused.
type Start struct {
	Base Base
	// Taken: no base was recorded, so the tree as found is the base.
	Taken bool
	// Refused lists up to MaxPaths paths that differ from the base, each
	// with its change, and RefusedTotal their number; empty when the
	// checkout still is as made.
	Refused      []guard.Change
	RefusedTotal int

	before *guard.Snapshot
	// head is the commit HEAD named before the setup.
	head string
}

// IsRefused reports whether the checkout differs from its base.
func (s Start) IsRefused() bool { return s.RefusedTotal > 0 }

// RefusedPaths are the refused paths without their change.
func (s Start) RefusedPaths() []string { return paths(s.Refused) }

// Begin hashes the checkout before a setup and settles its base. With a
// recorded base the tree must still hash to it; the paths that differ are
// taken from the base's manifest. With none, the tree as found is the
// base: its manifest is written to manifest (unless empty) before Begin
// returns, so that the caller records a base whose files are known.
func Begin(ctx context.Context, c Checkout, recorded *Base, commit, manifest string) (Start, error) {
	head, err := headOf(ctx, c.Root)
	if err != nil {
		return Start{}, fmt.Errorf("read the HEAD of the checkout %s: %w", c.Root, err)
	}
	if recorded == nil {
		snap, err := guard.Scan(ctx, c.Root, c.StateDir)
		if err != nil {
			return Start{}, fmt.Errorf("hash the checkout %s: %w", c.Root, err)
		}
		if manifest != "" {
			if err := os.MkdirAll(filepath.Dir(manifest), 0o700); err != nil {
				return Start{}, fmt.Errorf("write the base manifest: %w", err)
			}
			if err := guard.SaveFile(snap, manifest); err != nil {
				return Start{}, fmt.Errorf("write the base manifest: %w", err)
			}
		}
		return Start{Base: Base{Tree: snap.Hash(), Commit: commit, Manifest: manifest}, Taken: true, before: snap, head: head}, nil
	}
	st := Start{Base: *recorded, head: head}
	var ref *guard.Snapshot
	if recorded.Manifest != "" {
		m, err := guard.LoadFile(recorded.Manifest)
		if err != nil && !errors.Is(err, guard.ErrNoSnapshot) {
			return Start{}, fmt.Errorf("read the base manifest: %w", err)
		}
		// A manifest that does not hash to the recorded base is not its
		// manifest: the paths cannot be named from it.
		if m != nil && m.Hash() == recorded.Tree {
			ref = m
		}
	}
	var snap *guard.Snapshot

	if ref != nil {
		snap, err = guard.ScanAgainst(ctx, c.Root, c.StateDir, ref)
	} else {
		snap, err = guard.Scan(ctx, c.Root, c.StateDir)
	}
	if err != nil {
		return Start{}, fmt.Errorf("hash the checkout %s: %w", c.Root, err)
	}
	st.before = snap
	// A checkout as made has no nested repository that a commit would
	// record otherwise than its HEAD does, so any is a difference from
	// the base.
	found, err := scanLinks(ctx, c.Root)
	if err != nil {
		return Start{}, fmt.Errorf("read the nested repositories of %s: %w", c.Root, err)
	}
	nested := found.differing()
	if recorded.Commit != "" && head != recorded.Commit {
		// The checkout was made at its base commit, and no task ran in it
		// before a setup succeeded: HEAD elsewhere is a difference.
		nested = append([]guard.Change{headMoved(recorded.Commit, head)}, nested...)
	}
	if snap.Hash() == recorded.Tree && len(nested) == 0 {
		return st, nil
	}
	if snap.Hash() == recorded.Tree {
		st.RefusedTotal = len(nested)
		st.Refused = nested[:min(len(nested), MaxPaths)]
		return st, nil
	}
	if ref != nil {
		all := append(guard.Changes(ref, snap), nested...)
		st.RefusedTotal = len(all)
		st.Refused = all[:min(len(all), MaxPaths)]
	}
	if st.RefusedTotal == 0 {
		// The hash differs and no manifest says where.
		st.RefusedTotal = 1
		st.Refused = []guard.Change{{Path: "(the tree's hash differs; its base manifest is missing)", Change: guard.Modified}}
	}
	return st, nil
}

// Refusal is the message of a refused setup: the paths that differ from
// the base, the commit to restore them from, and the commands that do it.
func (s Start) Refusal(root string) string {
	var restore, remove []string
	var named []string
	for _, c := range s.Refused {
		named = append(named, c.Change+" "+c.Path)
		if strings.HasPrefix(c.Path, "(") {
			continue
		}
		if c.Change == guard.Created {
			remove = append(remove, c.Path)
		} else {
			restore = append(restore, c.Path)
		}
	}
	msg := "the checkout is not as it was made, so the setup was not run: " + strings.Join(named, ", ")
	if more := s.RefusedTotal - len(s.Refused); more > 0 {
		msg += fmt.Sprintf(" and %d more", more)
	}
	commit := s.Base.Commit
	if commit == "" {
		commit = "HEAD"
	}
	msg += fmt.Sprintf(" (base commit %s). Gogol does not restore it", shortSHA(commit))
	var cmds []string
	if len(restore) > 0 {
		cmds = append(cmds, "git -C "+quote(root)+" checkout "+commit+" -- "+quoteAll(restore))
	}
	if len(remove) > 0 {
		cmds = append(cmds, "git -C "+quote(root)+" clean -f -- "+quoteAll(remove))
	}
	if len(cmds) > 0 {
		msg += "; put it back with: " + strings.Join(cmds, " && ")
	}
	return msg
}

// Request is one setup to run.
type Request struct {
	Setup    *workflow.Setup
	Checkout Checkout
	RunID    string
	// For is the kind of checkout (workflow.SetupFor*), and LaneTask the
	// lane task it belongs to, "" when none.
	For      string
	LaneTask string
	// RepoDir is the repository's main working tree; when empty it is
	// asked of git in the checkout.
	RepoDir string
	// Environ is the environment the command starts from, before gogol's
	// own variables: the resolved allowlist, or nil to inherit.
	Environ []string
	// StdoutPath and StderrPath receive the command's output.
	StdoutPath, StderrPath string
	// Policy, if non-nil, confines the command with the OS sandbox.
	Policy *sandbox.Policy
	// Started, if non-nil, is called once the command's process group
	// exists and before the command begins; an error keeps it from running.
	Started func(executor.Process) error
	// OnOutput, if non-nil, is called once, when the command first writes
	// to its standard output.
	OnOutput func()
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Result is how a setup ended.
type Result struct {
	// Outcome is one of the result constants.
	Outcome  string
	ExitCode *int
	Started  time.Time
	Finished time.Time
	// Tree is the checkout's hash after the command, when it is the hash
	// before it.
	Tree string
	// Changed lists up to MaxPaths paths the command changed in the
	// checkout, and ChangedTotal their number. A command that failed may
	// have changed the checkout too: Outcome then says how it ended.
	Changed      []guard.Change
	ChangedTotal int
	// Error says why the setup did not succeed; "" for OK.
	Error string
	// NotStarted: the command is known not to have run.
	NotStarted bool
}

// Succeeded reports whether the checkout is prepared.
func (r Result) Succeeded() bool { return r.Outcome == OK }

// Duration is how long the setup took.
func (r Result) Duration() time.Duration { return r.Finished.Sub(r.Started) }

// ChangedPaths are the changed paths without their change.
func (r Result) ChangedPaths() []string { return paths(r.Changed) }

// Run runs the setup in a checkout that Begin found as made, and compares
// the checkout with what Begin hashed. A refused start is not run: the
// result is Refused.
func Run(ctx context.Context, r Request, st Start) Result {
	now := r.Now
	if now == nil {
		now = time.Now
	}
	res := Result{Started: now()}
	end := func(outcome, msg string) Result {
		res.Outcome, res.Error, res.Finished = outcome, msg, now()
		return res
	}
	if st.IsRefused() {
		res.NotStarted = true
		return end(Refused, st.Refusal(r.Checkout.Root))
	}
	if r.Setup == nil || st.before == nil {
		res.NotStarted = true
		return end(Error, "no setup to run")
	}
	repo := r.RepoDir
	if repo == "" {
		var err error
		if repo, err = worktree.MainTree(ctx, r.Checkout.Root); err != nil {
			res.NotStarted = true
			return end(Error, "find the repository's main working tree: "+err.Error())
		}
	}
	base := r.Environ
	if base == nil {
		base = os.Environ()
	}
	// None of the variables of an outer gogol's setup: this one has its own.
	env := slices.DeleteFunc(slices.Clone(base), func(kv string) bool {
		return strings.HasPrefix(kv, EnvFor+"=") || strings.HasPrefix(kv, EnvRepoDir+"=") || strings.HasPrefix(kv, EnvLaneTask+"=")
	})
	env = append(env, EnvFor+"="+r.For, EnvRepoDir+"="+repo)
	if r.LaneTask != "" {
		env = append(env, EnvLaneTask+"="+r.LaneTask)
	}
	for _, p := range []string{r.StdoutPath, r.StderrPath} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			res.NotStarted = true
			return end(Error, "create the setup's log directory: "+err.Error())
		}
	}
	req := executor.Request{
		RunID: r.RunID, WorkDir: r.Checkout.Dir,
		StdoutPath: r.StdoutPath, StderrPath: r.StderrPath,
		Environ: env, KillGrace: workflow.DefaultKillGrace,
		Started: r.Started,
		// A setup is no attempt of a task.
		OmitTaskEnv: true, OmitIdempotencyKey: true,
	}
	cmd := procrun.Command{Argv: []string{"/bin/sh", "-c", r.Setup.Command}, Sandbox: r.Policy}
	if r.OnOutput != nil {
		cmd.StdoutSink = &firstWrite{fn: r.OnOutput}
	}
	cctx, cancel := context.WithTimeout(ctx, r.Setup.Timeout)
	pr := procrun.Run(cctx, req, cmd)
	cancel()
	res.ExitCode, res.NotStarted = pr.ExitCode, pr.NotStarted

	// The checkout is compared however the command ended, also after a
	// cancellation: what it changed is named with the failure.
	after, err := guard.ScanAgainst(context.WithoutCancel(ctx), r.Checkout.Root, r.Checkout.StateDir, st.before)
	if err != nil {
		return end(Error, fmt.Sprintf("hash the checkout after the setup: %v", err))
	}
	// Nested repositories are no files of the tree, and a commit of the
	// checkout would record them all the same. After a setup each must be
	// as HEAD records it, whoever left it otherwise: a temporary checkout
	// keeps the submodules an earlier setup checked out there, and checks
	// must not run on another commit of a dependency than the judged one
	// records.
	nested, err := scanLinks(context.WithoutCancel(ctx), r.Checkout.Root)
	if err != nil {
		return end(Error, fmt.Sprintf("read the checkout's nested repositories after the setup: %v", err))
	}
	moved := nested.differing()
	// HEAD itself must stand: the comparisons above are made against it.
	if now, err := headOf(context.WithoutCancel(ctx), r.Checkout.Root); err != nil {
		return end(Error, fmt.Sprintf("read the checkout's HEAD after the setup: %v", err))
	} else if now != st.head {
		moved = append([]guard.Change{headMoved(st.head, now)}, moved...)
	}
	if h := after.Hash(); h == st.before.Hash() && len(moved) == 0 {
		res.Tree = h
	} else {
		all := append(guard.Changes(st.before, after), moved...)
		res.ChangedTotal = max(len(all), 1)
		res.Changed = all[:min(len(all), MaxPaths)]
	}
	changed := ""
	if res.ChangedTotal > 0 {
		changed = "the setup left the checkout otherwise than git records it (what it makes must be ignored by git, and a submodule must be at its recorded commit): " + describe(res.Changed, res.ChangedTotal)
	}
	join := func(msg string) string {
		if changed == "" {
			return msg
		}
		return msg + "; " + changed
	}
	switch pr.Outcome {
	case executor.OutcomeSucceeded:
		if changed != "" {
			return end(Changed, changed)
		}
		return end(OK, "")
	case executor.OutcomeFailed:
		msg := "the setup command failed"
		if pr.ExitCode != nil && *pr.ExitCode >= 0 {
			msg = fmt.Sprintf("the setup command exited with status %d", *pr.ExitCode)
		} else if pr.Error != "" {
			msg = "the setup command was stopped: " + pr.Error
		}
		return end(Failed, join(msg))
	case executor.OutcomeTimeout:
		return end(Timeout, join(fmt.Sprintf("the setup command ran longer than its timeout of %s and was stopped", r.Setup.Timeout)))
	case executor.OutcomeCancelled:
		return end(Cancelled, join("the setup command was cancelled"))
	}
	return end(Error, join("the setup command could not be run: "+pr.Error))
}

// describe lists changes for a message.
func describe(cs []guard.Change, total int) string {
	var named []string
	for _, c := range cs {
		named = append(named, c.Change+" "+c.Path)
	}
	if len(named) == 0 {
		return "(the tree's hash differs)"
	}
	out := strings.Join(named, ", ")
	if more := total - len(cs); more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}

func paths(cs []guard.Change) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Path)
	}
	return out
}

// firstWrite calls fn at the first write.
type firstWrite struct {
	once sync.Once
	fn   func()
}

var _ io.Writer = (*firstWrite)(nil)

func (w *firstWrite) Write(p []byte) (int, error) {
	if len(p) > 0 {
		w.once.Do(w.fn)
	}
	return len(p), nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// quote makes s one word of a POSIX shell command.
func quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./_-", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteAll(ss []string) string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = quote(s)
	}
	return strings.Join(out, " ")
}
