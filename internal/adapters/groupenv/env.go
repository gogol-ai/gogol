//go:build unix

// Package groupenv is a group command's world: it reads the
// group in its own state and its members' runs in theirs, records in the
// group through the store's transactions, asks git and the write
// boundary's scans about the members' directories, and runs the members'
// commands as child processes. It implements group.OpsEnv and
// group.LandEnv; the commands print and choose exit codes.
package groupenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/guard"
	"github.com/gogol-ai/gogol/internal/hook"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// Store is what a group command reads and writes of its group in its own
// state: the group, its journal and the transactions that change it.
type Store interface {
	GetGroup(ctx context.Context, id string) (*group.Group, error)
	GroupChainEntries(ctx context.Context, id string) ([]journal.Entry, error)
	GroupTx(ctx context.Context, id string, at time.Time, fn func(tx *sqlite.GroupTx) error) error
}

// The exit codes of a member's gogol command that the group tells apart.
const (
	exitOK      = 0
	exitRefused = 2 // refused before anything changed
)

// Env is a group command at work: the group as recorded now, and the
// world its operations and its landing act in.
type Env struct {
	// Ctx is the command's context. What records in the group or reads a
	// member's state is not stopped by it.
	Ctx context.Context
	// Store is the group's own state and StateDir its directory.
	Store    Store
	StateDir string
	// Members reads the members' states.
	Members Members
	// Out and Err are the command's output and error output: the members'
	// commands write there too.
	Out, Err io.Writer

	g *group.Group
	// scans are the scans of the dependencies of the launch at work, by
	// member and run: its snapshots are made from them.
	scans map[string]*guard.Snapshot
}

// New is the world of a command on group g.
func New(ctx context.Context, s Store, stateDir string, g *group.Group, ms Members, out, errOut io.Writer) *Env {
	return &Env{Ctx: ctx, Store: s, StateDir: stateDir, Members: ms, Out: out, Err: errOut, g: g}
}

// Ops are the group's operations on its members' runs, with e as their
// world (group.OpsEnv).
func (e *Env) Ops() *group.Ops { return group.NewOps(e, e.StateDir) }

// Reload reads the group again after a change.
func (e *Env) Reload() error {
	g, err := e.Store.GetGroup(context.WithoutCancel(e.Ctx), e.g.ID)
	if err != nil {
		return err
	}
	e.g = g
	return nil
}

// Tx changes the group and reads it again.
func (e *Env) Tx(fn func(tx *sqlite.GroupTx) error) error {
	if err := e.Store.GroupTx(context.WithoutCancel(e.Ctx), e.g.ID, time.Now(), fn); err != nil {
		return fmt.Errorf("record in group %s: %w", e.g.ID, err)
	}
	return e.Reload()
}

// SetStatus records the group's status.
func (e *Env) SetStatus(status string) error {
	return e.Tx(func(tx *sqlite.GroupTx) error { return tx.SetStatus(status) })
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// MemberState is a member's run as its own state shows it now.
type MemberState struct {
	group.MemberRun
	// Landed is the run's landing record and LandedHash its event's
	// hash; nil and "" for a run that is not landed.
	Landed     *runmodel.Landed
	LandedHash string
}

// ErrNoMemberState: the member's state directory or database is not there.
var ErrNoMemberState = errors.New("no gogol state")

// Members reads what members' own state directories hold.
type Members struct {
	// StateDirFor is the default state directory of a working directory.
	StateDirFor func(dir string) string
	// ReadOnly opens a member's database read-only, never creating or
	// migrating it: one of another schema is an error.
	ReadOnly bool
}

// StateDir is the member's default state directory.
func (ms Members) StateDir(m group.Member) string { return ms.StateDirFor(realPath(m.Dir)) }

// memberStore is what is read of a member's run, in the member's own state
// directory.
type memberStore interface {
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	Attempts(ctx context.Context, runID, taskID string) ([]runmodel.AttemptRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (runmodel.EventRecord, bool, error)
	Close() error
}

func (ms Members) open(ctx context.Context, path string) (memberStore, error) {
	open := sqlite.Open
	if ms.ReadOnly {
		open = sqlite.OpenReadOnly
	}
	s, err := open(ctx, path)
	if err != nil {
		return nil, err // not a typed nil
	}
	return s, nil
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// Read reads the run runID of a member from the member's default state
// directory. A run that does not exist is not an error.
func (ms Members) Read(ctx context.Context, m group.Member, runID string) (*MemberState, error) {
	ctx = context.WithoutCancel(ctx)
	st := &MemberState{}
	st.StateDir = ms.StateDir(m)
	db := filepath.Join(st.StateDir, "state.db")
	if _, err := os.Stat(db); err != nil {
		if _, derr := os.Stat(m.Dir); derr != nil {
			return nil, fmt.Errorf("%w: the member's directory %s is not there", ErrNoMemberState, m.Dir)
		}
		return st, nil // nothing has run there yet
	}
	s, err := ms.open(ctx, db)
	if errors.Is(err, sqlite.ErrNoDatabase) {
		return st, nil // removed since the check above
	}
	if err != nil {
		return nil, fmt.Errorf("open the state of %s (%s): %w", m.Dir, st.StateDir, err)
	}
	defer s.Close()
	run, err := s.GetRun(ctx, runID)
	if errors.Is(err, runmodel.ErrNotFound) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Exists, st.RunID, st.Status, st.Dir = true, runID, string(run.Status), run.WorkDir
	st.Owned = rundir.IsOwned(st.StateDir, runID)
	if run.Status == runmodel.RunRunning && !st.Owned {
		// Its process is gone without recording an end: as status shows it.
		st.Status = string(runmodel.RunInterrupted)
	}
	es, err := s.ChainEntries(ctx, runID)
	if err != nil {
		return nil, err
	}
	st.Journal = journal.Verify(es)
	for _, e := range es {
		ev := group.JournalEvent{Type: e.Type, Task: strings.HasPrefix(e.Type, "task.")}
		if e.Hash != nil {
			ev.Hash = *e.Hash
		}
		st.Events = append(st.Events, ev)
		st.JournalHead = ev.Hash
	}
	if wt := run.Worktree; wt != nil {
		if tip, err := worktree.RevParse(ctx, m.Dir, "refs/heads/"+wt.Branch); err == nil {
			st.BranchTip = tip
		}
	}
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return nil, err
	}
	atts := map[string][]runmodel.AttemptRecord{}
	for _, c := range runmodel.AnchorEvents(evs) {
		if _, ok := atts[c.Task]; !ok {
			if atts[c.Task], err = s.Attempts(ctx, runID, c.Task); err != nil {
				return nil, err
			}
		}
	}
	if a := runmodel.FinalAnchorOf(evs, atts); a != nil {
		st.Tree = a.Tree
	}
	if ev, ok, err := s.LastEvent(ctx, runID, runmodel.EventLanded); err != nil {
		return nil, err
	} else if ok {
		l, err := runmodel.ParseLanded(ev)
		if err != nil {
			return nil, fmt.Errorf("read the landing record of run %s: %w", runID, err)
		}
		st.Landed, st.LandedHash = &l, ev.Hash
	}
	return st, nil
}

// treeOf hashes a directory as the evidence anchor hashes a working
// directory.
func treeOf(ctx context.Context, dir string) (string, error) {
	snap, err := guard.Scan(context.WithoutCancel(ctx), dir, "")
	if err != nil {
		return "", err
	}
	return snap.Hash(), nil
}

// depsAsRecorded checks every recorded dependency against its recorded
// tree: its snapshot is verified, or, for a launch recorded before
// snapshots, its run directory is hashed. changed lists the members that
// differ, and the error describes the first that differs or cannot be
// checked.
func depsAsRecorded(ctx context.Context, deps []group.DepRecord) (changed []string, err error) {
	for _, d := range deps {
		if d.Snapshot != "" {
			if verr := guard.VerifyDepSnapshot(d.Snapshot, d.Tree); verr != nil {
				changed = append(changed, d.Member)
				if err == nil {
					err = fmt.Errorf("the snapshot of %s (run %s) at %s is not of the recorded tree %s: %v", d.Member, d.RunID, d.Snapshot, d.Tree, verr)
				}
			}
			continue
		}
		got, herr := treeOf(ctx, d.Dir)
		switch {
		case herr != nil:
			changed = append(changed, d.Member)
			if err == nil {
				err = fmt.Errorf("the tree of %s (run %s) cannot be checked: its directory %s cannot be hashed (%v); recorded tree %s",
					d.Member, d.RunID, d.Dir, herr, d.Tree)
			}
		case got != d.Tree:
			changed = append(changed, d.Member)
			if err == nil {
				err = fmt.Errorf("%s changed since its run %s: its directory %s has tree %s, recorded %s", d.Member, d.RunID, d.Dir, got, d.Tree)
			}
		}
	}
	return changed, err
}

// SnapshotsDir is where a launch of member m of group groupID keeps the
// snapshots of its dependencies: in the member's own state directory, which
// the sandbox keeps from its agents.
func (ms Members) SnapshotsDir(m group.Member, groupID, runID string) string {
	return filepath.Join(ms.StateDir(m), "group-deps", groupID, runID)
}

// Leftovers is what of a reserved run id exists although the run does not:
// the snapshots of its dependencies, and its branch and its worktree in the
// member's repository. An empty field is something that does not exist.
type Leftovers struct {
	Snapshots, Branch, Worktree string
}

// Leftovers looks for what of runID exists now.
func (ms Members) Leftovers(ctx context.Context, m group.Member, groupID, runID string) Leftovers {
	var l Leftovers
	if dir := ms.SnapshotsDir(m, groupID, runID); exists(dir) {
		l.Snapshots = dir
	}
	branch := worktree.Branch(runID)
	if _, err := worktree.RevParse(context.WithoutCancel(ctx), m.Dir, "refs/heads/"+branch); err == nil {
		l.Branch = branch
	}
	if root := engine.NewRunWorktree(ms.StateDir(m), runID, "").Root; exists(root) {
		l.Worktree = root
	}
	return l
}

// String is the record of the leftovers, as a launch's leftover text.
func (l Leftovers) String() string {
	var out []string
	if l.Snapshots != "" {
		out = append(out, "snapshots "+l.Snapshots)
	}
	if l.Branch != "" {
		out = append(out, "branch "+l.Branch)
	}
	if l.Worktree != "" {
		out = append(out, "worktree "+l.Worktree)
	}
	return strings.Join(out, ", ")
}

// memberEnv is the environment of a member's command: this command's
// without GOGOL_STATE_DIR (every member has its own state directory) and
// without any inherited GOGOL_GROUP_* (they could come from an outer
// group), plus the group's variables and the descriptor of the operation's
// lock.
func (e *Env) memberEnv(m group.Member, deps []group.DepRecord) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GOGOL_STATE_DIR=") || strings.HasPrefix(kv, group.EnvPrefix) || strings.HasPrefix(kv, land.EnvFor+"=")
	})
	env = append(env, group.EnvGroupID+"="+e.g.ID, group.EnvMember+"="+m.ID, group.EnvLockFD+"=3")
	for _, d := range deps {
		dir := d.Dir
		if d.Snapshot != "" {
			dir = guard.DepTree(d.Snapshot)
		}
		env = append(env, group.DirVar(d.Member)+"="+dir)
	}
	return env
}

// landFor names one landing operation of a group under an intent: what its
// gogol land writes with the move of the branch.
func landFor(groupID string, intent, op int64) string {
	return fmt.Sprintf("group %s, intent %d, operation %d", groupID, intent, op)
}

// fileSHA256 is the SHA-256 of a file's bytes, "" if it cannot be read.
func fileSHA256(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// The group.OpsEnv of a group command: its group's state and its members'
// states on disk, the group's transactions, child processes, and the
// command's output.

// Group is the group as recorded now.
func (e *Env) Group() *group.Group { return e.g }

// ReadRun reads a member's run from the member's default state directory.
func (e *Env) ReadRun(m group.Member, runID string) (*group.MemberRun, error) {
	st, err := e.Members.Read(e.Ctx, m, runID)
	if err != nil {
		return nil, err
	}
	return &st.MemberRun, nil
}

// CheckDeps checks recorded dependencies against their recorded trees.
func (e *Env) CheckDeps(deps []group.DepRecord) ([]string, error) {
	return depsAsRecorded(e.Ctx, deps)
}

// Leftover says what of a reserved run id exists although the run does not.
func (e *Env) Leftover(m group.Member, runID string) string {
	return e.Members.Leftovers(e.Ctx, m, e.g.ID, runID).String()
}

// LockHeld probes an operation's lock.
func (e *Env) LockHeld(lockFile string) (bool, error) { return group.OpLockHeld(lockFile) }

// Receipt reads the receipt an operation's child left.
func (e *Env) Receipt(lockFile string) (begin, end string, err error) {
	_, begin, end, err = group.ReadReceipt(lockFile)
	return begin, end, err
}

// NewRunID is a new run id.
func (e *Env) NewRunID() string { return engine.NewRunID(time.Now()) }

// WorkflowSHA256 is the SHA-256 of the member's workflow file.
func (e *Env) WorkflowSHA256(m group.Member) string { return fileSHA256(m.Workflow) }

// SnapshotDir is where a launch keeps the snapshots of its dependencies.
func (e *Env) SnapshotDir(m group.Member, runID string) string {
	return e.Members.SnapshotsDir(m, e.g.ID, runID)
}

func scanKey(d group.DepRecord) string { return d.Member + "\x00" + d.RunID }

// ScanDep hashes a dependency's directory, keeping the scan for its
// snapshot.
func (e *Env) ScanDep(d group.DepRecord) (string, error) {
	snap, err := guard.Scan(context.WithoutCancel(e.Ctx), d.Dir, "")
	if err != nil {
		return "", err
	}
	if e.scans == nil {
		e.scans = map[string]*guard.Snapshot{}
	}
	e.scans[scanKey(d)] = snap
	return snap.Hash(), nil
}

// SnapshotUnfit checks a dependency's scanned links against the snapshot's
// rule.
func (e *Env) SnapshotUnfit(d group.DepRecord) error {
	snap := e.scans[scanKey(d)]
	if snap == nil {
		return fmt.Errorf("it was not scanned")
	}
	return guard.CheckTree(snap.Files)
}

// WriteSnapshot makes a dependency's snapshot from its scan, and lets the
// scan go: a later launch scans again.
func (e *Env) WriteSnapshot(d group.DepRecord) error {
	snap := e.scans[scanKey(d)]
	if snap == nil {
		return fmt.Errorf("%s (run %s) was not scanned", d.Member, d.RunID)
	}
	delete(e.scans, scanKey(d))
	return guard.WriteDepSnapshot(d.Dir, snap, d.Snapshot, d.Member, d.RunID)
}

// VerifySnapshot checks a dependency's snapshot against its recorded tree.
func (e *Env) VerifySnapshot(d group.DepRecord) error {
	return guard.VerifyDepSnapshot(d.Snapshot, d.Tree)
}

// AddResult records a member's result.
func (e *Env) AddResult(r group.Result) error {
	return e.Tx(func(tx *sqlite.GroupTx) error { return tx.AddResult(r) })
}

// StartOperation records an operation, and for a landing that its member
// starts landing under the intent.
func (e *Env) StartOperation(op group.Operation, intent int64) (id int64, err error) {
	err = e.Tx(func(tx *sqlite.GroupTx) error {
		if id, err = tx.StartOperation(op); err != nil {
			return err
		}
		if intent != 0 {
			if err := tx.LandingStarted(intent, op.Member, id); err != nil {
				return err
			}
			return tx.SetLanding(group.LandingPartial)
		}
		return nil
	})
	return id, err
}

// EndOperation records an operation's end, and its run's result if any, in
// one transaction.
func (e *Env) EndOperation(op group.Operation, res *group.Result) error {
	return e.Tx(func(tx *sqlite.GroupTx) error {
		if err := tx.EndOperation(op); err != nil {
			return err
		}
		if res != nil {
			return tx.AddResult(*res)
		}
		return nil
	})
}

// RunChild starts the operation's child, this gogol binary, under the
// operation's lock and waits for it, passing on every signal once.
func (e *Env) RunChild(op group.Operation, spec group.OpSpec) (exit int, started bool, err error) {
	m := spec.Member
	hookKind := spec.Kind
	if spec.Check {
		hookKind = "check"
	}
	exe, err := os.Executable()
	if err != nil {
		return 0, false, nil
	}
	lock, err := group.CreateOpLock(op.LockFile)
	if err != nil {
		return 0, false, err
	}
	child := proc.ChildSpec{
		Path:       exe,
		Args:       spec.Args,
		Dir:        m.Dir,
		Stdout:     e.Out,
		Stderr:     e.Err,
		ExtraFiles: []*os.File{lock}, // descriptor 3 in the child
		Env:        e.memberEnv(m, spec.Deps),
	}
	if spec.Intent != 0 {
		child.Env = append(child.Env, land.EnvFor+"="+landFor(e.g.ID, spec.Intent, op.ID))
	}
	// A process group of its own (StartGroup): left in the terminal's
	// foreground group the member would get Ctrl-C from the terminal and
	// again from here, and a second interrupt means "quit at once".

	var forward []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			forward = append(forward, s)
		}
	}
	sigs := make(chan os.Signal, 16)
	if len(forward) > 0 {
		signal.Notify(sigs, forward...)
		defer signal.Stop(sigs)
	}
	if e.Ctx.Err() != nil {
		// Interrupted before the child started: it is not started.
		lock.Close()
		return 0, false, nil
	}
	cmd, err := proc.StartGroup(child)
	if err != nil {
		lock.Close()
		fmt.Fprintf(e.Err, "gogol: member %s: cannot start %s: %v\n", m.ID, exe, err)
		return 0, false, nil
	}
	hook.At("group:op:started:" + hookKind + ":" + m.ID)
	done := make(chan int, 1)
	go func() { done <- cmd.Wait() }()
wait:
	for {
		select {
		case s := <-sigs:
			_ = cmd.Signal(s) // each signal received, once
		case exit = <-done:
			break wait
		}
	}
	// Only closed, never unlocked: unlocking would release the lock for a
	// child that still had it.
	lock.Close()
	hook.At("group:op:exited:" + hookKind + ":" + m.ID)
	return exit, true, nil
}

// Say writes to the command's output.
func (e *Env) Say(format string, a ...any) { fmt.Fprintf(e.Out, format, a...) }

// Warn writes to the command's error output.
func (e *Env) Warn(format string, a ...any) { fmt.Fprintf(e.Err, format, a...) }

var _ group.OpsEnv = (*Env)(nil)
