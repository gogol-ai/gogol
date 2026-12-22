//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/engine/rules"
	"github.com/gogol-ai/gogol/internal/localfs"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/runstart"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// access(2) modes: R_OK, W_OK and X_OK.
const (
	accessRead   = 0x4
	accessWrite  = 0x2
	accessSearch = 0x1
)

const doctorUsage = "doctor <workflow.yaml> [--state-dir DIR] [--worktree | --no-worktree] [--sandbox | --no-sandbox]"

// doctorReport collects the lines of gogol doctor: one per finding, each
// ok, warn or FAIL, under the name of the area it is about.
type doctorReport struct {
	out    io.Writer
	failed int
}

func (r *doctorReport) line(level, area, msg string) {
	fmt.Fprintf(r.out, "%-5s %-9s %s\n", level, area, msg)
}

func (r *doctorReport) ok(area, format string, a ...any) {
	r.line("ok", area, fmt.Sprintf(format, a...))
}

func (r *doctorReport) warn(area, format string, a ...any) {
	r.line("warn", area, fmt.Sprintf(format, a...))
}

func (r *doctorReport) fail(area, format string, a ...any) {
	r.failed++
	r.line("FAIL", area, fmt.Sprintf(format, a...))
}

// doctor checks, before a first run, what gogol run would need of this
// machine for the workflow: that it is valid (as validate), that the
// program of every runner it uses can be found as the run will look for
// it, that the git repository can give a worktree (or what the guard and
// review need), that the state directory can be used, and that the
// requested sandbox works. It creates nothing: no state directory, no
// run, no worktree, no branch. Flags are those of run and change the
// checks as they change the run.
func (e *env) doctor(ctx context.Context, args []string) int {
	c := e.newCommand("doctor", false)
	useWT := c.fs.Bool("worktree", false, "check as for a run in a git worktree of its own (overrides execution.worktree)")
	noWT := c.fs.Bool("no-worktree", false, "check as for a run in the current directory (overrides execution.worktree)")
	useSB := c.fs.Bool("sandbox", false, "check as for a run with the OS sandbox (overrides execution.sandbox)")
	noSB := c.fs.Bool("no-sandbox", false, "check as for a run without the OS sandbox (overrides execution.sandbox)")
	pos, code, ok := e.args(c, args, 1, doctorUsage)
	if !ok {
		return code
	}
	if *useWT && *noWT {
		fmt.Fprintf(e.stderr, "gogol: --worktree and --no-worktree exclude each other\nusage: gogol %s\n", doctorUsage)
		return ExitUsage
	}
	if *useSB && *noSB {
		fmt.Fprintf(e.stderr, "gogol: --sandbox and --no-sandbox exclude each other\nusage: gogol %s\n", doctorUsage)
		return ExitUsage
	}
	r := &doctorReport{out: e.stdout}

	w, warnings, err := loadWorkflow(pos[0])
	if err != nil {
		e.warn(warnings)
		r.fail("workflow", "%s is not valid (fix it first; nothing else was checked)", pos[0])
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	// The flags override the workflow, as for run.
	wantWT := w.Worktree
	if *useWT || *noWT {
		wantWT = *useWT
	}
	if *useSB || *noSB {
		w.Sandbox, w.SandboxChosen = *useSB, true
	}
	if wantWT {
		// A rollback task has its worktree: validate's warning about one
		// does not apply, as for run.
		warnings = slices.DeleteFunc(warnings, func(msg string) bool {
			return slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return msg == workflow.RollbackWorktreeWarning(w, t) })
		})
	}
	r.ok("workflow", "%q is valid (%d tasks, max_parallel %d)", w.Name, len(w.Tasks), w.MaxParallel)
	for _, msg := range warnings {
		r.warn("workflow", "%s", msg)
	}

	workDir, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	doctorRunners(r, w, workDir)
	doctorGit(ctx, r, w, workDir, wantWT)
	doctorSetup(r, w, wantWT)
	stateDir := doctorState(r, *c.stateDir, workDir, w, wantWT)
	doctorSandbox(ctx, r, w, stateDir, workDir)

	if r.failed > 0 {
		fmt.Fprintf(e.stdout, "\nNot ready: %d problem(s) above would stop or fail the run\n", r.failed)
		return ExitFailure
	}
	cmd := append([]string{"gogol", "run", pos[0]}, doctorRunFlags(*useWT, *noWT, *useSB, *noSB)...)
	c.fs.Visit(func(f *flag.Flag) {
		if f.Name == "state-dir" {
			cmd = append(cmd, "--state-dir", f.Value.String())
		}
	})
	fmt.Fprintf(e.stdout, "\nReady: %s\n", shellCommand(cmd))
	return ExitOK
}

// doctorRunFlags repeats the run flags doctor was given, so the command
// it suggests runs what it checked.
func doctorRunFlags(useWT, noWT, useSB, noSB bool) []string {
	var out []string
	for _, f := range []struct {
		on   bool
		name string
	}{{useWT, "--worktree"}, {noWT, "--no-worktree"}, {useSB, "--sandbox"}, {noSB, "--no-sandbox"}} {
		if f.on {
			out = append(out, f.name)
		}
	}
	return out
}

// shellCommand joins args into a command a POSIX shell runs with exactly
// these arguments: each one that holds anything but plain characters is
// put in single quotes, and a single quote in it ends the quoting, is
// escaped with a backslash and reopens it.
func shellCommand(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-./:=@%+,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runnerUse is one runner program that a workflow starts, in one
// environment, with the tasks and reviews that start it.
type runnerUse struct {
	runner, program, script string
	env                     []string
	users                   []string
	// profile is what gogol knows of the program, nil for one it does not
	// know.
	profile *runner.Profile
}

// doctorRunners finds the program of every agent task's and review's
// runner as the run will: a bare name in the PATH of the task's
// environment (its env allowlist, or gogol's own), and for an interpreter
// the script it runs.
func doctorRunners(r *doctorReport, w *workflow.Workflow, workDir string) {
	var uses []*runnerUse
	add := func(cfg map[string]string, env []string, user string) {
		spec, err := runner.SpecFromConfig(cfg)
		if err != nil {
			r.fail("runner", "%s: %v", user, err)
			return
		}
		for _, u := range uses {
			if u.runner == spec.Name && u.program == spec.Program() && slices.Equal(u.env, env) {
				u.users = append(u.users, user)
				return
			}
		}
		uses = append(uses, &runnerUse{runner: spec.Name, program: spec.Program(), script: spec.Script(), env: env, users: []string{user}, profile: spec.Profile()})
	}
	for _, t := range w.Tasks {
		if !t.Caps().Runner {
			continue
		}
		env := rules.ResolveEnv(t.Env, os.LookupEnv)
		add(t.Config, env, "task "+t.ID)
		if t.Review != nil && t.Review.Config != nil {
			add(t.Review.Config, env, "review of "+t.ID)
		}
	}
	if len(uses) == 0 {
		r.ok("runner", "no agent tasks: no agent CLI is needed")
		return
	}
	for _, u := range uses {
		who := strings.Join(u.users, ", ")
		// As an attempt does: the system is checked before anything else,
		// so a program that is not installed here is not asked for.
		if doctorSystem(r, u, runtime.GOOS) {
			continue
		}
		path, err := procrun.LookPath(u.program, workDir, u.env)
		if err != nil {
			where := "on PATH"
			if u.env != nil {
				where = "on the PATH of the task's env"
			}
			r.fail("runner", "%s: program %q not found %s (%s); install it, or name it by its absolute path in a runner file (gogol runners lists them)", u.runner, u.program, where, who)
			continue
		}
		if u.script != "" {
			if st, err := os.Stat(u.script); err != nil || !st.Mode().IsRegular() {
				if err == nil {
					err = errors.New("not a regular file")
				}
				r.fail("runner", "%s: script %s of %s: %v (%s)", u.runner, u.script, path, err, who)
				continue
			}
			path += " " + u.script
		}
		if doctorSystemFiles(r, u, "") {
			continue
		}
		r.ok("runner", "%s: %s (%s)", u.runner, path, who)
	}
}

// doctorSystem reports a runner whose program gogol does not run on the
// operating system goos, which refuses every attempt of it; false when it
// runs there.
func doctorSystem(r *doctorReport, u *runnerUse, goos string) bool {
	if u.profile == nil {
		return false
	}
	why := u.profile.SystemRefusal(goos)
	if why == "" {
		return false
	}
	r.fail("runner", "%s: %s; every attempt would be refused (%s)", u.runner, why, strings.Join(u.users, ", "))
	return true
}

// doctorSystemFiles reports a settings file an administrator installed
// for the runner's program, below root ("" for the machine's own), which
// refuses every attempt of it; false when there is none.
func doctorSystemFiles(r *doctorReport, u *runnerUse, root string) bool {
	if u.profile == nil {
		return false
	}
	why := u.profile.SystemFileRefusal(root)
	if why == "" {
		return false
	}
	r.fail("runner", "%s: %s; every attempt would be refused (%s)", u.runner, why, strings.Join(u.users, ", "))
	return true
}

// doctorGit checks what the run needs of git: a worktree that can be made
// from HEAD, or, in the current directory, a work tree for the guard,
// reviews and assumption approval, and no task that rolls back.
func doctorGit(ctx context.Context, r *doctorReport, w *workflow.Workflow, workDir string, wantWT bool) {
	if wantWT {
		// Read only: doctor leaves .git/index as it was.
		info, warnings, err := runstart.CheckSource(ctx, worktree.InspectReadOnly, workDir)
		if err != nil {
			r.fail("git", "%v", err)
			return
		}
		if err := gitWritable(ctx, info.Top); err != nil {
			r.fail("git", "the run's branch and worktree cannot be recorded: %v", err)
			return
		}
		r.ok("git", "a worktree can be made from HEAD %s of %s", short(info.Head), info.Top)
		for _, msg := range warnings {
			r.warn("git", "%s", msg)
		}
		return
	}
	if err := runstart.CheckWorktreeOnly(w); err != nil {
		r.fail("git", "%v", err)
		return
	}
	needs := slices.ContainsFunc(w.Tasks, func(t workflow.Task) bool { return t.Exclusive() || t.UnderAssumptionApproval() })
	if !needs {
		r.ok("git", "not needed: the run works in the current directory and no task is guarded, reviewed or under assumption approval")
		return
	}
	if err := engine.CheckGuardTree(ctx, gitrepo.New().CheckWorkTree, w, workDir); err != nil {
		r.fail("git", "%v", err)
		return
	}
	r.ok("git", "%s is in a git work tree, as guarded and reviewed tasks need", workDir)
}

// doctorSetup reports the workflow's setup (execution.setup):
// that the run's checkouts will be prepared with it and that the shell it
// runs with exists, or that a run in the current directory runs none. The
// command itself is not run: it may install things.
func doctorSetup(r *doctorReport, w *workflow.Workflow, wantWT bool) {
	st := w.Setup
	if st == nil {
		return
	}
	if !wantWT {
		r.warn("setup", "execution.setup is set, but the run works in the current directory, where no setup runs: only a run in a worktree is prepared (--worktree)")
		return
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		r.fail("setup", "the setup runs with /bin/sh, which cannot be used: %v", err)
		return
	}
	r.ok("setup", "%s (timeout %s) will run in the run's worktree before the first task, and in every lane, merge candidate and verify checkout; doctor does not run it",
		printable(clipText(st.Command, 80)), st.Timeout)
}

// gitWritable checks, without writing, that git can record a run's
// branch and worktree in the common git directory of the repository at
// top: git worktree add writes the branch (refs/heads/gogol/), its
// reflog (logs/), the worktree's entry (worktrees/), and the run's
// commits write objects. Each of these directories that exists must be
// one the user can write and search; one that does not is made in its
// parent, checked the same way.
func gitWritable(ctx context.Context, top string) error {
	common, err := worktree.CommonDir(ctx, top)
	if err != nil {
		return err
	}
	// A branch named like the run branches' directory (gogol), loose or
	// packed, leaves no room for gogol/<run-id>.
	prefix := strings.TrimSuffix(worktree.BranchPrefix, "/")
	if _, err := worktree.RevParse(ctx, top, "refs/heads/"+prefix); err == nil {
		return fmt.Errorf("a branch %s exists, so git cannot make the run's branch %s<run-id>; rename or delete it", prefix, worktree.BranchPrefix)
	}
	branchDir := filepath.Dir(filepath.FromSlash(worktree.Branch("x")))
	for _, rel := range []string{
		".", "objects", "worktrees",
		"refs", filepath.Join("refs", "heads"), filepath.Join("refs", "heads", branchDir),
		"logs", filepath.Join("logs", "refs"), filepath.Join("logs", "refs", "heads"), filepath.Join("logs", "refs", "heads", branchDir),
	} {
		if err := creatableDir(filepath.Join(common, rel)); err != nil {
			return err
		}
	}
	return nil
}

// doctorState checks the state directory without creating it: where it
// is, or the nearest existing directory above it, must be a writable
// directory on a local file system, and a database already there must be
// one the run can open. In a run with a worktree, so must the worktrees
// directory in it. It returns the absolute path.
func doctorState(r *doctorReport, given, workDir string, w *workflow.Workflow, wantWT bool) string {
	abs, err := filepath.Abs(given)
	if err != nil {
		r.fail("state", "%s: %v", given, err)
		return given
	}
	existing, missing, err := nearestDir(abs)
	if err != nil {
		r.fail("state", "%v", err)
		return abs
	}
	if err := localfs.Check(existing); err != nil {
		r.fail("state", "%v", err)
		return abs
	}
	failed := r.failed
	held := false
	// run makes the directory of an earlier run's state 0700 before it
	// opens the database (openStore): only its owner can.
	madePrivate := !missing && exists(filepath.Join(abs, "state.db")) && ownedByMe(abs)
	if err := syscall.Access(existing, accessWrite|accessSearch); err != nil {
		if !madePrivate {
			r.fail("state", "%s cannot be written: %v", existing, err)
			return abs
		}
		r.warn("state", "%s cannot be written now; the run makes it 0700 first", abs)
	}
	if !missing {
		held = doctorDatabase(r, abs)
		if wantWT {
			// The run makes its worktree in <state>/worktrees/<run-id>.
			// Made in the state directory itself, it is made after run made
			// that directory 0700.
			wt := filepath.Join(abs, "worktrees")
			existing, _, err := nearestDir(wt)
			if err == nil && !(madePrivate && existing == abs) {
				if aerr := syscall.Access(existing, accessWrite|accessSearch); aerr != nil {
					err = fmt.Errorf("%s cannot be written: %v", existing, aerr)
				}
			}
			if err != nil {
				r.fail("state", "the worktree cannot be made: %v", err)
			}
		}
	}
	if r.failed == failed {
		switch {
		case missing:
			r.ok("state", "%s (the run will create it)", abs)
		case held:
			r.ok("state", "%s (holds the state of earlier runs; its schema and contents are not checked)", abs)
		default:
			r.ok("state", "%s", abs)
		}
	}
	// In a worktree the agents work in the run's worktree, inside the
	// state directory, not here: run warns only of the directory it works in.
	if !wantWT && runstart.StateExposed(w, abs, workDir) {
		r.warn("state", "%s is inside the working directory, where agents may write it (use the default or a --state-dir outside)", abs)
	}
	return abs
}

// nearestDir finds the directory at path, or, when path does not exist,
// the nearest existing directory above it (existing; missing is then
// true). A file, or a symbolic link to nothing, on the way is an error:
// os.MkdirAll cannot make a directory there.
func nearestDir(path string) (existing string, missing bool, err error) {
	existing = path
	for {
		st, err := os.Stat(existing)
		if err == nil {
			if !st.IsDir() {
				return existing, missing, fmt.Errorf("%s is not a directory", existing)
			}
			return existing, missing, nil
		}
		// A file on the way (ENOTDIR) is found as such above.
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return existing, missing, err
		}
		if lst, lerr := os.Lstat(existing); lerr == nil && lst.Mode()&os.ModeSymlink != 0 {
			return existing, missing, fmt.Errorf("%s is a symbolic link to a path that does not exist", existing)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return existing, missing, fmt.Errorf("no directory above %s exists", path)
		}
		existing, missing = parent, true
	}
}

// creatableDir reports whether a directory can be at path: path, or the
// nearest existing directory above it, is a directory the user can write
// and search.
func creatableDir(path string) error {
	existing, _, err := nearestDir(path)
	if err != nil {
		return err
	}
	if err := syscall.Access(existing, accessWrite|accessSearch); err != nil {
		return fmt.Errorf("%s cannot be written: %v", existing, err)
	}
	return nil
}

// sqliteHeader starts every SQLite database file.
const sqliteHeader = "SQLite format 3\x00"

// sqliteSidecars are the files SQLite keeps next to a database.
var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

// doctorDatabase checks, without opening it as a database, that the
// state database in dir is one the run can open: the database, if there
// is one, is a regular file owned by the user, which the user can read
// (the run makes it 0600 before it opens it), starting with the SQLite
// header or empty; SQLite's files next to it (-wal, -shm, -journal),
// whether or not the database is there, are regular files the user can
// read and write. held tells that there is a database.
func doctorDatabase(r *doctorReport, dir string) (held bool) {
	db := filepath.Join(dir, "state.db")
	_, err := os.Lstat(db)
	held = err == nil
	for _, sfx := range sqliteSidecars {
		p := db + sfx
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			continue
		}
		st, err := os.Stat(p)
		switch {
		case err != nil:
			r.fail("state", "%s: %v", p, err)
		case !st.Mode().IsRegular():
			r.fail("state", "%s is not a regular file, so SQLite cannot use it", p)
		case syscall.Access(p, accessRead|accessWrite) != nil:
			r.fail("state", "%s cannot be read and written, so SQLite cannot use it", p)
		case !held:
			r.warn("state", "%s is there without state.db: SQLite may apply it to the new database; remove it if no gogol uses this directory", p)
		}
	}
	if !held {
		return false
	}
	st, err := os.Stat(db)
	if err != nil {
		r.fail("state", "%s: %v", db, err)
		return true
	}
	if !st.Mode().IsRegular() {
		r.fail("state", "%s is not a regular file, so the run cannot open its database", db)
		return true
	}
	if !ownedByMe(db) {
		r.fail("state", "%s is owned by another user; the run makes it readable by its owner only, which only that user can do", db)
		return true
	}
	if !ownedByMe(dir) {
		r.fail("state", "%s is owned by another user; the run makes it private (0700), which only that user can do", dir)
		return true
	}
	// The run opens the file for reading, then makes it 0600.
	if err := syscall.Access(db, accessRead); err != nil {
		r.fail("state", "%s cannot be read: %v", db, err)
		return true
	}
	if syscall.Access(db, accessWrite) != nil {
		r.warn("state", "%s cannot be written now; the run makes it 0600 first", db)
	}
	f, err := os.Open(db)
	if err != nil {
		r.fail("state", "%s: %v", db, err)
		return true
	}
	defer f.Close()
	head := make([]byte, len(sqliteHeader))
	n, err := io.ReadFull(f, head)
	switch {
	case n == 0 && errors.Is(err, io.EOF):
		// An empty file: the run initialises it.
	case err != nil || string(head) != sqliteHeader:
		r.fail("state", "%s is not an SQLite database", db)
	}
	return true
}

// ownedByMe reports whether path is owned by the effective user; true
// where the owner cannot be read (the run then finds out).
func ownedByMe(path string) bool {
	uid, ok := ownerOf(path)
	return !ok || uid == os.Geteuid()
}

// ownerOf is the user id that owns path, ok false where it cannot be read.
func ownerOf(path string) (uid int, ok bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(sys.Uid), true
}

// doctorSandbox checks the sandbox the run asks for as run does, and
// says what it confines.
func doctorSandbox(ctx context.Context, r *doctorReport, w *workflow.Workflow, stateDir, workDir string) {
	if msg := local.Unconfined(w); msg != "" {
		r.warn("sandbox", "%s", msg)
		return
	}
	if !w.Sandbox {
		r.ok("sandbox", "not requested: agent tasks run unconfined, with your privileges")
		return
	}
	warnings, err := checkSandbox(ctx, w, stateDir, workDir)
	if err != nil {
		r.fail("sandbox", "%v", err)
		return
	}
	for _, msg := range warnings {
		r.warn("sandbox", "%s", msg)
	}
	if line := sandboxLine(w); line != "" {
		r.ok("sandbox", "%s", strings.TrimSpace(strings.TrimPrefix(line, "Sandbox:")))
	}
}
