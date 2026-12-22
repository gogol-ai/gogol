// Package group describes a group of runs, one per repository: the group
// file and its order, what the group records about its members, and the
// decisions a group command takes from those records. It starts no process
// and opens no database: the commands in internal/cli do, and the state is
// kept by internal/storage/sqlite.
package group

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Version is the only version of the group file.
const Version = "v1"

// File is a parsed group file. Members are in the order of the file; Order
// gives the order they run in.
type File struct {
	Path    string // absolute path of the file
	Name    string
	Members []Member
}

// Member is one repository of a group.
type Member struct {
	ID        string   `json:"id"`
	Dir       string   `json:"dir"`      // absolute
	Workflow  string   `json:"workflow"` // absolute
	DependsOn []string `json:"depends_on,omitempty"`
}

var memberID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// ValidationError lists every problem of a group file.
type ValidationError struct {
	Path     string
	Problems []string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: invalid group file:\n  - %s", e.Path, strings.Join(e.Problems, "\n  - "))
}

// Parse reads a group file. path is where it is (or was, for a frozen
// copy): dir is resolved against it and workflow against dir. Every problem
// is reported in one *ValidationError.
func Parse(data []byte, path string) (*File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	p := &parser{f: &File{Path: abs}}
	top := p.document(data)
	if top == nil {
		return p.fail()
	}
	members := p.top(top)
	if members == nil {
		return p.fail()
	}
	seen := map[string]bool{}
	for i, n := range members.Content {
		if m, ok := p.member(i, n, seen); ok {
			p.f.Members = append(p.f.Members, m)
		}
	}
	p.dependencies(seen)
	if len(p.problems) > 0 {
		return p.fail()
	}
	return p.f, nil
}

// parser collects a group file and every problem found in it.
type parser struct {
	f        *File
	problems []string
}

func (p *parser) bad(format string, a ...any) {
	p.problems = append(p.problems, fmt.Sprintf(format, a...))
}

func (p *parser) fail() (*File, error) {
	return nil, &ValidationError{Path: p.f.Path, Problems: p.problems}
}

// document decodes the one YAML document of the file and returns its
// top-level mapping; nil when there is none.
func (p *parser) document(data []byte) *yaml.Node {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		p.bad("not valid YAML: %v", err)
		return nil
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		p.bad("the file must be a mapping with version, name and members")
		return nil
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		p.bad("the file must hold one YAML document")
		return nil
	}
	return doc.Content[0]
}

// top reads the top-level keys and returns the members list; nil when it
// is not a non-empty list.
func (p *parser) top(top *yaml.Node) *yaml.Node {
	for _, k := range repeated(top) {
		p.bad("key %q is given more than once", k)
	}
	var members *yaml.Node
	version, haveVersion := "", false
	for k, v := range pairs(top) {
		switch k {
		case "version":
			version, haveVersion = str(v)
		case "name":
			name, ok := str(v)
			if !ok || strings.TrimSpace(name) == "" {
				p.bad("name must be a non-empty string (quote a value that reads as a number, a boolean or null)")
			}
			p.f.Name = v.Value
		case "members":
			members = v
		default:
			p.bad("unknown key %q (known: version, name, members)", k)
		}
	}
	if !haveVersion || version != Version {
		p.bad("version must be %q", Version)
	}
	if p.f.Name == "" && !containsPrefix(p.problems, "name ") {
		p.bad("name is required")
	}
	if members == nil || members.Kind != yaml.SequenceNode || len(members.Content) == 0 {
		p.bad("members must be a non-empty list")
		return nil
	}
	return members
}

// member reads the i-th member; ok is false when it is not a mapping.
// seen holds the ids of the members read before it, and gets its own.
func (p *parser) member(i int, n *yaml.Node, seen map[string]bool) (Member, bool) {
	who := fmt.Sprintf("member %d", i+1)
	if n.Kind != yaml.MappingNode {
		p.bad("%s: must be a mapping with id, dir and workflow", who)
		return Member{}, false
	}
	var m Member
	// The id first, so that every message can name the member.
	for k, v := range pairs(n) {
		if k == "id" && v.Kind == yaml.ScalarNode {
			m.ID = v.Value
			who = fmt.Sprintf("member %q", m.ID)
		}
	}
	for _, k := range repeated(n) {
		p.bad("%s: key %q is given more than once", who, k)
	}
	dir, wf := p.memberKeys(who, n, &m)
	switch {
	case m.ID == "":
		p.bad("%s: id is required", who)
	case !memberID.MatchString(m.ID):
		p.bad("%s: id must match [a-z][a-z0-9-]*", who)
	case seen[m.ID]:
		p.bad("%s: the id is used by more than one member", who)
	}
	seen[m.ID] = true
	if dir == "" && !has(n, "dir") {
		p.bad("%s: dir is required", who)
	} else if dir == "" && !containsPrefix(p.problems, who+": dir ") {
		p.bad("%s: dir must not be empty", who)
	}
	if wf == "" && !has(n, "workflow") {
		p.bad("%s: workflow is required", who)
	} else if wf == "" && !containsPrefix(p.problems, who+": workflow ") {
		p.bad("%s: workflow must not be empty", who)
	}
	m.Dir = resolve(filepath.Dir(p.f.Path), dir)
	m.Workflow = resolve(m.Dir, wf)
	return m, true
}

// memberKeys reads the keys of a member's mapping into m and returns its
// dir and workflow as written.
func (p *parser) memberKeys(who string, n *yaml.Node, m *Member) (dir, wf string) {
	text := func(k string, v *yaml.Node) string {
		got, ok := str(v)
		if !ok {
			p.bad("%s: %s must be a string (quote a value that reads as a number, a boolean or null)", who, k)
		}
		return got
	}
	for k, v := range pairs(n) {
		switch k {
		case "id":
			if _, ok := str(v); !ok {
				p.bad("%s: id must be a string", who)
			}
		case "dir":
			dir = text(k, v)
		case "workflow":
			wf = text(k, v)
		case "depends_on":
			if v.Kind != yaml.SequenceNode {
				p.bad("%s: depends_on must be a list of member ids", who)
				continue
			}
			for _, d := range v.Content {
				id, ok := str(d)
				if !ok {
					p.bad("%s: depends_on must be a list of member ids", who)
					continue
				}
				m.DependsOn = append(m.DependsOn, id)
			}
		default:
			p.bad("%s: unknown key %q (known: id, dir, workflow, depends_on)", who, k)
		}
	}
	return dir, wf
}

// dependencies checks that every member depends only on other members,
// each once, and, when nothing else is wrong, that there is no cycle.
func (p *parser) dependencies(seen map[string]bool) {
	for _, m := range p.f.Members {
		for i, d := range m.DependsOn {
			switch {
			case d == m.ID:
				p.bad("member %q: depends on itself", m.ID)
			case !seen[d]:
				p.bad("member %q: depends_on names %q, which is not a member", m.ID, d)
			case indexOf(m.DependsOn, d) != i:
				p.bad("member %q: depends_on names %q more than once", m.ID, d)
			}
		}
	}
	if len(p.problems) == 0 {
		if cycle := findCycle(p.f.Members); cycle != nil {
			p.bad("member %q: dependency cycle: %s", cycle[0], strings.Join(cycle, " -> "))
		}
	}
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// pairs iterates over the keys and values of a mapping node in order.
func pairs(n *yaml.Node) func(yield func(string, *yaml.Node) bool) {
	return func(yield func(string, *yaml.Node) bool) {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if !yield(n.Content[i].Value, n.Content[i+1]) {
				return
			}
		}
	}
}

// str is the value of a string scalar. A plain scalar that YAML reads as
// a number, a boolean or null is not one, and neither is an alias.
func str(n *yaml.Node) (string, bool) {
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" {
		return "", false
	}
	return n.Value, true
}

// has reports whether a mapping node has the key.
func has(n *yaml.Node, key string) bool {
	for k := range pairs(n) {
		if k == key {
			return true
		}
	}
	return false
}

// repeated lists the keys a mapping node gives more than once, in order.
func repeated(n *yaml.Node) []string {
	seen := map[string]int{}
	var out []string
	for k := range pairs(n) {
		if seen[k]++; seen[k] == 2 {
			out = append(out, k)
		}
	}
	return out
}

func containsPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func indexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return -1
}

// findCycle returns the ids of a dependency cycle, the first repeated at
// the end, or nil.
func findCycle(members []Member) []string {
	deps := map[string][]string{}
	for _, m := range members {
		deps[m.ID] = m.DependsOn
	}
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var path []string
	var visit func(id string) []string
	visit = func(id string) []string {
		switch state[id] {
		case done:
			return nil
		case visiting:
			i := indexOf(path, id)
			return append(append([]string{}, path[i:]...), id)
		}
		state[id] = visiting
		path = append(path, id)
		for _, d := range deps[id] {
			if c := visit(d); c != nil {
				return c
			}
		}
		path = path[:len(path)-1]
		state[id] = done
		return nil
	}
	for _, m := range members {
		if c := visit(m.ID); c != nil {
			return c
		}
	}
	return nil
}

// Order returns the members in the order they run: every member after the
// members it depends on, and members that dependencies do not order in the
// order of the file. The same file always gives the same order.
func Order(members []Member) []Member {
	placed := map[string]bool{}
	out := make([]Member, 0, len(members))
	for len(out) < len(members) {
		progressed := false
		for _, m := range members {
			if placed[m.ID] {
				continue
			}
			ready := true
			for _, d := range m.DependsOn {
				if !placed[d] {
					ready = false
					break
				}
			}
			if ready {
				placed[m.ID] = true
				out = append(out, m)
				progressed = true
				// Start over: an earlier member of the file may be ready now.
				break
			}
		}
		if !progressed {
			// A cycle or an unknown id; Parse rejects both.
			panic(errors.New("group: members cannot be ordered"))
		}
	}
	return out
}

// Transitive returns the ids of the members id depends on, directly or
// through others, in the order of members.
func Transitive(members []Member, id string) []string {
	deps := map[string][]string{}
	for _, m := range members {
		deps[m.ID] = m.DependsOn
	}
	need := map[string]bool{}
	var walk func(string)
	walk = func(m string) {
		for _, d := range deps[m] {
			if !need[d] {
				need[d] = true
				walk(d)
			}
		}
	}
	walk(id)
	var out []string
	for _, m := range members {
		if need[m.ID] {
			out = append(out, m.ID)
		}
	}
	return out
}

// Environment variables a member's commands get from the group.
const (
	EnvGroupID = "GOGOL_GROUP_ID"
	EnvMember  = "GOGOL_GROUP_MEMBER"
	EnvPrefix  = "GOGOL_GROUP_"
	EnvDir     = "GOGOL_GROUP_DIR_"
	// EnvLockFD names the descriptor of the operation's lock file in a
	// command the group started. It is not passed on to tasks.
	EnvLockFD = "GOGOL_GROUP_LOCK_FD"
)

// DirVar is the variable that gives a member the directory of the member
// id: GOGOL_GROUP_DIR_<ID>, the id in upper case with "-" replaced by "_".
// Ids have no "_", so two ids never share a variable.
func DirVar(id string) string {
	return EnvDir + strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
}
