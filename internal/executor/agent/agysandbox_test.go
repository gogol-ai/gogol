//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// A sandboxed agy worker and reviewer: each may write the runtime paths of
// its own home and open a pseudo-terminal; not its settings, its marker, a
// hook, another home or the rest of the state; the worker may write the
// tree, the reviewer may not.
func TestAgySandbox(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	operatorHome(t)
	state := t.TempDir()
	homes := filepath.Join(state, "runs", "r", "homes", "a")
	try := func(name, path string) string {
		return `(echo x >> "` + path + `") 2>/dev/null && ` + name + `=wrote || ` + name + `=denied; `
	}
	g := "$HOME/.gemini/antigravity-cli"
	y := fakeAgy(t, try("w", "$PWD/edit.txt")+try("c", g+"/conversations/c1")+try("b", g+"/brain/plan.md")+
		try("s", g+"/settings.json")+try("m", "$HOME/.gemini/antigravity-unified-session")+
		try("h", "$HOME/.gemini/config/hooks.json")+try("t", g+"/antigravity-oauth-token-unified")+
		try("o", "$OTHER/conversations/x")+try("x", "$STATE/evil")+
		`(exec 3<>/dev/ptmx) 2>/dev/null && p=opened || p=denied
r="work=$w conv=$c brain=$b settings=$s marker=$m hook=$h token=$t other=$o state=$x pty=$p"`)
	run := func(role, other string, readOnly bool, cfg map[string]string) executor.Result {
		return executeReq(t, context.Background(), y, "p", cfg, nil, func(r *executor.Request) {
			r.Agent.HomeDir = filepath.Join(homes, role)
			r.Sandbox = &executor.Sandbox{StateDir: state, ReadOnlyWorkDir: readOnly}
			r.Environ = append(os.Environ(), "OTHER="+filepath.Join(homes, other, ".gemini", "antigravity-cli"), "STATE="+state)
		}).res
	}
	// The reviewer's home exists first, so that the worker's write to it
	// is refused by the sandbox, not by a missing directory.
	os.MkdirAll(filepath.Join(homes, "reviewer", ".gemini", "antigravity-cli", "conversations"), 0o700)
	res := run("worker", "reviewer", false, agyCfg)
	want := "work=wrote conv=wrote brain=wrote settings=denied marker=denied hook=denied token=denied other=denied state=denied pty=opened"
	if res.Outcome != executor.OutcomeSucceeded || res.Agent.Reply != want {
		t.Fatalf("worker: %+v\nwant %s", res, want)
	}
	res = run("reviewer", "worker", true, map[string]string{workflow.ConfigPermissionMode: "plan"})
	want = strings.Replace(want, "work=wrote", "work=denied", 1)
	if res.Outcome != executor.OutcomeSucceeded || res.Agent.Reply != want {
		t.Fatalf("reviewer: %+v\nwant %s", res, want)
	}
	// What the agent tried to leave is not there for the next attempt.
	if b, _ := os.ReadFile(filepath.Join(homes, "worker", ".gemini", "antigravity-cli", "settings.json")); !strings.Contains(string(b), "request-review") {
		t.Fatalf("settings = %s", b)
	}
	if res := run("worker", "reviewer", false, agyCfg); res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("next attempt: %+v", res)
	}
}
