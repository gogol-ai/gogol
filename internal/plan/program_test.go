//go:build unix

package plan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// programDir makes a project in a temporary directory and changes into it:
// the specification "spec" with tasksText as tasks.md, and a provider file
// .gogol/providers/backlog.yaml naming script, which is written to
// .gogol/providers/tools/backlog as an executable shell script.
func programDir(t *testing.T, tasksText, script string) *ProviderFile {
	t.Helper()
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	t.Chdir(dir)
	write(t, "spec/tasks.md", tasksText)
	write(t, ".gogol/providers/backlog.yaml", "version: v3\nname: backlog\nprogram:\n  command: [tools/backlog]\n  protocol: 1\n  timeout: 5s\n")
	if script != "" {
		write(t, ".gogol/providers/tools/backlog", "#!/bin/sh\n"+script)
		if err := os.Chmod(".gogol/providers/tools/backlog", 0o755); err != nil {
			t.Fatal(err)
		}
	}
	res, err := NewProviders(ProviderDir, "").Resolve("backlog")
	if err != nil {
		t.Fatal(err)
	}
	if res.Dir != ProviderDir {
		t.Fatalf("Dir = %q, want %q", res.Dir, ProviderDir)
	}
	return res.Value
}

func resolved(t *testing.T, dir string) SpecDir {
	t.Helper()
	d, err := ResolveSpecDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func run(t *testing.T, p *ProviderFile) (*ProgramRun, error) {
	t.Helper()
	return p.RunProgram(context.Background(), ProviderDir, resolved(t, "spec"))
}

const twoUnits = `# Tasks

## 1. Parser

- [ ] 1.1 Parse
- [x] 1.2 Test

## Notes

Nothing here.

## 2. Storage

Depends on: 7

- [ ] 2.1 Store
  with a continuation line
`

const twoUnitsReply = `{"protocol": 1, "noun": "story", "tasks": ["tasks.md"],
 "units": [{"number": 1, "title": "Parser", "heading": "## 1. Parser"},
           {"number": 2, "title": "Storage", "heading": "## 2. Storage", "depends_on": [1]}]}`

func TestProgramBesideItsProviderFile(t *testing.T) {
	p := programDir(t, twoUnits, `cat > request.json; env > env.txt; pwd > pwd.txt; printf '%s' '`+twoUnitsReply+`'`)
	ran, err := run(t, p)
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	if ran.Path != filepath.Join(cwd, ".gogol", "providers", "tools", "backlog") {
		t.Errorf("path = %s", ran.Path)
	}
	if got := readText(t, "request.json"); got != `{"protocol":1,"provider":"backlog","specification":"spec"}` {
		t.Errorf("request = %s", got)
	}
	if !strings.Contains(readText(t, "env.txt"), "\nGOGOL_PROVIDER_PROTOCOL=1\n") {
		t.Error("GOGOL_PROVIDER_PROTOCOL is not set")
	}
	if got := strings.TrimSpace(readText(t, "pwd.txt")); got != cwd {
		t.Errorf("ran in %s, want %s", got, cwd)
	}
	s, err := p.ReadReply(resolved(t, "spec"), ran.Reply)
	if err != nil {
		t.Fatal(err)
	}
	sameUnits(t, s.Units, []unitSummary{{1, "Parser", " 1.1 Parse|x1.2 Test"}, {2, "Storage", " 2.1 Store"}})
	if s.UnitNoun != "story" || s.Units[1].DependsOn[0] != 1 || s.Units[0].DependsOn != nil {
		t.Errorf("spec = %+v", s)
	}
	if s.Units[1].Items[0].Text != "2.1 Store\n  with a continuation line" {
		t.Errorf("continuation: %q", s.Units[1].Items[0].Text)
	}
	if s.ReplySum != sum(ran.Reply) || len(s.Sources) != 1 || s.Sources[0] != (Source{"spec/tasks.md", "the task list"}) {
		t.Errorf("spec = %+v", s)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestProgramFoundRelativeToTheLinkNotItsTarget(t *testing.T) {
	programDir(t, twoUnits, "printf '%s' '"+twoUnitsReply+"'")
	// The provider file is a link to a file elsewhere, which has no tools
	// beside it: the program is still found beside the link.
	other := t.TempDir()
	write(t, filepath.Join(other, "backlog.yaml"), readText(t, ".gogol/providers/backlog.yaml"))
	if err := os.Remove(".gogol/providers/backlog.yaml"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "backlog.yaml"), ".gogol/providers/backlog.yaml"); err != nil {
		t.Fatal(err)
	}
	res, err := NewProviders(ProviderDir, "").Resolve("backlog")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := res.Value.RunProgram(context.Background(), res.Dir, resolved(t, "spec")); err != nil {
		t.Fatal(err)
	}
}

func TestProgramOnThePath(t *testing.T) {
	p := programDir(t, twoUnits, "")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "backlog-provider"), "#!/bin/sh\necho \"$@\" > args.txt\nprintf '%s' '"+twoUnitsReply+"'\n")
	os.Chmod(filepath.Join(bin, "backlog-provider"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.Program.Command = []string{"backlog-provider", "--strict"}
	if _, err := run(t, p); err != nil {
		t.Fatal(err)
	}
	if got := readText(t, "args.txt"); got != "--strict\n" {
		t.Errorf("args = %q", got)
	}
}

func TestMissingProgram(t *testing.T) {
	p := programDir(t, twoUnits, "")
	p.Program.Command = []string{"tools/none"}
	_, err := run(t, p)
	if want := "program tools/none: .gogol/providers/tools/none is not an executable file"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
	// A bare name is looked up in PATH, and the message says so rather
	// than naming a path beside the provider file.
	p.Program.Command = []string{"no-such-provider-program"}
	_, err = run(t, p)
	if want := "program no-such-provider-program: no executable file of that name in an absolute directory of PATH"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}

func TestProgramFailures(t *testing.T) {
	cases := []struct {
		name, script string
		timeout      time.Duration
		want         []string
	}{
		{"refuses", "echo 'docs/backlog/plan.md: missing' >&2; exit 1", 0,
			[]string{"program tools/backlog exited with status 1", "docs/backlog/plan.md: missing"}},
		{"signal", "echo dying >&2; kill -TERM $$", 0, []string{"was ended by signal 15", "dying"}},
		{"hangs", "echo waiting >&2; sleep 30", time.Second, []string{"did not finish within its timeout of 1s", "waiting"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := programDir(t, twoUnits, c.script)
			if c.timeout > 0 {
				p.Program.Timeout = c.timeout
			}
			start := time.Now()
			_, err := run(t, p)
			if err == nil {
				t.Fatal("the program's failure was accepted")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if time.Since(start) > 10*time.Second {
				t.Errorf("took %s", time.Since(start))
			}
		})
	}
}

func TestProgramStoppedAtTheOutputLimit(t *testing.T) {
	// It writes forever and never exits: it must be stopped at the limit,
	// not at its timeout.
	p := programDir(t, twoUnits, "yes aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	p.Program.Timeout = MaxProgramTimeout
	start := time.Now()
	_, err := run(t, p)
	if err == nil || !strings.Contains(err.Error(), "wrote more than 8 MiB to its standard output and was stopped") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("stopped after %s", d)
	}
}

func TestProgramStderrDoesNotBlockIt(t *testing.T) {
	// A megabyte of standard error first, more than a pipe holds; then the
	// reply.
	p := programDir(t, twoUnits, "head -c 1048576 /dev/zero | tr '\\0' e >&2; printf '%s' '"+twoUnitsReply+"'")
	ran, err := run(t, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReadReply(resolved(t, "spec"), ran.Reply); err != nil {
		t.Fatal(err)
	}
	// On failure only the end is shown.
	p = programDir(t, twoUnits, "head -c 1048576 /dev/zero | tr '\\0' e >&2; echo THE-END >&2; exit 3")
	_, err = run(t, p)
	if err == nil || !strings.Contains(err.Error(), "the last 64 KiB of its standard error") || !strings.HasSuffix(err.Error(), "THE-END") || len(err.Error()) > StderrTail+1024 {
		t.Fatalf("err = %.200q (%d bytes)", err, len(err.Error()))
	}
}

func TestProgramLeftoversAreStopped(t *testing.T) {
	p := programDir(t, twoUnits, "sleep 60 & echo $! > bg.pid\nprintf '%s' '"+twoUnitsReply+"'")
	ran, err := run(t, p)
	if err != nil {
		t.Fatal(err)
	}
	if !ran.Leftovers {
		t.Error("the leftover was not reported")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readText(t, "bg.pid")))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Errorf("the background process %d still runs", pid)
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

func TestProgramInterrupted(t *testing.T) {
	p := programDir(t, twoUnits, "echo $$ > pid; sleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 500; i++ {
			if _, err := os.Stat("pid"); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	_, err := p.RunProgram(ctx, ProviderDir, resolved(t, "spec"))
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(readText(t, "pid")))
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		t.Errorf("the program %d still runs", pid)
	}
}

// replyError decodes and checks a reply against tasksText and returns the
// error, or "" when it is accepted.
func replyError(t *testing.T, tasksText, reply string) string {
	t.Helper()
	p := programDir(t, tasksText, "")
	_, err := p.ReadReply(resolved(t, "spec"), []byte(reply))
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReplyForm(t *testing.T) {
	unit := func(fields string) string {
		return `{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{` + fields + `}]}`
	}
	ok := `"number":1,"title":"Parser","heading":"## 1. Parser"`
	cases := []struct{ name, reply, want string }{
		{"accepted", unit(ok), ""},
		{"two objects", unit(ok) + unit(ok), "something follows the reply's object"},
		{"not an object", `[1]`, "the reply: must be a JSON object"},
		{"empty", "  \n", "it is empty"},
		{"not JSON", `{"protocol":1,`, "not JSON"},
		{"invalid UTF-8", "{\"protocol\":1,\"noun\":\"gr\xffoup\"}", "not valid UTF-8"},
		{"lone high surrogate", `{"protocol":1,"noun":"gr\uD800oup"}`, `byte 24: the escape \uD800 is half of a UTF-16 surrogate pair without its other half`},
		{"lone low surrogate", `{"protocol":1,"noun":"gr\udc00"}`, `the escape \udc00 is half`},
		{"high then not low", `{"protocol":1,"noun":"\uD800\u0041"}`, `the escape \uD800 is half`},
		{"unknown field", unit(ok + `,"priority":1`), "units[0].priority: protocol 1 has no such field"},
		{"unknown top-level field", `{"protocol":1,"Noun":"group"}`, "Noun: protocol 1 has no such field"},
		{"another case", unit(`"Number":1,"title":"Parser","heading":"## 1. Parser"`), "units[0].Number: protocol 1 has no such field"},
		{"items", unit(ok + `,"items":["1.1 Parse"]`), "units[0].items: protocol 1 has no such field"},
		{"key twice", `{"protocol":1,"noun":"group","noun":"phase"}`, "noun: the field is given twice"},
		{"missing number", unit(`"title":"Parser","heading":"## 1. Parser"`), "units[0].number: the field is missing"},
		{"missing units", `{"protocol":1,"noun":"group","tasks":["tasks.md"]}`, "units: the field is missing"},
		{"null title", unit(`"number":1,"title":null,"heading":"## 1. Parser"`), "units[0].title: null is not allowed"},
		{"null files", `{"protocol":1,"noun":"group","tasks":["tasks.md"],"files":null,"units":[{` + ok + `}]}`, "files: null is not allowed"},
		{"null depends_on", unit(ok + `,"depends_on":null`), "units[0].depends_on: null is not allowed"},
		{"NUL in a string", unit(`"number":1,"title":"Pa\u0000rser","heading":"## 1. Parser"`), "units[0].title: the string holds a NUL character"},
		{"1.5", unit(`"number":1.5,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: 1.5 must be a whole number"},
		{"1.0", unit(`"number":1.0,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: 1.0 must be a whole number"},
		{"1e0", unit(`"number":1e0,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: 1e0 must be a whole number"},
		{"-1", unit(`"number":-1,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: -1 must be a whole number"},
		{"0", unit(`"number":0,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: 0 must be a whole number"},
		{"too large", unit(`"number":2147483648,"title":"Parser","heading":"## 1. Parser"`), "units[0].number: 2147483648 must be a whole number"},
		{"a string", unit(`"number":"1","title":"Parser","heading":"## 1. Parser"`), "units[0].number: must be a number, not a string"},
		{"depends_on element", unit(ok + `,"depends_on":[1.0]`), "units[0].depends_on[0]: 1.0 must be a whole number"},
		{"protocol 1.0", `{"protocol":1.0}`, "protocol: 1.0 must be a whole number"},
		{"title of a wrong kind", unit(`"number":1,"title":["Parser"],"heading":"## 1. Parser"`), "units[0].title: must be a string, not an array"},
		{"unknown file field", `{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{` + ok + `}],"files":[{"path":"a.md","note":"n","required":true}]}`, "files[0].required: protocol 1 has no such field"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tasks := "## 1. Parser\n\n- [ ] 1.1 Parse\n"
			got := replyError(t, tasks, c.reply)
			if c.want == "" {
				if got != "" {
					t.Fatalf("refused: %s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("error %q, want %q", got, c.want)
			}
		})
	}
}

func TestReplyEmptyTitle(t *testing.T) {
	p := programDir(t, "## 3.\n\n- [ ] 3.1 Something\n", "")
	s, err := p.ReadReply(resolved(t, "spec"), []byte(`{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{"number":3,"title":"","heading":"## 3."}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sameUnits(t, s.Units, []unitSummary{{3, "", " 3.1 Something"}})
}

func TestReplyValues(t *testing.T) {
	tasks := "## 1. Parser\n\n- [ ] 1.1 Parse\n\n## 2. Storage\n\n- [ ] 2.1 Store\n\n## 3. Export\n\n- [ ] 3.1 Export\n"
	reply := func(top, units string) string {
		return `{"protocol":1,"noun":"group","tasks":["tasks.md"]` + top + `,"units":[` + units + `]}`
	}
	u1 := `{"number":1,"title":"Parser","heading":"## 1. Parser"}`
	u2 := func(extra string) string {
		return `{"number":2,"title":"Storage","heading":"## 2. Storage"` + extra + `}`
	}
	u3 := `{"number":3,"title":"Export","heading":"## 3. Export"}`
	cases := []struct{ name, reply, want string }{
		{"another protocol", strings.Replace(reply("", u1), `"protocol":1`, `"protocol":2`, 1), "protocol: 2, but protocol 1 was requested"},
		{"noun with a space", strings.Replace(reply("", u1), `"group"`, `"user story"`, 1), `noun: "user story" must be one word`},
		{"empty noun", strings.Replace(reply("", u1), `"group"`, `""`, 1), `noun: "" must be one word`},
		{"tasks outside", strings.Replace(reply("", u1), `["tasks.md"]`, `["../tasks.md"]`, 1), "tasks[0]"},
		{"tasks absolute", strings.Replace(reply("", u1), `["tasks.md"]`, `["/tasks.md"]`, 1), "tasks[0]"},
		{"tasks pattern", strings.Replace(reply("", u1), `["tasks.md"]`, `["t*.md"]`, 1), "tasks[0]"},
		{"tasks twice", strings.Replace(reply("", u1), `["tasks.md"]`, `["tasks.md","tasks.md"]`, 1), "tasks[1]"},
		{"no tasks", strings.Replace(reply("", u1), `["tasks.md"]`, `[]`, 1), "tasks: the list is empty"},
		{"no units", reply("", ""), "units: the list is empty"},
		{"one number twice", reply("", u1+`,{"number":1,"title":"Storage","heading":"## 2. Storage"}`), "units[1].number: 1 is the number of units[0] already"},
		{"title of two lines", reply("", `{"number":1,"title":"Par\nser","heading":"## 1. Parser"}`), "units[0].title: must be one line"},
		{"heading of two lines", reply("", `{"number":1,"title":"Parser","heading":"## 1. Parser\n- [ ] x"}`), "units[0].heading: must be one heading line"},
		{"a later dependency", reply("", `{"number":1,"title":"Parser","heading":"## 1. Parser","depends_on":[2]},`+u2("")), "units[0].depends_on[0]: 2 is not the number of a unit listed before this one"},
		{"a dependency twice", reply("", u1+","+u2("")+`,{"number":3,"title":"Export","heading":"## 3. Export","depends_on":[1,1]}`), "units[2].depends_on[1]: 1 is named twice"},
		{"itself", reply("", u1+","+u2(`,"depends_on":[2]`)), "units[1].depends_on[0]: a unit cannot depend on itself"},
		{"tasks_file not listed", reply("", `{"number":1,"title":"Parser","heading":"## 1. Parser","tasks_file":"c.md"}`), `units[0].tasks_file: "c.md" is not one of tasks`},
		{"file path outside", reply(`,"files":[{"path":"../x.md","note":"n"}]`, u1), "files[0].path"},
		{"file note of two lines", reply(`,"files":[{"path":"x.md","note":"a\nb"}]`, u1), "files[0].note"},
		{"file note empty", reply(`,"files":[{"path":"x.md","note":""}]`, u1), "files[0].note"},
		{"file root", reply(`,"files":[{"path":"x.md","note":"n","root":"home"}]`, u1), `files[0].root: "home" must be specification or project`},
		{"file without a note", reply(`,"files":[{"path":"x.md"}]`, u1), "files[0].note: the field is missing"},
		{"dependencies", reply("", u1+","+u2(`,"depends_on":[]`)+","+u3), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := replyError(t, tasks, c.reply)
			if c.want == "" {
				if got != "" {
					t.Fatalf("refused: %s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("error %q, want %q", got, c.want)
			}
		})
	}
}

func TestReplyDependencies(t *testing.T) {
	p := programDir(t, "## 1. A\n\n- [ ] a\n\n## 2. B\n\nDepends on: 1\n\n- [ ] b\n\n## 3. C\n\n- [ ] c\n", "")
	s, err := p.ReadReply(resolved(t, "spec"), []byte(`{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[
		{"number":1,"title":"A","heading":"## 1. A"},
		{"number":2,"title":"B","heading":"## 2. B","depends_on":[]},
		{"number":3,"title":"C","heading":"## 3. C","depends_on":[1]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	// The Depends on: line is text: the reply is the whole answer.
	if s.Units[0].DependsOn != nil || s.Units[1].DependsOn == nil || len(s.Units[1].DependsOn) != 0 || len(s.Units[2].DependsOn) != 1 {
		t.Fatalf("dependencies: %v %v %v", s.Units[0].DependsOn, s.Units[1].DependsOn, s.Units[2].DependsOn)
	}
	out, err := Generate(s, mustProfile(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	if d := out.DependsOn; len(d["group-1"]) != 0 || len(d["group-2"]) != 0 || strings.Join(d["group-3"], ",") != "group-1" {
		t.Errorf("depends on: %v", d)
	}
}

func mustProfile(t *testing.T) *Profile {
	t.Helper()
	p, err := ParseProfile("profile.yaml", []byte(plainProfile))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplyAgainstTheTasksFiles(t *testing.T) {
	const tasks = "# Tasks\n\n## Search\n\n- [ ] s1\n\n### Ranking\n\n- [ ] r1\n\n## Notes\n\nText.\n\n## Export\n\n- [ ] e1\n\n```\n## Fenced\n- [ ] not a task\n```\n"
	u := func(n int, heading string) string {
		return `{"number":` + strconv.Itoa(n) + `,"title":"t","heading":"` + heading + `"}`
	}
	reply := func(units ...string) string {
		return `{"protocol":1,"noun":"section","tasks":["tasks.md"],"units":[` + strings.Join(units, ",") + `]}`
	}
	cases := []struct{ name, reply, want string }{
		{"sections the program does not take", reply(u(1, "## Search"), u(2, "## Export")), ""},
		{"not in the file", reply(u(1, "## Search"), u(2, "## 4. Export")), `units[1]: spec/tasks.md has no heading line "## 4. Export"`},
		{"only in fenced code", reply(u(1, "## Search"), u(2, "## Export"), u(3, "## Fenced")), `units[2]: spec/tasks.md has no heading line "## Fenced"`},
		{"not a heading", reply(u(1, "Search")), `units[0].heading: "Search" is not a Markdown heading`},
		{"one heading for two units", reply(u(1, "## Search"), u(2, "## Search")), `units[1]: unit 2 has the heading "## Search" of spec/tasks.md, which is unit 1's already`},
		{"two levels", reply(u(1, "## Search"), u(2, "### Ranking"), u(3, "## Export")), "units[1]: the heading \"### Ranking\" is of level 3"},
		{"out of order", reply(u(1, "## Export"), u(2, "## Search")), "units[1]: unit 2's heading is on line 3 of spec/tasks.md, above the heading of the unit listed before it"},
		{"a checkbox outside every unit", reply(u(1, "## Search")), "spec/tasks.md:17: a checkbox outside a section"},
		{"trailing blanks compared away", reply(u(1, "## Search  "), u(2, "## Export")), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := replyError(t, tasks, c.reply)
			if c.want == "" {
				if got != "" {
					t.Fatalf("refused: %s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("error %q, want %q", got, c.want)
			}
		})
	}
	// Units of a deeper level: a deeper heading's boxes belong to its unit.
	p := programDir(t, tasks, "")
	s, err := p.ReadReply(resolved(t, "spec"), []byte(reply(u(1, "## Search"), u(2, "## Export"))))
	if err != nil {
		t.Fatal(err)
	}
	sameUnits(t, s.Units, []unitSummary{{1, "t", " s1| r1"}, {2, "t", " e1"}})
	if s.Units[1].Level != 2 || s.Units[1].File != "spec/tasks.md" || s.Units[1].Heading != "## Export" {
		t.Errorf("unit = %+v", s.Units[1])
	}
}

func TestReplyHeadingTwiceInTheFile(t *testing.T) {
	got := replyError(t, "## Search\n\n- [ ] a\n\n## Search\n\n- [ ] b\n", `{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{"number":1,"title":"S","heading":"## Search"}]}`)
	if !strings.Contains(got, `the heading "## Search" is on lines 1 and 5 of spec/tasks.md`) {
		t.Errorf("error %q", got)
	}
}

func TestReplyUnitWithoutCheckboxes(t *testing.T) {
	p := programDir(t, "## 1. A\n\n- [ ] a\n\n## 2. B\n\nOnly text.\n\n## 3. C\n\n- [ ] c\n", "")
	s, err := p.ReadReply(resolved(t, "spec"), []byte(`{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[
		{"number":1,"title":"A","heading":"## 1. A"},
		{"number":2,"title":"B","heading":"## 2. B","depends_on":[1]},
		{"number":3,"title":"C","heading":"## 3. C","depends_on":[2]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(s, mustProfile(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Tasks, ",") != "group-1,group-3" || strings.Join(out.DependsOn["group-3"], ",") != "group-1" {
		t.Errorf("tasks %v, depends on %v", out.Tasks, out.DependsOn)
	}
}

func TestReplySeveralTasksFiles(t *testing.T) {
	p := programDir(t, "## A1\n\n- [ ] a1\n\n## A2\n\n- [ ] a2\n", "")
	write(t, "spec/b.md", "### B1\n\n- [ ] b1\n")
	u := func(n int, heading, file string) string {
		return `{"number":` + strconv.Itoa(n) + `,"title":"t","heading":"` + heading + `","tasks_file":"` + file + `"}`
	}
	reply := func(units ...string) string {
		return `{"protocol":1,"noun":"group","tasks":["tasks.md","b.md"],"units":[` + strings.Join(units, ",") + `]}`
	}
	s, err := p.ReadReply(resolved(t, "spec"), []byte(reply(u(1, "## A1", "tasks.md"), u(2, "## A2", "tasks.md"), u(3, "### B1", "b.md"))))
	if err != nil {
		t.Fatal(err)
	}
	if s.Units[2].File != "spec/b.md" || s.Units[2].Level != 3 || len(s.Sources) != 2 || s.Sources[1].Path != "spec/b.md" {
		t.Errorf("spec = %+v", s)
	}
	_, err = p.ReadReply(resolved(t, "spec"), []byte(reply(u(1, "## A1", "tasks.md"), u(3, "### B1", "b.md"), u(2, "## A2", "tasks.md"))))
	if err == nil || !strings.Contains(err.Error(), "units[2]: unit 2 is in spec/tasks.md and comes after a unit of spec/b.md") {
		t.Errorf("interleaved: %v", err)
	}
	_, err = p.ReadReply(resolved(t, "spec"), []byte(`{"protocol":1,"noun":"group","tasks":["tasks.md","b.md"],"units":[{"number":1,"title":"t","heading":"## A1"}]}`))
	if err == nil || !strings.Contains(err.Error(), "units[0].tasks_file: the field is missing") {
		t.Errorf("no tasks_file: %v", err)
	}
	// A tasks file with no unit may hold no checkbox.
	_, err = p.ReadReply(resolved(t, "spec"), []byte(reply(u(1, "## A1", "tasks.md"), u(2, "## A2", "tasks.md"))))
	if err == nil || !strings.Contains(err.Error(), "spec/b.md:3: a checkbox outside") {
		t.Errorf("a file without units: %v", err)
	}
}

func TestReplyTasksFileBehindALink(t *testing.T) {
	p := programDir(t, "x\n", "")
	write(t, "real/tasks.md", "## A\n\n- [ ] a\n")
	if err := os.Symlink("../real", "spec/work"); err != nil {
		t.Fatal(err)
	}
	_, err := p.ReadReply(resolved(t, "spec"), []byte(`{"protocol":1,"noun":"group","tasks":["work/tasks.md"],"units":[{"number":1,"title":"A","heading":"## A"}]}`))
	if err == nil || !strings.Contains(err.Error(), "spec/work is a symbolic link") {
		t.Errorf("err = %v", err)
	}
}

func TestReplyFiles(t *testing.T) {
	const tasks = "## A\n\n- [ ] a\n"
	reply := func(files string) string {
		return `{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{"number":1,"title":"A","heading":"## A"}],"files":[` + files + `]}`
	}
	setup := func(t *testing.T) *ProviderFile {
		p := programDir(t, tasks, "")
		write(t, "spec/design.md", "design")
		write(t, "docs/principles.md", "rules")
		outside := t.TempDir()
		write(t, filepath.Join(outside, "rules.md"), "outside")
		os.Symlink(outside, "shared")
		os.Symlink("design.md", "spec/link.md")
		os.MkdirAll("spec/dir", 0o755)
		return p
	}
	cases := []struct{ name, files, want string }{
		{"missing", `{"path":"none.md","note":"n"}`, "files[0]: spec/none.md: no such file: the program of the backlog provider names it"},
		{"a link", `{"path":"link.md","note":"n"}`, "files[0]: spec/link.md: not a regular file"},
		{"a directory", `{"path":"dir","note":"n"}`, "files[0]: spec/dir: not a regular file"},
		{"outside the project", `{"path":"shared/rules.md","root":"project","note":"n"}`, "files[0]: shared/rules.md: reached through a symbolic link that leaves the current directory"},
		{"the tasks file", `{"path":"tasks.md","note":"n"}`, "files[0]: spec/tasks.md is a tasks file (tasks[0])"},
		{"twice", `{"path":"design.md","note":"n"},{"path":"spec/design.md","root":"project","note":"m"}`, "files[1]: spec/design.md is the file files[0] names already"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := setup(t)
			_, err := p.ReadReply(resolved(t, "spec"), []byte(reply(c.files)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
	p := setup(t)
	s, err := p.ReadReply(resolved(t, "spec"), []byte(reply(`{"path":"design.md","note":"the design"},{"path":"docs/principles.md","root":"project","note":"rules every change follows"}`)))
	if err != nil {
		t.Fatal(err)
	}
	want := []Source{{"spec/tasks.md", "the task list"}, {"spec/design.md", "the design"}, {"docs/principles.md", "rules every change follows"}}
	if len(s.Sources) != len(want) {
		t.Fatalf("sources = %+v", s.Sources)
	}
	for i := range want {
		if s.Sources[i] != want[i] {
			t.Errorf("source %d = %+v, want %+v", i, s.Sources[i], want[i])
		}
	}
	out, err := Generate(s, mustProfile(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(out.Prompts[0].Data)
	if i, j := strings.Index(prompt, "spec/tasks.md"), strings.Index(prompt, "docs/principles.md"); i < 0 || j < i || !strings.Contains(prompt, "rules every change follows") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestProgramPlanHeaderAndDeterminism(t *testing.T) {
	p := programDir(t, twoUnits, "")
	p.Data = []byte("version: v3\n")
	gen := func(reply string) []byte {
		t.Helper()
		s, err := p.ReadReply(resolved(t, "spec"), []byte(reply))
		if err != nil {
			t.Fatal(err)
		}
		s.ProviderSum = p.Sum()
		out, err := Generate(s, mustProfile(t), "out")
		if err != nil {
			t.Fatal(err)
		}
		return out.Workflow
	}
	a, b := gen(twoUnitsReply), gen(twoUnitsReply)
	if !bytes.Equal(a, b) {
		t.Fatal("the same reply gave two plans")
	}
	line := strings.SplitN(string(a), "\n", 3)[1]
	want := "# tasks sha256 " + sum([]byte(twoUnits)) + ", profile sha256 " + sum([]byte(plainProfile)) + ", provider sha256 " + p.Sum() + ", reply sha256 " + sum([]byte(twoUnitsReply))
	if line != want {
		t.Errorf("header\n%s\nwant\n%s", line, want)
	}
	c := gen(strings.Replace(twoUnitsReply, `"Parser"`, `"The parser"`, 1))
	if strings.SplitN(string(c), "\n", 3)[1] == line {
		t.Error("another reply gave the same reply sha256")
	}
}

func TestProgramUnitsGetTheGeneratedChecks(t *testing.T) {
	p := programDir(t, twoUnits, "")
	s, err := p.ReadReply(resolved(t, "spec"), []byte(twoUnitsReply))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(s, mustProfile(t), "out")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out.Prompts[0].Data), "story") {
		t.Errorf("prompt does not call a unit a story:\n%s", out.Prompts[0].Data)
	}
	check := TickedCommand("spec/tasks.md", s.Units[0])
	if sh(check) {
		t.Fatal("tasks-ticked passed with an open box")
	}
	tick(t, "spec/tasks.md", "- [ ] 1.1 Parse", "- [x] 1.1 Parse")
	if !sh(check) {
		t.Fatal("tasks-ticked failed with every box of unit 1 ticked")
	}
}

func TestProgramOutputHeldOpenOutsideTheGroup(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl is needed to start a session of its own")
	}
	// The reply is written in full and is valid, but a process that left
	// the group keeps standard output open: the reply cannot be known to
	// be complete, so it is refused. The parent waits on a pipe until the
	// child has left the group: if the parent exited first, the shell
	// could exit too and the group's leftovers be stopped while the child
	// was still among them.
	p := programDir(t, twoUnits, "printf '%s' '"+twoUnitsReply+"'\n"+
		`perl -e 'use POSIX; pipe(my $r, my $w) or die; if (fork) { close $w; <$r>; exit } close $r; POSIX::setsid(); open(my $f, ">", "held.pid"); print $f $$; close $f; close $w; sleep 20'`+"\n")
	_, err := run(t, p)
	if pid, _ := strconv.Atoi(strings.TrimSpace(readFileOr(t, "held.pid"))); pid > 0 {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	if err == nil || !strings.Contains(err.Error(), "still held its standard output open") {
		t.Fatalf("err = %v", err)
	}
}

func readFileOr(t *testing.T, path string) string {
	t.Helper()
	data, _ := os.ReadFile(path)
	return string(data)
}

func TestProgramAndPlanReadOneDirectory(t *testing.T) {
	p := programDir(t, "x\n", "")
	write(t, "spec-v1/tasks.md", "## A\n\n- [ ] the first version\n")
	write(t, "spec-v2/tasks.md", "## A\n\n- [ ] the second version\n")
	if err := os.Symlink("spec-v1", "current"); err != nil {
		t.Fatal(err)
	}
	// The program switches the link while it runs.
	write(t, ".gogol/providers/tools/backlog", "#!/bin/sh\nrm current && ln -s spec-v2 current\n"+
		`printf '%s' '{"protocol":1,"noun":"group","tasks":["tasks.md"],"units":[{"number":1,"title":"A","heading":"## A"}]}'`+"\n")
	os.Chmod(".gogol/providers/tools/backlog", 0o755)
	dir := resolved(t, "current")
	if dir.Path() != "spec-v1" {
		t.Fatalf("resolved to %s", dir.Path())
	}
	ran, err := p.RunProgram(context.Background(), ProviderDir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink("current"); target != "spec-v2" {
		t.Fatalf("the link was not switched: %s", target)
	}
	s, err := p.ReadReply(dir, ran.Reply)
	if err != nil {
		t.Fatal(err)
	}
	if s.Tasks[0].Path != "spec-v1/tasks.md" || s.Units[0].Items[0].Text != "the first version" {
		t.Errorf("read %s: %q", s.Tasks[0].Path, s.Units[0].Items[0].Text)
	}
}

func TestCommandTextQuotesWhatIsNotPrintable(t *testing.T) {
	p := &Program{Command: []string{"tools/x", "--strict", "\x1b[31mred", "a b", "line\nbreak", "\u202eevil", "плюс"}}
	got := p.CommandText()
	if want := `tools/x --strict "\x1b[31mred" "a b" "line\nbreak" ` + strconv.Quote("\u202eevil") + ` плюс`; got != want {
		t.Errorf("CommandText = %s, want %s", got, want)
	}
	if strings.ContainsFunc(got, func(r rune) bool { return r < 0x20 || r == 0x7f || r == 0x202e }) {
		t.Errorf("a control character is left: %q", got)
	}
}

func TestReplySurrogatePair(t *testing.T) {
	// A pair is one character, and an escaped backslash is not an escape.
	for _, s := range []string{`"\uD83D\uDE00"`, `"\\uD800"`, `"\\\\"`, `"\u00e9\""`} {
		if err := checkSurrogates([]byte(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
}
