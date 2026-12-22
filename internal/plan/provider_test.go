package plan

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const stepsProvider = `version: v1
name: steps
tasks: tasks.md
unit:
  noun: step
  heading: "## Step {number}: {title}"
`

func decode(t *testing.T, text string) (*ProviderFile, error) {
	t.Helper()
	return DecodeProvider(strings.NewReader(text))
}

func TestDecodeMinimalProvider(t *testing.T) {
	p, err := decode(t, stepsProvider)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "steps" || strings.Join(p.Tasks, ",") != "tasks.md" || p.Noun != "step" || p.LeadingZeros || len(p.Files) != 0 {
		t.Fatalf("provider = %+v", p)
	}
	if string(p.Data) != stepsProvider {
		t.Fatal("Data is not the file as read")
	}
}

func TestDecodeFullProvider(t *testing.T) {
	p, err := decode(t, stepsProvider+`  leading_zeros: accept
files:
  - path: plan.md
    note: the plan
    required: true
    non_empty: true
  - under: specs
    named: spec.md
    note: a spec
  - first_of: [a/b.md, c.md]
    root: project
    note: the principles
`)
	if err != nil {
		t.Fatal(err)
	}
	if !p.LeadingZeros || len(p.Files) != 3 {
		t.Fatalf("provider = %+v", p)
	}
	if e := p.Files[0]; e.Path != "plan.md" || !e.Required || !e.NonEmpty || e.Root != RootSpecification || e.Note != "the plan" {
		t.Errorf("entry 1 = %+v", e)
	}
	if e := p.Files[1]; e.Under != "specs" || e.Named != "spec.md" || e.Root != RootSpecification {
		t.Errorf("entry 2 = %+v", e)
	}
	if e := p.Files[2]; len(e.FirstOf) != 2 || e.FirstOf[0] != "a/b.md" || e.Root != RootProject {
		t.Errorf("entry 3 = %+v", e)
	}
}

// with returns the minimal provider with one line replaced or, when old is
// empty, text appended.
func with(old, new string) string {
	if old == "" {
		return stepsProvider + new
	}
	if !strings.Contains(stepsProvider, old) {
		panic("no line " + old)
	}
	return strings.Replace(stepsProvider, old, new, 1)
}

func entryWith(body string) string { return stepsProvider + "files:\n" + body }

func TestInvalidProviderFiles(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		// Provider file
		{"unknown key", with("", "command: make\n"), `line 7: unknown key "command"`},
		{"unknown key in unit", with("", "  pattern: x\n"), `line 7: unknown key "pattern" in unit`},
		{"unknown key in an entry", entryWith("  - path: a.md\n    note: n\n    glob: x\n"), `line 10: unknown key "glob" in files entry 1`},
		{"anchor", with("", "files:\n  - &a {path: a.md, note: n}\n  - *a\n"), "line 8: YAML anchors"},
		{"merge key", with("", "files:\n  - {<<: {path: a.md}, note: n}\n"), "merge keys"},
		{"no version", with("version: v1\n", ""), "version is missing"},
		{"another version", with("version: v1", "version: v4"), `line 1: version: "v4" is not supported (this gogol reads v1, v2 and v3)`},
		{"no name", with("name: steps\n", ""), "name is missing"},
		{"no tasks", with("tasks: tasks.md\n", ""), "tasks is missing"},
		{"no unit", "version: v1\nname: steps\ntasks: tasks.md\n", "unit is missing"},
		{"no heading", with("  heading: \"## Step {number}: {title}\"\n", ""), "unit.heading is missing"},
		{"empty file", "", "the file is empty"},
		{"a list", "- a\n", "must be a mapping"},
		{"two documents", stepsProvider + "---\n" + stepsProvider, "more than one YAML document"},
		{"a key twice", with("", "name: steps\n"), `key "name" is given twice`},
		{"files not a list", with("", "files: {path: a.md}\n"), "files: must be a list"},

		// Values of a provider file
		{"name with a capital", with("name: steps", "name: Steps"), `name: "Steps" is not a provider name`},
		{"name with a path", with("name: steps", "name: ../steps"), "is not a provider name"},
		{"name not a string", with("name: steps", "name: 5"), "name must be a string"},
		{"noun empty", with("noun: step", `noun: ""`), `line 5: unit.noun: "" must be one word`},
		{"noun null", with("noun: step", "noun: null"), "line 5: unit.noun must be a string"},
		{"noun without a value", with("noun: step", "noun:"), "line 5: unit.noun must be a string"},
		{"noun with a capital", with("noun: step", "noun: Phase"), `unit.noun: "Phase" must be one word`},
		{"noun with a space", with("noun: step", "noun: work item"), "unit.noun"},
		{"noun with a digit", with("noun: step", "noun: step1"), "unit.noun"},
		{"noun with a hyphen", with("noun: step", "noun: step-one"), "unit.noun"},
		{"noun a list", with("noun: step", "noun: [step]"), "unit.noun must be a string"},
		{"heading of two lines", with(`heading: "## Step {number}: {title}"`, `heading: "## Step {number}:\n{title}"`), "must be one line"},
		{"leading_zeros", with("", "  leading_zeros: maybe\n"), `unit.leading_zeros: "maybe" must be refuse or accept`},
		{"note missing", entryWith("  - path: a.md\n"), "files entry 1.note is missing"},
		{"note empty", entryWith("  - path: a.md\n    note: \"\"\n"), "files entry 1: note: must be one non-empty line"},
		{"note of two lines", entryWith("  - path: a.md\n    note: \"a\\nb\"\n"), "note: must be one non-empty line"},
		{"note with a tab", entryWith("  - path: a.md\n    note: \"a\\tb\"\n"), "note: must be one non-empty line"},
		{"unknown root", entryWith("  - path: a.md\n    note: n\n    root: home\n"), `root: "home" must be specification or project`},
		{"named without under", entryWith("  - path: spec.md\n    named: spec.md\n    note: n\n"), "named: goes with under only"},
		{"named with a slash", entryWith("  - under: specs\n    named: a/spec.md\n    note: n\n"), `named: "a/spec.md" must be one file name`},
		{"empty first_of", entryWith("  - first_of: []\n    note: n\n"), "first_of: must be a list of at least one path"},
		{"first_of not a list", entryWith("  - first_of: a.md\n    note: n\n"), "first_of: must be a list"},
		{"required not a boolean", entryWith("  - path: a.md\n    note: n\n    required: sometimes\n"), "required must be true or false"},

		// Files a prompt names
		{"two kinds", entryWith("  - path: a.md\n    under: b\n    note: n\n"), "line 8: files entry 1: must have exactly one of path, under and first_of"},
		{"no kind", entryWith("  - note: n\n"), "must have exactly one of"},
		{"an entry that is a string", entryWith("  - a.md\n"), "files entry 1 must be a mapping"},

		// Required files
		{"required with under", entryWith("  - under: a\n    note: n\n    required: true\n"), "required: goes with path only"},
		{"required with first_of", entryWith("  - first_of: [a]\n    note: n\n    required: true\n"), "required: goes with path only"},
		{"non_empty without required", entryWith("  - path: a.md\n    note: n\n    non_empty: true\n"), "non_empty: needs required: true"},

		// Paths in a provider file
		{"parent directory", entryWith("  - path: ../shared/rules.md\n    note: n\n"), `path: "../shared/rules.md": the path must not have a ".." element`},
		{"absolute tasks", with("tasks: tasks.md", "tasks: /etc/tasks.md"), `line 3: tasks: "/etc/tasks.md": the path must be relative`},
		{"dot element", entryWith("  - under: ./a\n    note: n\n"), `must not have a "." element`},
		{"doubled slash", entryWith("  - first_of: [a//b]\n    note: n\n"), "empty element"},
		{"trailing slash", entryWith("  - under: a/\n    note: n\n"), "empty element"},
		{"empty path", entryWith("  - path: \"\"\n    note: n\n"), "the path is empty"},
		{"tasks with a class", with("tasks: tasks.md", `tasks: "tasks[1].md"`), "must not hold the pattern characters"},
		{"tasks with a star", with("tasks: tasks.md", `tasks: "tasks*.md"`), "must not hold the pattern characters"},
		{"tasks with a question mark", with("tasks: tasks.md", `tasks: "tasks?.md"`), "must not hold the pattern characters"},
		{"tasks with a backslash", with("tasks: tasks.md", `tasks: 'a\b.md'`), "must not hold the pattern characters"},
		{"tasks with a closing bracket", with("tasks: tasks.md", `tasks: "a]b.md"`), "must not hold the pattern characters"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decode(t, c.text)
			if err == nil {
				t.Fatal("the file was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not hold %q", err, c.want)
			}
		})
	}
}

func heading(t *testing.T, tmpl string, zeros bool) TaskList {
	t.Helper()
	l, err := headingList(tmpl, "unit", zeros)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestHeadingTemplate(t *testing.T) {
	phase := heading(t, "## Phase {number}: {title}", true)
	cases := []struct {
		line  string
		num   int
		title string
		ok    bool
	}{
		{"## Phase 2:  Storage", 2, "Storage", true},
		{"## Phase 2:", 2, "", true},
		{"##\tPhase\t3:\tWith tabs", 3, "With tabs", true},
		{"## Phase 01: Setup", 1, "Setup", true},
		{"## Phase N: Polish", 0, "", false},
		{"## Notes", 0, "", false},
		{"### Phase 2: Deeper", 0, "", false},
		{"# Phase 2: Higher", 0, "", false},
		{"## Phase 2 : Spaced", 0, "", false},
		{"## Phase 2:NoSpace", 0, "", false},
		{"##Phase 2: X", 0, "", false},
	}
	for _, c := range cases {
		num, title, ok, err := phase.Unit(c.line)
		if err != nil || ok != c.ok || num != c.num || title != c.title {
			t.Errorf("%q: got %d %q %v %v, want %d %q %v", c.line, num, title, ok, err, c.num, c.title, c.ok)
		}
	}
	group := heading(t, "## {number}. {title}", false)
	if num, title, ok, err := group.Unit("## 3."); err != nil || !ok || num != 3 || title != "" {
		t.Errorf("## 3.: %d %q %v %v", num, title, ok, err)
	}
	if phase.Example != "## Phase 1: Title" || group.Example != "## 1. Title" {
		t.Errorf("examples: %q, %q", phase.Example, group.Example)
	}
	// Without {title} the line must match as a whole.
	bare := heading(t, "## Milestone {number}", false)
	if _, _, ok, _ := bare.Unit("## Milestone 4"); !ok {
		t.Error("## Milestone 4 does not match")
	}
	if _, _, ok, _ := bare.Unit("## Milestone 4 and more"); ok {
		t.Error("a line with more text matches a template without {title}")
	}
	// Literal text is literal: a dot is not "any character".
	if _, _, ok, _ := group.Unit("## 3x Title"); ok {
		t.Error("the dot of the template matched another character")
	}
}

func TestHeadingTemplateRefused(t *testing.T) {
	for tmpl, want := range map[string]string{
		"### {number}. {title}":       `level 3 needs version: v2`,
		"{number}. {title}":           `must start with "## "`,
		"## Phase: {title}":           "{number} exactly once",
		"## {number} of {number}":     "{number} exactly once",
		"## {title} {number}":         "{title} may appear once, as the last thing",
		"## {number}:{title}":         "{title} may appear once, as the last thing",
		"## {number} {title} {title}": "{title} may appear once",
		"## {number} {name}":          "a brace may appear only",
		"## Step {number}} {title}":   "a brace may appear only",
		"## 1{number}. {title}":       "a digit next to {number}",
		"## {number}0 {title}":        "a digit next to {number}",
		"## Step {number}: ":          "a space at the end",
		"## Step\t{number}: {title}":  "must be one line",
		"## Step {number}:\n{title}":  "must be one line",
	} {
		if _, err := headingList(tmpl, "unit", false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", tmpl, err, want)
		}
	}
}

func TestLeadingZeros(t *testing.T) {
	refuse := heading(t, "## {number}. {title}", false)
	_, _, _, err := refuse.Unit("## 01. Parser")
	if err == nil || !strings.Contains(err.Error(), `unit number "01": write it without leading zeros (1)`) {
		t.Fatalf("err = %v", err)
	}
	accept := heading(t, "## Phase {number}: {title}", true)
	if num, _, ok, err := accept.Unit("## Phase 01: Setup"); err != nil || !ok || num != 1 {
		t.Fatalf("%d %v %v", num, ok, err)
	}
	if _, _, _, err := accept.Unit("## Phase 99999999999999999999: X"); err == nil || !strings.Contains(err.Error(), "is too large") {
		t.Fatalf("err = %v", err)
	}
	// The default of a provider file is the strict one.
	p, err := decode(t, stepsProvider)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := p.list.Unit("## Step 07: X"); err == nil {
		t.Fatal("leading zeros accepted by default")
	}
}

// The two templates of the built-in providers match exactly the lines the
// expressions matched that the providers were written with, and give the
// same number and title.
func TestBuiltinTemplatesEqualTheOldExpressions(t *testing.T) {
	old := map[string]*regexp.Regexp{
		"## {number}. {title}":       regexp.MustCompile(`^##[ \t]+(\d+)\.(?:[ \t]+(.*))?$`),
		"## Phase {number}: {title}": regexp.MustCompile(`^##[ \t]+Phase[ \t]+(\d+):(?:[ \t]+(.*))?$`),
	}
	var lines []string
	for _, prefix := range []string{"##", "###", "#", "## ", "##\t", "##  \t "} {
		for _, word := range []string{"", "Phase", "Phase ", "Phase\t", "Phase  ", "phase ", "Phases "} {
			for _, num := range []string{"1", "12", "007", "N", "", "1a"} {
				for _, sep := range []string{".", ":", "", " .", " :", ".:", ")"} {
					for _, title := range []string{"", " Title", "\tTitle", "  Two words", "Title", " ", " [x] box"} {
						lines = append(lines, prefix+word+num+sep+title)
					}
				}
			}
		}
	}
	lines = append(lines, "## Phase N: Polish", "## Phase N:", "## 1. Setup (D1)", "## Notes", "")
	for tmpl, re := range old {
		list := heading(t, tmpl, true)
		for _, raw := range lines {
			line := NormalLine(raw)
			m := re.FindStringSubmatch(line)
			num, title, ok, err := list.Unit(line)
			if err != nil {
				t.Fatalf("%s on %q: %v", tmpl, line, err)
			}
			if ok != (m != nil) {
				t.Errorf("%s on %q: template matches %v, expression %v", tmpl, line, ok, m != nil)
				continue
			}
			if m == nil {
				continue
			}
			if want, _ := strconv.Atoi(m[1]); num != want || title != strings.TrimSpace(m[2]) {
				t.Errorf("%s on %q: got %d %q, want %d %q", tmpl, line, num, title, want, strings.TrimSpace(m[2]))
			}
		}
	}
	if len(lines) < 5000 {
		t.Fatalf("only %d lines compared", len(lines))
	}
}

// No noun a provider file may have makes the generator fail on it: it
// capitalises the first letter in the "Builds on" section.
func TestGenerateWithAnyValidNoun(t *testing.T) {
	prof, err := ParseProfile("p.yaml", []byte(minimalProfile))
	if err != nil {
		t.Fatal(err)
	}
	for _, noun := range []string{"x", "step", "milestone"} {
		if !unitNounRE.MatchString(noun) {
			t.Fatalf("%q is not a valid noun", noun)
		}
		for name, units := range map[string][]Unit{
			"dependent":   {unit(1, "A", todo("1.1 a")), unit(2, "B", todo("2.1 b")).on(1)},
			"independent": {unit(1, "A", todo("1.1 a")).on(), unit(2, "B", todo("2.1 b")).on()},
		} {
			s := spec(units...)
			s.UnitNoun = noun
			out, err := Generate(s, prof, t.TempDir())
			if err != nil {
				t.Fatalf("%s, %s: %v", noun, name, err)
			}
			if name == "dependent" {
				want := "- " + strings.ToUpper(noun[:1]) + noun[1:] + " 1: A"
				if !strings.Contains(string(out.Prompts[1].Data), want) {
					t.Errorf("%s: the prompt lacks %q", noun, want)
				}
			}
		}
	}
	for _, noun := range []string{"", "Step", "work item", "step1"} {
		if unitNounRE.MatchString(noun) {
			t.Errorf("%q passes as a noun", noun)
		}
	}
}

const programProvider = `version: v3
name: backlog
program:
  command: [tools/backlog-provider, --strict]
  protocol: 1
`

func TestDecodeProgramProvider(t *testing.T) {
	p, err := decode(t, programProvider)
	if err != nil {
		t.Fatal(err)
	}
	if p.Program == nil || strings.Join(p.Program.Command, " ") != "tools/backlog-provider --strict" || p.Program.Protocol != 1 || p.Program.Timeout != DefaultProgramTimeout {
		t.Fatalf("program = %+v", p.Program)
	}
	if len(p.Tasks) != 0 || p.Heading != "" || len(p.Files) != 0 {
		t.Errorf("a program provider has a format: %+v", p)
	}
	if p.TasksDescription() != "program: tools/backlog-provider --strict" || !strings.Contains(p.UnitDescription(), "--allow-provider-exec") {
		t.Errorf("listing: %q, %q", p.TasksDescription(), p.UnitDescription())
	}
	p, err = decode(t, programProvider+"  timeout: 30s\n")
	if err != nil || p.Program.Timeout.String() != "30s" {
		t.Fatalf("timeout: %v, %+v", err, p)
	}
	// A v3 file without a program is a v2 file.
	if _, err := decode(t, strings.Replace(stepsProvider, "version: v1", "version: v3", 1)+"  item: \"{number}. {title}\"\n"); err == nil {
		t.Error("two shapes of a unit were accepted")
	}
	p, err = decode(t, "version: v3\nname: kiro\ntasks: [a.md, b.md]\nunit:\n  noun: task\n  item: \"{number}. {title}\"\n")
	if err != nil || p.Program != nil || len(p.Tasks) != 2 {
		t.Fatalf("a v3 file with a format: %v, %+v", err, p)
	}
}

func TestInvalidProgramProviders(t *testing.T) {
	cases := []struct{ name, text, want string }{
		{"with tasks", programProvider + "tasks: tasks.md\n", "line 6: tasks: a provider file with program has no tasks, unit or files"},
		{"with unit", programProvider + "unit:\n  noun: step\n  heading: \"## {number}. {title}\"\n", "line 6: unit: a provider file with program"},
		{"with files", programProvider + "files: []\n", "line 6: files: a provider file with program"},
		{"in v1", strings.Replace(programProvider, "v3", "v1", 1), "line 3: program needs version: v3"},
		{"in v2", strings.Replace(programProvider, "v3", "v2", 1), "line 3: program needs version: v3"},
		{"protocol 2", strings.Replace(programProvider, "protocol: 1", "protocol: 2", 1), `line 5: program.protocol: "2" is not supported (this gogol speaks protocol 1)`},
		{"protocol as a string", strings.Replace(programProvider, "protocol: 1", `protocol: "1"`, 1), "program.protocol"},
		{"no protocol", strings.Replace(programProvider, "  protocol: 1\n", "", 1), "program.protocol is missing"},
		{"empty command", strings.Replace(programProvider, "[tools/backlog-provider, --strict]", "[]", 1), "line 4: program.command: must be a non-empty list"},
		{"command as a string", strings.Replace(programProvider, "[tools/backlog-provider, --strict]", "tools/backlog-provider", 1), "program.command: must be a non-empty list"},
		{"empty element", strings.Replace(programProvider, "--strict", `""`, 1), "program.command: item 2 must not be empty"},
		{"NUL in an element", strings.Replace(programProvider, "--strict", `"a\0b"`, 1), "program.command: item 2 must not be empty or hold a NUL byte"},
		{"number in a command", strings.Replace(programProvider, "--strict", "3", 1), "program.command: item 2 must be a string"},
		{"no command", strings.Replace(programProvider, "  command: [tools/backlog-provider, --strict]\n", "", 1), "program.command is missing"},
		{"timeout too long", programProvider + "  timeout: 1h\n", `line 6: program.timeout: "1h" must be a duration from 1s to 10m0s`},
		{"timeout too short", programProvider + "  timeout: 500ms\n", "program.timeout"},
		{"timeout not a duration", programProvider + "  timeout: soon\n", "program.timeout"},
		{"unknown key", programProvider + "  args: [x]\n", `line 6: unknown key "args" in program`},
		{"program not a mapping", "version: v3\nname: backlog\nprogram: tools/x\n", "program must be a mapping"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decode(t, c.text)
			if err == nil {
				t.Fatal("the file was accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q, want %q", err, c.want)
			}
		})
	}
}
