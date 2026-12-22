//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
)

// profileEnviron is the environment of a process of profile p's program:
// environ (nil means gogol's own) without the variables that select its
// sandbox, settings file or mode, and with its home variables set to its
// home, where the sandbox policy expects its state (Qwen: ~/.qwen).
// Nothing else is added: what the task's env left out stays out,
// credentials included. A profile that pins nothing leaves environ as it
// is.
func profileEnviron(p *runner.Profile, environ []string) []string {
	if !p.PinsEnv() {
		return environ
	}
	if environ == nil {
		environ = os.Environ()
	}
	out := make([]string, 0, len(environ)+len(p.HomeEnv))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if !p.RemovesEnv(name) {
			out = append(out, kv)
		}
	}
	if p.Home != "" {
		if home, err := sandbox.ExpandHome(p.Home); err == nil {
			for _, name := range p.HomeEnv {
				out = append(out, name+"="+home)
			}
		}
	}
	return out
}

// configIn returns the first configuration file of profile p's program
// found in workDir or in a directory above it, or "". The search goes
// where the program's own does (Qwen's findEnvFiles, 0.30.6): up to, and not into, the home directory
// (the files there are the user's, loaded on purpose), else to the root of
// the file system. In the home directory itself nothing is searched. A
// path that exists in any form (a symbolic link, a directory) counts: Qwen
// would try to load it.
//
// Qwen compares the resolved directory with $HOME as it is written. With a
// home named through a symbolic link the two never match, and Qwen goes on
// above the home unless one of the home's own dotenv files stops it there;
// so does this search.
func configIn(p *runner.Profile, workDir string) string {
	if len(p.ConfigFiles) == 0 {
		return ""
	}
	dir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		dir = filepath.Clean(workDir)
	}
	if p.ConfigToGitRoot {
		return configToRoot(p, dir)
	}
	home, stopsAtHome := "", true
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		home = sandbox.Resolve(h)
		stopsAtHome = home == filepath.Clean(h)
	}
	for {
		if dir == home {
			// Qwen stops here only for a file it can read (existsSync
			// follows links): a dangling link does not stop it.
			if stopsAtHome || slices.ContainsFunc(p.HomeStopFiles, func(name string) bool {
				return reachable(filepath.Join(dir, filepath.FromSlash(name)))
			}) {
				return ""
			}
		} else {
			for _, name := range p.ConfigFiles {
				if p := filepath.Join(dir, filepath.FromSlash(name)); exists(p) {
					return p
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// configToRoot returns the first configuration file of profile p's
// program found from dir up to and including its root, the nearest
// directory that gitRoot accepts, or "". Without a root only dir is
// searched: agy was recorded looking no further in either case. The home
// directory is searched like any other when it lies on the way.
func configToRoot(p *runner.Profile, dir string) string {
	dirs := []string{dir}
	for d := dir; !gitRoot(d); {
		parent := filepath.Dir(d)
		if parent == d {
			dirs = dirs[:1] // no root: the working directory only
			break
		}
		d = parent
		dirs = append(dirs, d)
	}
	for _, d := range dirs {
		for _, name := range p.ConfigFiles {
			if path := filepath.Join(d, filepath.FromSlash(name)); exists(path) {
				return path
			}
		}
	}
	return ""
}

// gitRoot reports whether dir is the root of a git work tree as git finds
// one: its .git is a git directory, or a file whose first line is
// "gitdir: <path>" naming one (a worktree). An empty directory or a file
// named .git does not end the search, since git looks past it; the program
// may too, and a task could make one to hide a file above it.
func gitRoot(dir string) bool {
	dotgit := filepath.Join(dir, ".git")
	info, err := os.Stat(dotgit)
	switch {
	case err != nil:
		return false
	case info.IsDir():
		return gitDir(dotgit)
	case !info.Mode().IsRegular() || info.Size() > 4096:
		return false
	}
	b, err := os.ReadFile(dotgit)
	if err != nil {
		return false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	target, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "gitdir: ")
	if !ok || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return gitDir(target)
}

// gitDir reports whether path is a git directory as git's own check has
// it: HEAD is a file holding a symbolic ref or an object name, and the
// common directory (path, or the one its commondir file names) has
// objects/ and refs/.
func gitDir(path string) bool {
	head, err := os.ReadFile(filepath.Join(path, "HEAD"))
	if err != nil {
		return false
	}
	h := strings.TrimSpace(string(head))
	if !strings.HasPrefix(h, "ref: refs/") && !objectName(h) {
		return false
	}
	common := path
	if b, err := os.ReadFile(filepath.Join(path, "commondir")); err == nil {
		c := strings.TrimSpace(string(b))
		if !filepath.IsAbs(c) {
			c = filepath.Join(path, c)
		}
		common = c
	}
	for _, sub := range []string{"objects", "refs"} {
		if info, err := os.Stat(filepath.Join(common, sub)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// objectName reports whether s is a SHA-1 or SHA-256 object name; git
// takes either case.
func objectName(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

func reachable(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
