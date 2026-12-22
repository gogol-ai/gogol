//go:build unix

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// fakeQwen writes an executable called qwen, so that its runner is checked
// and treated as a qwen runner, and returns the runner's YAML. The script
// prints one result event whose reply is whatever body leaves in $r.
func fakeQwen(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "qwen")
	script := "#!/bin/sh\ncat >/dev/null\n" + body + "\n" +
		`printf '{"type":"result","is_error":false,"result":"%s","session_id":"s-1","usage":{"input_tokens":3,"output_tokens":1,"cache_read_input_tokens":1}}\n' "$r"` + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return `name: qwen
command: [` + p + `, -o, stream-json, --safe-mode, "{@permission_mode}"]
prompt_via: stdin
permission_modes: [default, auto-edit, plan]
read_only: {permission_modes: [plan]}
requires: [permission_mode]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  session: {path: session_id, where: {type: result}}
options:
  permission_mode: [--approval-mode, "{permission_mode}"]
`
}

var qwenCfg = map[string]string{workflow.ConfigPermissionMode: "auto-edit"}

// "Qwen environment pinned": the sandbox variable never reaches the
// program, inherited or passed by the task's env; Qwen's home and runtime
// directories are ~/.qwen whatever the environment said; and nothing else
// the task's env left out is added.
func TestQwenEnvironmentPinned(t *testing.T) {
	y := fakeQwen(t, `r="sandbox=${QWEN_SANDBOX-unset} home=${QWEN_HOME-unset} runtime=${QWEN_RUNTIME_DIR-unset} key=${OPENAI_API_KEY-unset} other=${KEEP_ME-unset}"`)
	t.Setenv("QWEN_SANDBOX", "docker")
	t.Setenv("QWEN_HOME", "/elsewhere")
	t.Setenv("OPENAI_API_KEY", "k")
	t.Setenv("KEEP_ME", "yes")
	qh := filepath.Join(os.Getenv("HOME"), ".qwen")
	dirs := " home=" + qh + " runtime=" + qh

	// No env list: the task inherits gogol's environment.
	o := execute(t, context.Background(), y, "p", qwenCfg, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "sandbox=unset"+dirs+" key=k other=yes" {
		t.Fatalf("inherited: %+v", o.res)
	}
	// env: [PATH, HOME]: the key is left out and is not added back.
	base := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	o = executeReq(t, context.Background(), y, "p", qwenCfg, nil, func(r *executor.Request) { r.Environ = base })
	if o.res.Agent.Reply != "sandbox=unset"+dirs+" key=unset other=unset" {
		t.Fatalf("allowlist: %+v", o.res)
	}
	// env lists the sandbox variable and other directories: the first is
	// removed, the others set to ~/.qwen, once.
	o = executeReq(t, context.Background(), y, "p", qwenCfg, nil, func(r *executor.Request) {
		r.Environ = append(append([]string{}, base...), "QWEN_SANDBOX=docker", "OPENAI_API_KEY=k", "QWEN_RUNTIME_DIR=/elsewhere", "QWEN_HOME=/elsewhere")
	})
	if o.res.Agent.Reply != "sandbox=unset"+dirs+" key=k other=unset" {
		t.Fatalf("listed: %+v", o.res)
	}
	if got := profileEnviron(runner.Qwen, []string{"QWEN_HOME=/a", "A=1", "QWEN_RUNTIME_DIR=/b"}); len(got) != 3 || got[0] != "A=1" {
		t.Fatalf("profileEnviron = %q", got)
	}
	// Another runner's environment is left alone.
	other := fakeAgent(t, `cat >/dev/null; echo '{"result":"'"${QWEN_SANDBOX-unset}"'","is_error":false}'`)
	if o := execute(t, context.Background(), jsonRunner(other), "p", nil, nil); o.res.Agent.Reply != "docker" {
		t.Fatalf("another runner: %+v", o.res)
	}
}

// "Qwen project configuration refuses an attempt".
func TestQwenCheckoutConfigurationRefused(t *testing.T) {
	y := fakeQwen(t, `touch "$PWD/started"; r=ok`)
	newCheckout := func() (top, work string) {
		top = t.TempDir()
		if out, err := exec.Command("git", "-C", top, "init", "-q").CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
		work = filepath.Join(top, "pkg", "sub")
		os.MkdirAll(work, 0o755)
		return top, work
	}
	run := func(work string) executor.Result {
		return executeReq(t, context.Background(), y, "p", qwenCfg, nil, func(r *executor.Request) { r.WorkDir = work }).res
	}
	for _, c := range []struct{ name, rel string }{
		{"settings in the working directory", "pkg/sub/.qwen/settings.json"},
		{"env file in the working directory", "pkg/sub/.env"},
		{"qwen env file above", "pkg/.qwen/.env"},
		{"env file at the top", ".env"},
		{"settings at the top", ".qwen/settings.json"},
	} {
		top, work := newCheckout()
		p := filepath.Join(top, filepath.FromSlash(c.rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("{}"), 0o644)
		res := run(work)
		if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || !res.NotStarted ||
			!strings.Contains(res.Error, filepath.FromSlash(c.rel)) {
			t.Errorf("%s: %+v", c.name, res)
		}
		if _, err := os.Stat(filepath.Join(work, "started")); err == nil {
			t.Errorf("%s: the program ran", c.name)
		}
	}
	// A context file is not configuration; neither is a file below the
	// working directory.
	top, work := newCheckout()
	os.WriteFile(filepath.Join(top, "QWEN.md"), []byte("context"), 0o644)
	os.WriteFile(filepath.Join(work, "QWEN.md"), []byte("context"), 0o644)
	os.MkdirAll(filepath.Join(work, "deeper"), 0o755)
	os.WriteFile(filepath.Join(work, "deeper", ".env"), []byte("X=1"), 0o644)
	if res := run(work); res.Outcome != executor.OutcomeSucceeded || res.NotStarted || res.Agent.Reply != "ok" {
		t.Errorf("context files only: %+v", res)
	}
	// Qwen looks above the top of the checkout too, and outside one.
	base := t.TempDir()
	top = filepath.Join(base, "repo")
	os.MkdirAll(top, 0o755)
	exec.Command("git", "-C", top, "init", "-q").Run()
	above := filepath.Join(base, ".env")
	os.WriteFile(above, []byte("X=1"), 0o644)
	if res := run(top); !res.NotStarted || res.ErrorClass != executor.ClassFatal || !strings.Contains(res.Error, ".env") {
		t.Errorf("env file above the checkout: %+v", res)
	}
	plain := filepath.Join(base, "plain", "w")
	os.MkdirAll(plain, 0o755)
	if res := run(plain); !res.NotStarted || res.ErrorClass != executor.ClassFatal {
		t.Errorf("env file above a plain directory: %+v", res)
	}
	// The search stops at the home directory: the files there are the
	// user's own, in ~ and in ~/.qwen.
	os.MkdirAll(filepath.Join(base, ".qwen"), 0o755)
	os.WriteFile(filepath.Join(base, ".qwen", "settings.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(base, ".qwen", ".env"), []byte("X=1"), 0o644)
	t.Setenv("HOME", base)
	for _, w := range []string{top, plain, base} {
		if res := run(w); res.Outcome != executor.OutcomeSucceeded || res.Agent.Reply != "ok" {
			t.Errorf("under the home directory, %s: %+v", w, res)
		}
	}
	os.WriteFile(filepath.Join(base, "plain", ".env"), []byte("X=1"), 0o644)
	if res := run(plain); !res.NotStarted {
		t.Errorf("env file between the home and the working directory: %+v", res)
	}

	// A home named through a symbolic link: Qwen does not recognise it and
	// goes on above it, unless a dotenv file of the home stops it there.
	outer := t.TempDir()
	realHome := filepath.Join(outer, "real")
	proj := filepath.Join(realHome, "proj")
	os.MkdirAll(filepath.Join(realHome, ".qwen"), 0o755)
	os.MkdirAll(proj, 0o755)
	os.WriteFile(filepath.Join(realHome, ".qwen", "settings.json"), []byte("{}"), 0o644)
	link := filepath.Join(outer, "home")
	if err := os.Symlink(realHome, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	if res := run(proj); res.Outcome != executor.OutcomeSucceeded {
		t.Errorf("linked home, nothing above: %+v", res)
	}
	os.WriteFile(filepath.Join(outer, ".env"), []byte("X=1"), 0o644)
	for _, w := range []string{proj, realHome} {
		if res := run(w); !res.NotStarted || !strings.Contains(res.Error, filepath.Join(outer, ".env")) {
			t.Errorf("linked home, env file above it, from %s: %+v", w, res)
		}
	}
	// A dangling link in the home does not stop Qwen's search.
	os.Symlink(filepath.Join(outer, "missing"), filepath.Join(realHome, ".env"))
	if res := run(proj); !res.NotStarted || !strings.Contains(res.Error, filepath.Join(outer, ".env")) {
		t.Errorf("linked home with a dangling env link: %+v", res)
	}
	os.Remove(filepath.Join(realHome, ".env"))
	os.WriteFile(filepath.Join(realHome, ".env"), []byte("X=1"), 0o644)
	if res := run(proj); res.Outcome != executor.OutcomeSucceeded {
		t.Errorf("linked home with its own env file: %+v", res)
	}
}

// The agent-sandbox requirements for qwen: a worker is wrapped and writes
// its working directory; a write outside the writable set is refused; a
// reviewer cannot write its working directory; the user settings and
// environment file stay read-only inside a writable ~/.qwen.
func TestQwenSandbox(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	// A home outside scratch space, which is writable by design.
	cwd, _ := filepath.Abs(".")
	home, err := os.MkdirTemp(cwd, "qwen-home-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	home, _ = filepath.EvalSymlinks(home)
	if strings.HasPrefix(home, "/tmp/") || strings.HasPrefix(home, "/private/tmp/") || strings.HasPrefix(home, "/var/") || strings.HasPrefix(home, "/private/var/") {
		t.Skip("the checkout is in scratch space, which the sandbox leaves writable")
	}
	os.MkdirAll(filepath.Join(home, ".qwen", "projects"), 0o755)
	os.WriteFile(filepath.Join(home, ".qwen", "settings.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(home, ".qwen", ".env"), []byte("A=1"), 0o644)
	t.Setenv("HOME", home)
	try := func(name, path string) string {
		return `(echo x >> "` + path + `") 2>/dev/null && ` + name + `=wrote || ` + name + `=denied; `
	}
	y := fakeQwen(t, try("w", "$PWD/edit.txt")+try("s", "$HOME/.qwen/settings.json")+try("e", "$HOME/.qwen/.env")+
		try("p", "$HOME/.qwen/projects/session")+try("o", "$HOME/outside.txt")+try("q", "$HOME/.qwen/other")+
		`r="work=$w settings=$s env=$e projects=$p outside=$o other=$q"`)
	state := t.TempDir()
	settings := func() string { b, _ := os.ReadFile(filepath.Join(home, ".qwen", "settings.json")); return string(b) }

	// A worker with the built-in's kind of sandbox_write.
	yw := strings.Replace(y, "prompt_via: stdin\n", "prompt_via: stdin\nsandbox_write: [\"~/.qwen/projects\"]\n", 1)
	o := executeReq(t, context.Background(), yw, "p", qwenCfg, nil, func(r *executor.Request) {
		r.Sandbox = &executor.Sandbox{StateDir: state}
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "work=wrote settings=denied env=denied projects=wrote outside=denied other=denied" {
		t.Fatalf("worker: %+v", o.res)
	}
	// Qwen's state directories are made before a sandboxed attempt.
	for _, d := range []string{"projects", "usage", "tmp"} {
		if fi, err := os.Stat(filepath.Join(home, ".qwen", d)); err != nil || !fi.IsDir() {
			t.Errorf("~/.qwen/%s was not made: %v", d, err)
		}
	}
	if !strings.Contains(o.files[KindNote], "sandbox") {
		t.Errorf("notes = %q", o.files[KindNote])
	}
	// The whole ~/.qwen made writable by the run: the two files still are not.
	o = executeReq(t, context.Background(), y, "p", qwenCfg, nil, func(r *executor.Request) {
		r.Sandbox = &executor.Sandbox{StateDir: state, Write: []string{"~/.qwen"}}
	})
	if o.res.Agent.Reply != "work=wrote settings=denied env=denied projects=wrote outside=denied other=wrote" {
		t.Fatalf("writable ~/.qwen: %+v", o.res)
	}
	if settings() != "{}" {
		t.Errorf("settings.json changed: %q", settings())
	}
	// The home directory made writable: ~/.env, which Qwen also loads,
	// still is not.
	os.WriteFile(filepath.Join(home, ".env"), []byte("A=1"), 0o644)
	yh := fakeQwen(t, try("h", "$HOME/.env")+try("o", "$HOME/outside.txt")+`r="homeenv=$h outside=$o"`)
	o = executeReq(t, context.Background(), yh, "p", qwenCfg, nil, func(r *executor.Request) {
		r.Sandbox = &executor.Sandbox{StateDir: state, Write: []string{"~"}}
	})
	if o.res.Agent.Reply != "homeenv=denied outside=wrote" {
		t.Fatalf("writable home: %+v", o.res)
	}
	os.Remove(filepath.Join(home, "outside.txt"))
	// A reviewer: the working directory is read-only, whatever the mode.
	o = executeReq(t, context.Background(), yw, "p", map[string]string{workflow.ConfigPermissionMode: "plan"}, nil, func(r *executor.Request) {
		r.Agent.Review = "block"
		r.Sandbox = &executor.Sandbox{StateDir: state, ReadOnlyWorkDir: true, Write: []string{"~/.qwen"}}
	})
	if o.res.Agent.Reply != "work=denied settings=denied env=denied projects=wrote outside=denied other=wrote" {
		t.Fatalf("reviewer: %+v", o.res)
	}
}
