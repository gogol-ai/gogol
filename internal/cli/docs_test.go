//go:build unix

package cli_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/plan"
	"github.com/gogol-ai/gogol/internal/runner"
)

// docFiles are the Markdown files people read, relative to the root: the
// ones at the top, and every one below docs and examples, however deep.
func docFiles(t *testing.T, root string) []string {
	t.Helper()
	out := []string{"README.md", "CHANGELOG.md", "CONTRIBUTING.md", "SECURITY.md"}
	for _, dir := range []string{"docs", "examples"} {
		n := len(out)
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".md") {
				rel, _ := filepath.Rel(root, path)
				out = append(out, filepath.ToSlash(rel))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(out) == n {
			t.Fatalf("no Markdown files below %s", dir)
		}
	}
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// codeBlock is a fenced block of a Markdown file.
type codeBlock struct {
	line    int // of its opening fence, from 1
	lang    string
	text    string
	comment string // the HTML comment on the line before it, if any
}

// markdown is what the checks need of a Markdown file.
type markdown struct {
	prose  []string // the lines, those of code blocks empty
	blocks []codeBlock
}

var fenceRE = regexp.MustCompile("^ *(`{3,}|~{3,})(.*)$")

// parseMarkdown splits a file into prose and code blocks. A block that is
// not closed is an error: the rest of the page would show as code.
func parseMarkdown(text string) (markdown, error) {
	var md markdown
	var fence string
	var cur codeBlock
	var before string
	for i, line := range strings.Split(text, "\n") {
		m := fenceRE.FindStringSubmatch(line)
		switch {
		case fence != "":
			if m != nil && strings.HasPrefix(m[1], fence) && strings.TrimSpace(m[2]) == "" {
				md.blocks = append(md.blocks, cur)
				fence = ""
			} else {
				cur.text += line + "\n"
			}
			line = ""
		case m != nil:
			fence = m[1]
			cur = codeBlock{line: i + 1, lang: strings.TrimSpace(m[2])}
			if strings.HasPrefix(before, "<!--") {
				cur.comment = before
			}
			line = ""
		}
		md.prose = append(md.prose, line)
		if s := strings.TrimSpace(line); s != "" {
			before = s
		}
	}
	if fence != "" {
		return md, fmt.Errorf("line %d: the code block is not closed", cur.line)
	}
	return md, nil
}

var (
	headingRE    = regexp.MustCompile(`^#{1,6} +(.*)$`)
	headingLink  = regexp.MustCompile(`\[([^]]*)\]\([^)]*\)`)
	notInAnchor  = regexp.MustCompile(`[^\p{L}\p{N}_\- ]`)
	inlineLinkRE = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	schemeRE     = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:`)
)

// anchors are the fragments GitHub gives the headings: a repeated heading
// gets -1, -2 and so on.
func (md markdown) anchors() map[string]bool {
	out, seen := map[string]bool{}, map[string]int{}
	for _, line := range md.prose {
		m := headingRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		a := strings.ToLower(strings.TrimSpace(headingLink.ReplaceAllString(m[1], "$1")))
		a = strings.ReplaceAll(notInAnchor.ReplaceAllString(a, ""), " ", "-")
		n := seen[a]
		seen[a]++
		if n > 0 {
			a = fmt.Sprintf("%s-%d", a, n)
		}
		out[a] = true
	}
	return out
}

// Every relative link of the documentation leads to a file that exists,
// and to a heading of it, and every code block is closed.
func TestDocLinks(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	parsed := map[string]markdown{}
	for _, f := range docFiles(t, root) {
		md, err := parseMarkdown(fileText(t, filepath.Join(root, f)))
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		parsed[f] = md
	}
	for f, md := range parsed {
		for _, m := range inlineLinkRE.FindAllStringSubmatch(strings.Join(md.prose, "\n"), -1) {
			if schemeRE.MatchString(m[1]) {
				continue
			}
			target, anchor, _ := strings.Cut(m[1], "#")
			to := f
			if target != "" {
				to = filepath.ToSlash(filepath.Join(filepath.Dir(f), target))
			}
			if _, err := os.Stat(filepath.Join(root, to)); err != nil {
				t.Errorf("%s: the link %s leads to no file", f, m[1])
				continue
			}
			if anchor == "" {
				continue
			}
			if md, ok := parsed[to]; ok && !md.anchors()[anchor] {
				t.Errorf("%s: the link %s leads to no heading", f, m[1])
			}
		}
	}
}

var (
	topKeyRE     = regexp.MustCompile(`(?m)^([a-z_]+):`)
	taskListRE   = regexp.MustCompile(`(?m)^tasks:[ \t]*(#.*)?\n( *(#.*)?\n)* *- `)
	taskItemRE   = regexp.MustCompile(`^ *(#.*\n *)*- (\{ *)?id:`)
	taskIDRE     = regexp.MustCompile(`(?m)^ *- (?:\{ *)?id: *([a-z0-9-]+)`)
	dependsRE    = regexp.MustCompile(`depends_on: *\[([^]]*)\]`)
	promptFileRE = regexp.MustCompile(`(?m)prompt: *([\w./-]+\.md)`)
)

// The formats of configuration a YAML block of the documentation can show.
const (
	docWorkflow  = "workflow"
	docGroup     = "group file"
	docProvider  = "provider file"
	docProfile   = "planning profile"
	docRunner    = "runner file"
	docDecisions = "decisions file"
)

// profileKeys are the keys of a planning profile next to version.
var profileKeys = []string{"execution", "task", "group_checks", "instructions", "final", "lanes", "group_writes", "infer_dependencies"}

// docConfig says which format a YAML block shows, by the keys in its first
// column, and whether it shows the whole file: an excerpt has no version
// (a runner file has none, and is whole with its name and command). kind
// is empty for a block that shows none of the formats.
func docConfig(block string) (kind string, whole bool) {
	keys := map[string]bool{}
	for _, m := range topKeyRE.FindAllStringSubmatch(block, -1) {
		keys[m[1]] = true
	}
	any := func(names ...string) bool {
		return slices.ContainsFunc(names, func(k string) bool { return keys[k] })
	}
	whole = keys["version"]
	switch {
	case keys["members"]:
		return docGroup, whole
	case any("decisions"):
		return docDecisions, keys["task"]
	case any("program", "unit", "files"):
		return docProvider, whole
	case keys["command"] && !keys["tasks"]:
		return docRunner, keys["name"]
	case taskListRE.MatchString(block), taskItemRE.MatchString(block):
		return docWorkflow, whole
	case any(profileKeys...) && !keys["tasks"]:
		return docProfile, whole
	}
	return "", false
}

// completeWorkflow makes a whole workflow of an excerpt: it adds the header
// and the tasks the excerpt depends on and does not show.
func completeWorkflow(block string) string {
	if !taskListRE.MatchString(block) {
		block = "tasks:\n" + block
	}
	block = "version: v1\nname: example\n" + block
	var ids []string
	for _, m := range taskIDRE.FindAllStringSubmatch(block, -1) {
		ids = append(ids, m[1])
	}
	for _, m := range dependsRE.FindAllStringSubmatch(block, -1) {
		for _, id := range strings.Split(m[1], ",") {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
				block += "  - {id: " + id + ", executor: shell, command: \"true\"}\n"
			}
		}
	}
	return block
}

// checkDocWorkflow validates a workflow next to a copy of the examples, so
// their runners, prompts and schemas are at hand. A whole workflow is
// validated as it is written: the tasks it depends on and the prompts it
// names must be there. Only an excerpt is completed. files are the ones the
// page tells the reader to write, which no example has.
func checkDocWorkflow(t *testing.T, root, wf string, whole bool, files []string) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(root, "examples"))); err != nil {
		t.Fatal(err)
	}
	if !whole {
		wf = completeWorkflow(wf)
		for _, m := range promptFileRE.FindAllStringSubmatch(wf, -1) {
			files = append(files, m[1])
		}
	}
	for _, f := range files {
		if p := filepath.Join(dir, filepath.FromSlash(f)); !exists(p) {
			writeFile(t, p, "Do it.\n", 0o644)
		}
	}
	path := filepath.Join(dir, "doc.yaml")
	writeFile(t, path, wf, 0o644)
	if out, errOut, code := gogol(t, dir, "validate", path); code != 0 {
		return fmt.Errorf("%s%s", out, errOut)
	}
	return nil
}

// checkDocConfig reads a block with the parser of its format.
func checkDocConfig(t *testing.T, root, kind string, b codeBlock, whole bool) error {
	t.Helper()
	text := b.text
	if kind == docWorkflow {
		var files []string
		if list, ok := strings.CutPrefix(b.comment, "<!-- with files: "); ok {
			files = strings.Split(strings.TrimSuffix(list, " -->"), ", ")
		}
		return checkDocWorkflow(t, root, text, whole, files)
	}
	if !whole {
		return fmt.Errorf("an excerpt: show the whole file, or mark the block as not validated")
	}
	var err error
	switch kind {
	case docGroup:
		_, err = group.Parse([]byte(text), filepath.Join(t.TempDir(), "group.yaml"))
	case docProvider:
		_, err = plan.DecodeProvider(strings.NewReader(text))
	case docProfile:
		_, err = plan.ParseProfile("profile.yaml", []byte(text))
	case docRunner:
		_, err = runner.Decode(strings.NewReader(text))
	case docDecisions:
		_, err = engine.ParseDecisionsFile("decisions.yaml", []byte(text))
	}
	return err
}

// Every YAML block of the documentation shows configuration that is valid:
// a workflow, whole or in part, or a whole group file, provider file,
// planning profile, runner file or decisions file. A block that is not
// meant to be is marked for the check with a comment on the line before
// it: <!-- not validated: REASON -->. A block the check cannot place
// fails, so no example goes unchecked without a reason. A whole workflow
// that names files no example has, lists them the same way:
// <!-- with files: PATH, PATH -->.
func TestDocConfigsValidate(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	found := map[string]int{}
	for _, f := range docFiles(t, root) {
		md, _ := parseMarkdown(fileText(t, filepath.Join(root, f)))
		for _, b := range md.blocks {
			if b.lang != "yaml" || strings.HasPrefix(b.comment, "<!-- not validated: ") {
				continue
			}
			kind, whole := docConfig(b.text)
			if kind == "" {
				t.Errorf("%s:%d: a YAML block of no known format: mark it as not validated", f, b.line)
				continue
			}
			found[kind]++
			if err := checkDocConfig(t, root, kind, b, whole); err != nil {
				t.Errorf("%s:%d: the %s is not valid:\n%v", f, b.line, kind, err)
			}
		}
	}
	// A format the check stopped finding is a format it stopped checking.
	for kind, least := range map[string]int{docWorkflow: 10, docGroup: 1, docProvider: 1, docProfile: 1, docRunner: 1, docDecisions: 1} {
		if found[kind] < least {
			t.Errorf("only %d blocks with a %s found in the documentation, want %d", found[kind], kind, least)
		}
	}
}

// tableRow is the row of a Markdown table whose first cell is `name`, as
// the code words of each further cell, or nil.
func tableRow(text, header, name string) [][]string {
	_, table, ok := strings.Cut(text, header)
	if !ok {
		return nil
	}
	for _, line := range strings.Split(table, "\n") {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if strings.TrimSpace(cells[0]) != "`"+name+"`" {
			continue
		}
		var out [][]string
		for _, c := range cells[1:] {
			var words []string
			for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(c, -1) {
				words = append(words, m[1])
			}
			slices.Sort(words)
			out = append(out, words)
		}
		return out
	}
	return nil
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

var cellWordRE = regexp.MustCompile(`^[a-z]+`)

// The tables of the built-in runners name every built-in runner with what
// a task may, must and may not set for it, and with the modes and tools it
// has.
func TestDocRunnerTables(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	tasks := fileText(t, filepath.Join(root, "docs", "agent-tasks.md"))
	review := fileText(t, filepath.Join(root, "docs", "review.md"))
	builtins := runner.New("", "").List()
	if len(builtins) == 0 {
		t.Fatal("no built-in runners")
	}
	const header = "| Runner | `permission_mode` | `allowed_tools` | `max_budget_usd` |"
	for _, l := range builtins {
		// A cell starts with whether a task sets the field, by the
		// option of the runner that takes it.
		support := func(option string) string {
			switch _, has := l.Spec.Options[option]; {
			case slices.Contains(l.Spec.Requires, option):
				return "required"
			case has:
				return "optional"
			}
			return "no"
		}
		want := []string{support("permission_mode"), support("tools"), support("budget")}
		var got []string
		for _, line := range strings.Split(tasks, "\n") {
			if cells := strings.Split(strings.Trim(line, "| "), "|"); len(cells) == 4 && strings.TrimSpace(cells[0]) == "`"+l.Name+"`" {
				for _, c := range cells[1:] {
					got = append(got, cellWordRE.FindString(strings.TrimSpace(c)))
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("docs/agent-tasks.md: permission_mode, allowed_tools and max_budget_usd of %s are %q, want %q", l.Name, got, want)
		}
		if row := tableRow(tasks, header, l.Name); len(row) == 0 || !slices.Equal(row[0], sorted(l.Spec.PermissionModes)) {
			t.Errorf("docs/agent-tasks.md: the modes of %s are %q, want %q", l.Name, row, l.Spec.PermissionModes)
		}
		row := tableRow(review, "| Built-in runner | Modes | Tools |", l.Name)
		ro := l.Spec.ReadOnly
		if ro == nil {
			if row != nil {
				t.Errorf("docs/review.md names %s, which has no read-only mode", l.Name)
			}
			continue
		}
		if len(row) != 2 || !slices.Equal(row[0], sorted(ro.PermissionModes)) || !slices.Equal(row[1], sorted(ro.Tools)) {
			t.Errorf("docs/review.md: the read-only modes and tools of %s are %q, want %q and %q", l.Name, row, ro.PermissionModes, ro.Tools)
		}
	}
	// A table with a row for a runner that is not built in is stale too.
	_, table, _ := strings.Cut(tasks, header)
	table, _, _ = strings.Cut(table, "\n\n")
	if rows := strings.Count(table, "\n") - 1; rows != len(builtins) {
		t.Errorf("docs/agent-tasks.md: the table has %d runners, %d are built in", rows, len(builtins))
	}
}
