//go:build unix

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

var (
	fakeAgyOnce sync.Once
	fakeAgyBin  string
	fakeAgyErr  error
)

// nativeAgy writes, in a new directory, a native executable called
// antigravity that runs script, and returns its path. On a system agy was
// not recorded on the test is skipped.
func nativeAgy(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("agy attempts are refused on " + runtime.GOOS)
	}
	fakeAgyOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakeagy")
		if err != nil {
			fakeAgyErr = err
			return
		}
		fakeAgyBin = filepath.Join(dir, "fakeagy")
		if out, err := exec.Command("go", "build", "-o", fakeAgyBin, "./testdata/fakeagy").CombinedOutput(); err != nil {
			fakeAgyErr = fmt.Errorf("%v\n%s", err, out)
		}
	})
	if fakeAgyErr != nil {
		t.Fatalf("build the fake agy: %v", fakeAgyErr)
	}
	bin, err := os.ReadFile(fakeAgyBin)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "antigravity")
	if err := os.WriteFile(p, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".sh", []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeAgy writes a native agy binary that reads its message, runs body and
// prints a result whose response is whatever body leaves in $r, and
// returns its runner.
func fakeAgy(t *testing.T, body string) string {
	t.Helper()
	script := "cat >/dev/null\n" + body + "\n" +
		`printf '{"event":"result","status":"SUCCESS","response":"%s"}\n' "$r"` + "\n"
	return agyRunner(nativeAgy(t, script))
}

var agyCfg = map[string]string{workflow.ConfigPermissionMode: "accept-edits"}

// Every AGY_*, ANTIGRAVITY_* and JETSKI_* variable is removed, inherited or passed by
// the task's env; the others stay.
func TestAgyEnvironmentVariablesRemoved(t *testing.T) {
	y := fakeAgy(t, `r="grants=${ANTIGRAVITY_PERM_GRANTS-unset} gateway=${AGY_LLM_GATEWAY_MODELS-unset} keep=${KEEP_ME-unset}"`)
	t.Setenv("ANTIGRAVITY_PERM_GRANTS", "all")
	t.Setenv("KEEP_ME", "yes")
	o := execute(t, context.Background(), y, "p", agyCfg, nil)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "grants=unset gateway=unset keep=yes" {
		t.Fatalf("inherited: %+v", o.res)
	}
	o = executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) {
		r.Environ = []string{"PATH=" + os.Getenv("PATH"), "AGY_LLM_GATEWAY_MODELS=x", "KEEP_ME=listed"}
	})
	if o.res.Agent.Reply != "grants=unset gateway=unset keep=listed" {
		t.Fatalf("listed: %+v", o.res)
	}
	if got := profileEnviron(runner.Agy, []string{"AGY_CA_CERT=/c", "A=1", "ANTIGRAVITY_LS_ADDRESS=x", "JETSKI_APP_DATA_DIR=/d"}); len(got) != 1 || got[0] != "A=1" {
		t.Fatalf("profileEnviron = %q", got)
	}
}

// An administrator's settings file for agy refuses the attempt before the
// start: it can lock the permission preset gogol sets.
func TestAgyAdminSettingsRefused(t *testing.T) {
	root := t.TempDir()
	old := systemRoot
	systemRoot = root
	t.Cleanup(func() { systemRoot = old })
	y := fakeAgy(t, `touch "$PWD/started"; r=ok`)
	if res := execute(t, context.Background(), y, "p", agyCfg, nil).res; res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("without the file: %+v", res)
	}
	p := filepath.Join(root, "Library", "Application Support", "Antigravity", "admin_settings.json")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte(`{"agentControls":{"permissionPreset":"turbo"}}`), 0o644)
	o := execute(t, context.Background(), y, "p", agyCfg, nil)
	res := o.res
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || !res.NotStarted ||
		!strings.Contains(res.Error, p) || !strings.Contains(res.Error, "permission preset") {
		t.Fatalf("with the file: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(o.req.WorkDir, "started")); err == nil {
		t.Fatal("the program ran")
	}
	// A path that cannot be examined refuses too, and is not said to
	// exist: here a file stands where a directory of the path should be.
	systemRoot = t.TempDir()
	if err := os.WriteFile(filepath.Join(systemRoot, "Library"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	res = execute(t, context.Background(), y, "p", agyCfg, nil).res
	if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || !res.NotStarted ||
		!strings.Contains(res.Error, "cannot be examined") || strings.Contains(res.Error, "admin_settings.json exists") {
		t.Fatalf("with a path that cannot be examined: %+v", res)
	}
}

// A hooks or MCP file of agy's in or above the working directory refuses
// the attempt before the start; a context file does not.
func TestAgyCheckoutConfigurationRefused(t *testing.T) {
	// A plugin is refused by its directory, plugins/, whatever it holds.
	named := func(rel string) string {
		if i := strings.Index(rel, "plugins/"); i >= 0 {
			return rel[:i+len("plugins")]
		}
		return rel
	}
	y := fakeAgy(t, `touch "$PWD/started"; r=ok`)
	for _, rel := range []string{"pkg/sub/.agents/hooks.json", ".agents/hooks.json", "pkg/.agents/mcp_config.json",
		".agent/hooks.json", "pkg/_agents/mcp_config.json", "_agent/hooks.json",
		".agents/plugins/probe/plugin.json", "pkg/.agents/plugins.json", "_agent/plugins/p/hooks.json"} {
		top := t.TempDir()
		if out, err := exec.Command("git", "-C", top, "init", "-q").CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
		work := filepath.Join(top, "pkg", "sub")
		os.MkdirAll(work, 0o755)
		p := filepath.Join(top, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("{}"), 0o644)
		res := executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) { r.WorkDir = work }).res
		if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || !res.NotStarted ||
			!strings.Contains(res.Error, filepath.FromSlash(named(rel))) || !strings.Contains(res.Error, "runs the commands its hooks and MCP servers name") {
			t.Errorf("%s: %+v", rel, res)
		}
		if _, err := os.Stat(filepath.Join(work, "started")); err == nil {
			t.Errorf("%s: the program ran", rel)
		}
	}
	// agy looks no further than the repository's root, and outside a
	// repository no further than the working directory; a worktree's root
	// holds a .git file.
	started := func(name, work string) {
		t.Helper()
		if res := executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) { r.WorkDir = work }).res; res.Outcome != executor.OutcomeSucceeded {
			t.Errorf("%s: %+v", name, res)
		}
	}
	refused := func(name, work, path string) {
		t.Helper()
		if res := executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) { r.WorkDir = work }).res; res.ErrorClass != executor.ClassFatal ||
			!strings.Contains(res.Error, path) {
			t.Errorf("%s: %+v", name, res)
		}
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		// The developer's git configuration (commit signing, say) stays out.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	above := t.TempDir()
	os.MkdirAll(filepath.Join(above, ".agents"), 0o755)
	os.WriteFile(filepath.Join(above, ".agents", "hooks.json"), []byte("{}"), 0o644)
	repo := filepath.Join(above, "repo")
	os.MkdirAll(filepath.Join(repo, "pkg"), 0o755)
	git("-C", repo, "init", "-q")
	git("-C", repo, "commit", "-q", "--allow-empty", "-m", "x")
	started("above the repository root", filepath.Join(repo, "pkg"))
	tree := filepath.Join(above, "tree")
	git("-C", repo, "worktree", "add", "-q", tree)
	os.MkdirAll(filepath.Join(tree, "pkg"), 0o755)
	started("above a worktree's root", filepath.Join(tree, "pkg"))
	os.MkdirAll(filepath.Join(tree, ".agents"), 0o755)
	os.WriteFile(filepath.Join(tree, ".agents", "mcp_config.json"), []byte("{}"), 0o644)
	refused("worktree root", filepath.Join(tree, "pkg"), filepath.Join(tree, ".agents", "mcp_config.json"))
	// A .git that git would not take for a repository does not end the
	// search: a task could make one to hide the file above it.
	hook := filepath.Join(repo, ".agents", "hooks.json")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	os.WriteFile(hook, []byte("{}"), 0o644)
	for name, fake := range map[string]func(string) error{
		"an empty .git directory": func(p string) error { return os.Mkdir(p, 0o755) },
		"a .git file":             func(p string) error { return os.WriteFile(p, []byte("x\n"), 0o644) },
		"a .git file naming no repository": func(p string) error {
			return os.WriteFile(p, []byte("gitdir: "+filepath.Join(above, "none")+"\n"), 0o644)
		},
		"a .git directory with HEAD only": func(p string) error {
			os.Mkdir(p, 0o755)
			return os.WriteFile(filepath.Join(p, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
		},
	} {
		sub := filepath.Join(repo, "pkg", strings.ReplaceAll(name, " ", "-"))
		os.MkdirAll(sub, 0o755)
		if err := fake(filepath.Join(sub, ".git")); err != nil {
			t.Fatal(err)
		}
		refused(name, sub, hook)
	}
	plain := filepath.Join(above, "plain", "sub")
	os.MkdirAll(plain, 0o755)
	started("outside a repository, above the working directory", plain)
	os.MkdirAll(filepath.Join(plain, "_agent"), 0o755)
	os.WriteFile(filepath.Join(plain, "_agent", "hooks.json"), []byte("{}"), 0o644)
	refused("outside a repository, in the working directory", plain, filepath.Join(plain, "_agent", "hooks.json"))

	work := t.TempDir()
	// agy's instruction files: the agents' file and GEMINI.md.
	for _, name := range []string{"AGENTS" + ".md", "GEMINI.md"} {
		os.WriteFile(filepath.Join(work, name), []byte("context"), 0o644)
	}
	if res := executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) { r.WorkDir = work }).res; res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("context files: %+v", res)
	}
}
