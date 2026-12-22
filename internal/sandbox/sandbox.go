//go:build unix

// Package sandbox confines the processes of an agent attempt with the
// operating system's own mechanism, so that they cannot write where the
// workflow did not allow: above all, not to the state directory, where the
// run's database, its logs and the copies of task outputs live.
//
// On macOS the program is started through sandbox-exec (Seatbelt) with a
// generated profile; on Linux through bubblewrap, which mounts the file
// system read-only except for the allowed paths. Both restrict writing, and
// reading only the paths a policy denies (credentials the agent has no use
// for): other reads, the network and process control are left as they are,
// because an agent CLI needs the first two.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Policy says where a sandboxed process may write. Every path must be
// absolute; symlinks are resolved when the policy is applied.
type Policy struct {
	// WorkDir is the attempt's working directory; it is writable.
	WorkDir string
	// StateDir is gogol's state directory; nothing in it is writable except
	// NotesDir, and WorkDir when the run's worktree lives there.
	StateDir string
	// NotesDir is the task's notes directory (GOGOL_ARTIFACT_DIR), inside
	// StateDir; empty means none.
	NotesDir string
	// Write lists further writable paths: the workflow's sandbox_write and
	// the runner's sandbox_write. A path inside StateDir is refused.
	Write []string
	// Git, if set, adds what git needs to commit in WorkDir.
	Git *Git
	// ReadOnlyWorkDir makes WorkDir read-only, whatever else is writable
	// (a reviewer); Git and NotesDir are then ignored.
	ReadOnlyWorkDir bool
	// Protect lists paths that stay read-only whatever else is writable,
	// also inside a path of Write: a program's own settings, which the
	// next attempt would load. On macOS a path that does not exist cannot
	// be created either; on Linux only an existing path can be bound
	// read-only, so a missing one inside a writable directory is not
	// protected.
	Protect []string
	// Home lists paths inside StateDir that gogol itself makes writable:
	// the runtime paths of the home it gives this attempt's program (agy),
	// never paths a runner or workflow names. They are writable also for a
	// reviewer and where the working directory, which contains them, is
	// read-only; Protect still wins.
	Home []string
	// DenyRead lists paths that can be neither read nor written, nor
	// anything below them, whatever else is allowed. One that covers a path
	// the attempt needs, or lies in StateDir, is refused. On Linux a path
	// that does not exist when the program starts is not denied.
	DenyRead []string
	// Devices lists device files the program must write besides the
	// terminal and null devices (agy's shell commands need /dev/ptmx).
	Devices []string
}

// Git describes the repository around the working directory.
type Git struct {
	Dir    string // the work tree's own git directory (--absolute-git-dir)
	Common string // the git directory shared by all work trees (--git-common-dir)
	// HeadRef is the full name of the branch checked out ("refs/heads/x"),
	// empty when HEAD is detached.
	HeadRef string
}

// ErrUnsupported is returned (wrapped) where no sandbox can be used.
var ErrUnsupported = errors.New("no OS sandbox is available")

// Check reports whether this machine can sandbox a process, by running a
// trivial program under the sandbox. A nil result means Wrap will work.
func Check() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	argv, err := probeArgv()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%w: %s did not run: %s%s", ErrUnsupported, argv[0], firstLine(msg), probeHint())
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// Mechanism names the sandbox used on this platform, for messages.
func Mechanism() string {
	switch runtime.GOOS {
	case "darwin":
		return "Seatbelt (sandbox-exec)"
	case "linux":
		return "bubblewrap (bwrap)"
	}
	return "none"
}

// Wrap returns the argv that runs program with args under the policy.
// The program is executed in place of the wrapper where the mechanism allows
// it (sandbox-exec), so the process keeps its identity.
func Wrap(p Policy, program string, args []string) ([]string, error) {
	pl, err := p.plan()
	if err != nil {
		return nil, err
	}
	return wrap(pl, program, args)
}

// plan is a Policy with its paths resolved, as ordered rules. They apply in
// this order, a later rule overriding an earlier one: writable paths, then
// the paths made read-only again (the state directory), then the paths
// inside those made writable again, then the paths that stay read-only
// whatever was allowed (git hooks and configuration), and last the paths
// that cannot even be read.
type plan struct {
	writable []string
	// refs are the files of the checked-out branch in a linked work tree,
	// its ref and its reflog. git replaces such a file through a ".lock"
	// file next to it, in a directory that also holds other branches.
	refs    []string
	denied  []string
	reopen  []string
	protect []string
	// dirs are the protected paths that are directories, for a mechanism
	// that has to make one that does not exist.
	dirs []string
	// home is writable again after protect, then the protected paths given
	// by the policy (settings) are made read-only once more: protectAgain.
	home         []string
	protectAgain []string
	devices      []string
	// links are the symbolic links on the way to the protected paths, each
	// named in its resolved directory; protect has what the paths resolve
	// to.
	links []string
	// hidden can be neither read nor written, after every other rule; no
	// entry lies in another. above are the directories the entries lie in,
	// up to the root.
	hidden, above []string
}

// hide adds the policy's denied paths. It refuses one that would take from
// the attempt what it needs.
func (pl *plan) hide(p Policy) error {
	needed := []struct{ what, path string }{{"the working directory", p.WorkDir}, {"the state directory", p.StateDir}}
	if p.Git != nil {
		needed = append(needed, struct{ what, path string }{"the repository's git directory", p.Git.Dir},
			struct{ what, path string }{"the repository's git directory", p.Git.Common})
	}
	for _, w := range p.Write {
		needed = append(needed, struct{ what, path string }{"a writable path", w})
	}
	state := Resolve(p.StateDir)
	var hidden []string
	for _, d := range p.DenyRead {
		if !filepath.IsAbs(d) || strings.ContainsAny(d, "\x00\n\r") {
			return fmt.Errorf("sandbox: invalid path %q", d)
		}
		r := Resolve(d)
		for _, n := range needed {
			if n.path != "" && Within(r, Resolve(n.path)) {
				return fmt.Errorf("sandbox: the denied path %s covers %s %s, which the attempt needs", d, n.what, n.path)
			}
		}
		if Within(state, r) {
			return fmt.Errorf("sandbox: the denied path %s is inside the state directory %s, which agents must read", d, state)
		}
		hidden = append(hidden, r)
	}
	for i, h := range hidden {
		covered := slices.ContainsFunc(hidden, func(o string) bool { return o != h && Within(o, h) })
		if covered || slices.Contains(hidden[:i], h) {
			continue
		}
		pl.hidden = append(pl.hidden, h)
		for dir := filepath.Dir(h); ; dir = filepath.Dir(dir) {
			if !slices.Contains(pl.above, dir) {
				pl.above = append(pl.above, dir)
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	return nil
}

// writableLinks returns the links to protected paths that lie in a
// writable place: the ones a program could replace. The others are in
// directories it cannot write.
func (pl plan) writableLinks() []string {
	var out []string
	for _, l := range pl.links {
		for _, w := range append(append([]string{}, pl.writable...), pl.reopen...) {
			if Within(w, l) && !slices.Contains(out, l) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// linksOf returns every symbolic link met while resolving the absolute
// path, a link to a directory on the way and a link a link points at
// included, each as its name in its resolved directory. Resolution stops
// at the first component that does not exist.
func linksOf(path string) []string {
	var out []string
	sep := string(filepath.Separator)
	rest := strings.Split(strings.TrimPrefix(filepath.Clean(path), sep), sep)
	dir := sep
	for hops := 0; len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			return out
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			dir = p
			continue
		}
		out = append(out, p)
		target, err := os.Readlink(p)
		if hops++; err != nil || hops > 40 {
			return out
		}
		if filepath.IsAbs(target) {
			dir = sep
		}
		// The target as written: "dir/../x" goes through dir, which may be
		// a link, before "..", so it is not cleaned first.
		rest = append(strings.Split(target, sep), rest...)
	}
	return out
}

func (p Policy) plan() (plan, error) {
	var pl plan
	for name, v := range map[string]string{"working directory": p.WorkDir, "state directory": p.StateDir} {
		if !filepath.IsAbs(v) {
			return pl, fmt.Errorf("sandbox: the %s %q is not absolute", name, v)
		}
	}
	if err := pl.hide(p); err != nil {
		return pl, err
	}
	state := Resolve(p.StateDir)
	work := Resolve(p.WorkDir)
	add := func(dst *[]string, paths ...string) error {
		for _, v := range paths {
			if v == "" {
				continue
			}
			if !filepath.IsAbs(v) || strings.ContainsAny(v, "\x00\n\r") {
				return fmt.Errorf("sandbox: invalid path %q", v)
			}
			*dst = append(*dst, Resolve(v))
		}
		return nil
	}
	// A protected path reached through symbolic links is protected as what
	// it resolves to and as every link on the way (links), its directories'
	// included: a link in a writable directory could otherwise be replaced.
	protect := func(paths []string) error {
		for _, v := range paths {
			if err := add(&pl.protect, v); err != nil {
				return err
			}
			if v != "" {
				pl.links = append(pl.links, linksOf(v)...)
			}
		}
		return nil
	}
	if !p.ReadOnlyWorkDir {
		if err := add(&pl.writable, p.WorkDir); err != nil {
			return pl, err
		}
	}
	pl.writable = append(pl.writable, tempDirs()...)
	for _, h := range p.Home {
		if !filepath.IsAbs(h) || !Within(state, Resolve(h)) {
			return pl, fmt.Errorf("sandbox: the home path %s is not inside the state directory %s", h, state)
		}
	}
	if err := add(&pl.home, p.Home...); err != nil {
		return pl, err
	}
	for _, d := range p.Devices {
		if !strings.HasPrefix(filepath.Clean(d), "/dev/") {
			return pl, fmt.Errorf("sandbox: %s is not a device file", d)
		}
	}
	if err := add(&pl.devices, p.Devices...); err != nil {
		return pl, err
	}
	for _, w := range p.Write {
		r := Resolve(w)
		if Within(state, r) {
			return pl, fmt.Errorf("sandbox: %s is inside the state directory %s, which agents must not write", w, state)
		}
		if err := add(&pl.writable, w); err != nil {
			return pl, err
		}
	}
	if p.ReadOnlyWorkDir {
		// Nothing of the tree or its repository is writable, also where a
		// writable path (scratch space, sandbox_write) contains it.
		pl.denied = []string{state}
		pl.protect = []string{work}
		if err := protect(p.Protect); err != nil {
			return pl, err
		}
		pl.again(p.Protect)
		return pl, nil
	}
	if g := p.Git; g != nil {
		pl.git(g)
	}
	pl.denied = []string{state}
	if p.NotesDir != "" {
		if err := add(&pl.reopen, p.NotesDir); err != nil {
			return pl, err
		}
	}
	if Within(state, work) {
		// A run in a worktree works inside the state directory.
		pl.reopen = append(pl.reopen, work)
	}
	files, dirs := protectGit(p.Git)
	pl.protect = append(append(pl.protect, files...), dirs...)
	pl.dirs = dirs
	if err := protect(p.Protect); err != nil {
		return pl, err
	}
	pl.again(p.Protect)
	return pl, nil
}

// again keeps the policy's protected paths read-only after the home is
// made writable, should one lie in it.
func (pl *plan) again(paths []string) {
	if len(pl.home) == 0 {
		return
	}
	for _, v := range paths {
		if v != "" {
			pl.protectAgain = append(pl.protectAgain, Resolve(v))
		}
	}
}

// git adds the repository paths a commit needs. A plain checkout gets its
// whole git directory (hooks and config are protected again below); a linked
// work tree its own directory, the object store and the files of the branch
// it has checked out (refs), not the other branches next to them.
func (pl *plan) git(g *Git) {
	if g.Dir == "" || g.Common == "" {
		return
	}
	dir, common := Resolve(g.Dir), Resolve(g.Common)
	if dir == common {
		pl.writable = append(pl.writable, common)
		return
	}
	pl.writable = append(pl.writable, dir, filepath.Join(common, "objects"))
	if strings.HasPrefix(g.HeadRef, "refs/heads/") && !strings.Contains(g.HeadRef, "..") {
		ref := filepath.FromSlash(g.HeadRef)
		pl.refs = append(pl.refs, filepath.Join(common, ref), filepath.Join(common, "logs", ref))
	}
}

// protectGit lists the places git runs code from, which stay read-only even
// where the agent may write: the operator's next git command would run what
// the agent put there outside the sandbox.
func protectGit(g *Git) (files, dirs []string) {
	if g == nil || g.Dir == "" || g.Common == "" {
		return nil, nil
	}
	dir, common := Resolve(g.Dir), Resolve(g.Common)
	files = []string{filepath.Join(common, "config"), filepath.Join(common, "config.worktree"), filepath.Join(dir, "config.worktree")}
	return files, []string{filepath.Join(common, "hooks"), filepath.Join(dir, "hooks")}
}

// tempDirs are the places programs write scratch files.
func tempDirs() []string {
	dirs := []string{"/tmp", "/var/tmp"}
	if t := os.TempDir(); t != "" && filepath.IsAbs(t) {
		dirs = append(dirs, t)
		if runtime.GOOS == "darwin" {
			// The per-user directory holds the cache directory (.../C) next
			// to the temporary one (.../T).
			if r := Resolve(t); filepath.Base(r) == "T" && strings.HasPrefix(r, "/private/var/folders/") {
				dirs = append(dirs, filepath.Dir(r))
			}
		}
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, Resolve(d))
	}
	return out
}

// Resolve returns path with symlinks resolved. For a path that does not
// exist it resolves the longest existing ancestor and appends the rest, so
// the result is where the path will be, which is what the mechanisms match.
func Resolve(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(r, rest)
		}
		if p == filepath.Dir(p) {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// Within reports whether path is dir or inside it. Both are cleaned
// absolute paths.
func Within(dir, path string) bool {
	if dir == path {
		return true
	}
	if !strings.HasSuffix(dir, string(filepath.Separator)) {
		dir += string(filepath.Separator)
	}
	return strings.HasPrefix(path, dir)
}

// ExpandHome turns a leading "~/" into the user's home directory.
func ExpandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("cannot expand %q: no home directory", path)
		}
		return filepath.Join(home, path[1:]), nil
	}
	return path, nil
}

// FindGit describes the repository around dir, or returns nil when dir is
// not in a work tree or git cannot run.
func FindGit(ctx context.Context, dir string) *Git {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--absolute-git-dir", "--git-common-dir")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return nil
	}
	g := &Git{Dir: lines[0], Common: lines[1]}
	if !filepath.IsAbs(g.Common) {
		g.Common = filepath.Join(dir, g.Common)
	}
	g.Common = filepath.Clean(g.Common)
	head := exec.CommandContext(ctx, "git", "-C", dir, "symbolic-ref", "-q", "HEAD")
	if b, err := head.Output(); err == nil {
		g.HeadRef = strings.TrimSpace(string(b))
	}
	return g
}
