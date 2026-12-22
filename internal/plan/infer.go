package plan

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/glob"
)

// An area is what a unit may touch, as far as a plan can tell: the
// entries of its write area and the paths its tasks name. An area without
// entries is the whole tree.
type area []areaEntry

// areaEntry is one path pattern of an area and where it came from, for the
// comment on a dependency inferred from it.
type areaEntry struct {
	glob  string
	shown string // as the comment shows it: the pattern, or the named path
	named bool   // named by a task, not part of the write area
}

// wholeTree stands for the area of a unit that has no entry.
var wholeTree = area{{glob: "**"}}

// codeSpanRE finds the text of Markdown code spans of one backtick.
var codeSpanRE = regexp.MustCompile("`([^`\n]+)`")

// pathRE is what a named path may consist of.
var pathRE = regexp.MustCompile(`^[A-Za-z0-9_.@+~*?\[\]/-]+$`)

// extRE is a last element with an extension: something, a dot, and letters
// or digits.
var extRE = regexp.MustCompile(`[^./][^/]*\.[A-Za-z0-9]+$`)

// unitAreas is the area of every unit, finished ones included, by unit
// number, for a profile that infers dependencies; nil otherwise, and then
// nothing is inferred.
func unitAreas(s *Spec, p *Profile) map[int]area {
	if !p.InferDependencies {
		return nil
	}
	var common []string
	if w := mapValue(p.Task, "writes"); w != nil && w.Kind == yaml.SequenceNode {
		for _, n := range w.Content {
			common = append(common, n.Value)
		}
	}
	ignored := map[string]bool{}
	for _, src := range s.Sources {
		ignored[src.Path] = true
		ignored[path.Base(src.Path)] = true
	}
	tasksFiles := map[string]bool{}
	for _, t := range s.Tasks {
		ignored[t.Path] = true
		ignored[path.Base(t.Path)] = true
		tasksFiles[t.Path] = true
	}

	areas := map[int]area{}
	for _, u := range s.Units {
		writes := common
		if gw, ok := p.GroupWrites[u.Number]; ok {
			writes = gw
		}
		var a area
		seen := map[string]bool{}
		add := func(e areaEntry) {
			if !seen[e.glob] {
				seen[e.glob] = true
				a = append(a, e)
			}
		}
		for _, g := range writes {
			if !tasksFiles[g] {
				add(areaEntry{glob: g, shown: g})
			}
		}
		for _, it := range u.Items {
			for _, np := range namedPaths(it.Text) {
				if ignored[np] {
					continue
				}
				add(areaEntry{glob: np, shown: np, named: true})
				add(areaEntry{glob: np + "/**", shown: np, named: true})
			}
		}
		if len(a) == 0 {
			a = wholeTree
		}
		areas[u.Number] = a
	}
	return areas
}

// wellKnownFiles are file names without an extension that a bare word in
// a task's text is taken to name, as in "Add a target to the Makefile".
var wellKnownFiles = map[string]bool{
	"Makefile": true, "GNUmakefile": true, "Dockerfile": true, "Containerfile": true,
	"Justfile": true, "Rakefile": true, "Gemfile": true, "Procfile": true,
	"Jenkinsfile": true, "Vagrantfile": true, "LICENSE": true, "README": true,
	"CODEOWNERS": true,
}

// namedPaths returns the paths text names, in order. A code span names a
// path when it is one word of path characters that does not start with
// "-": `internal/cli/plan.go`, `Makefile`, `scripts/`, and also a name
// such as `FormatAmount`, which can only add order between groups that
// both name it. A bare word names a path when it holds a "/" and ends in
// an extension or a "/", or is a well-known file name such as Makefile.
// A leading "./" and a trailing "/" are dropped.
func namedPaths(text string) []string {
	var out []string
	keep := func(w string, bare bool) {
		w = strings.TrimSpace(w)
		if bare {
			w = strings.TrimRight(w, ".,;:!?)")
			w = strings.TrimLeft(w, "(")
			named := strings.Contains(w, "/") && (strings.HasSuffix(w, "/") || extRE.MatchString(w))
			if !named && !wellKnownFiles[w] {
				return
			}
		}
		if strings.HasPrefix(w, "-") {
			return // a command-line flag
		}
		for strings.HasPrefix(w, "./") {
			w = w[2:]
		}
		w = strings.TrimRight(w, "/")
		if w == "" || !pathRE.MatchString(w) || glob.Validate(w) != nil {
			return
		}
		out = append(out, w)
	}
	for _, m := range codeSpanRE.FindAllStringSubmatch(text, -1) {
		keep(m[1], false)
	}
	for _, w := range strings.Fields(codeSpanRE.ReplaceAllString(text, " ")) {
		keep(w, true)
	}
	return out
}

// meet returns an entry of a and one of b that some path could match both,
// or ok false when there is none.
func meet(a, b area) (ea, eb areaEntry, ok bool) {
	for _, x := range a {
		for _, y := range b {
			if glob.Overlap(x.glob, y.glob) {
				return x, y, true
			}
		}
	}
	return areaEntry{}, areaEntry{}, false
}

// inferredReason is the comment on a dependency of unit u on unit d whose
// areas meet at the entries eu and ed.
func inferredReason(u int, eu areaEntry, d int, ed areaEntry) string {
	return "inferred: " + entryText(d, ed) + ", " + entryText(u, eu)
}

func entryText(n int, e areaEntry) string {
	if e == wholeTree[0] {
		return fmt.Sprintf("%s has no area (the whole tree)", TaskID(n))
	}
	if e.named {
		return fmt.Sprintf("%s names %s", TaskID(n), e.shown)
	}
	return fmt.Sprintf("%s writes %s", TaskID(n), e.shown)
}
