//go:build unix

package worktree

import (
	"os"
	"os/exec"
	"strings"
)

// PathStatus asks git, in the current directory, for the status of paths
// (relative to it), untracked and ignored ones included. It returns each
// listed path, relative to the top of the work tree, with its two-letter
// porcelain code ("??" untracked, "!!" ignored, anything else changed),
// and the current directory's prefix in the work tree ("" at its top, else
// ending in a slash). An ignored directory is listed once, with a trailing
// slash. It fails outside a git work tree or without git.
func PathStatus(paths []string) (codes map[string]string, prefix string, err error) {
	args := append([]string{"--no-optional-locks", "status", "--porcelain", "-z", "--untracked-files=all", "--ignored", "--"}, paths...)
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	raw, err := cmd.Output()
	if err != nil {
		return nil, "", err
	}
	prefixRaw, err := exec.Command("git", "rev-parse", "--show-prefix").Output()
	if err != nil {
		return nil, "", err
	}
	codes = map[string]string{}
	entries := strings.Split(string(raw), "\x00")
	for i := 0; i < len(entries); i++ {
		en := entries[i]
		if len(en) < 4 {
			continue
		}
		code, p := en[:2], en[3:]
		if code[0] == 'R' || code[0] == 'C' {
			i++ // the entry after a rename or copy is its source path
		}
		codes[p] = code
	}
	return codes, strings.TrimSpace(string(prefixRaw)), nil
}
