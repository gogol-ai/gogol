//go:build darwin

package sandbox

import (
	"fmt"
	"path/filepath"
	"strings"
)

const sandboxExec = "/usr/bin/sandbox-exec"

func probeArgv() ([]string, error) {
	// With the least common operation of a profile: a system that does not
	// know it is refused at the start, not at the first attempt.
	return []string{sandboxExec, "-p", `(version 1)(allow default)(deny file-clone (literal "/dev/null"))`, "/usr/bin/true"}, nil
}

func probeHint() string {
	return " (macOS refuses a second sandbox: gogol cannot sandbox agents when it already runs inside one)"
}

func wrap(pl plan, program string, args []string) ([]string, error) {
	prof, err := pl.profile()
	if err != nil {
		return nil, err
	}
	return append([]string{sandboxExec, "-p", prof, program}, args...), nil
}

// sbplString quotes s as a Seatbelt string.
func sbplString(s string) (string, error) {
	if strings.ContainsAny(s, "\x00\n\r") {
		return "", fmt.Errorf("sandbox: invalid path %q", s)
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`, nil
}

// profile renders the plan as a Seatbelt profile: the last matching rule
// wins, so the rules go in the plan's order.
func (pl plan) profile() (string, error) {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n")
	rule := func(verb string, paths []string) error {
		if len(paths) == 0 {
			return nil
		}
		b.WriteString("(" + verb + " file-write*")
		for _, p := range paths {
			q, err := sbplString(p)
			if err != nil {
				return err
			}
			b.WriteString(" (subpath " + q + ")")
		}
		b.WriteString(")\n")
		return nil
	}
	// The terminal and null devices every program writes to.
	b.WriteString(`(allow file-write* (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (literal "/dev/dtracehelper") (regex #"^/dev/ttys[0-9]+$") (regex #"^/dev/fd/[0-9]+$"))` + "\n")
	for _, d := range pl.devices {
		q, err := sbplString(d)
		if err != nil {
			return "", err
		}
		b.WriteString("(allow file-write* (literal " + q + "))\n")
	}
	// Only the branch's own files. A missing directory above them (git
	// removes one it emptied by packing refs) may be created, not renamed
	// or removed: that would move the other branches in it.
	var refs []string
	for _, r := range pl.refs {
		refs = append(refs, r, r+".lock")
		q, err := sbplString(filepath.Dir(r))
		if err != nil {
			return "", err
		}
		b.WriteString("(allow file-write-create (literal " + q + "))\n")
	}
	for _, step := range []struct {
		verb  string
		paths []string
	}{{"allow", pl.writable}, {"allow", refs}, {"deny", pl.denied}, {"allow", pl.reopen}, {"deny", pl.protect},
		{"allow", pl.home}, {"deny", pl.protectAgain}, {"deny", pl.writableLinks()}} {
		if err := rule(step.verb, step.paths); err != nil {
			return "", err
		}
	}
	if err := pl.hideRules(&b); err != nil {
		return "", err
	}
	return b.String(), nil
}

// hideRules writes the last rules: the paths that can be neither read nor
// written. Seatbelt decides by a file's path at the time of the access, so a
// directory above such a path must be neither renamed, after which the path
// would have another name, nor cloned: clonefile copies a whole directory
// after a check of its top alone, and the copy could be read.
func (pl plan) hideRules(b *strings.Builder) error {
	if len(pl.hidden) == 0 {
		return nil
	}
	write := func(ops, match string, paths []string) error {
		b.WriteString("(deny " + ops)
		for _, p := range paths {
			q, err := sbplString(p)
			if err != nil {
				return err
			}
			b.WriteString(" (" + match + " " + q + ")")
		}
		b.WriteString(")\n")
		return nil
	}
	if err := write("file-read* file-write*", "subpath", pl.hidden); err != nil {
		return err
	}
	return write("file-write-unlink file-clone", "literal", pl.above)
}
