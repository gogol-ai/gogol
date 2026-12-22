//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
)

// homeAgy is an agy whose reply names its HOME and arguments, and that
// leaves a conversation in its home and runs body.
func homeAgy(t *testing.T, body string) string {
	t.Helper()
	return fakeAgy(t, `c="$HOME/.gemini/antigravity-cli/conversations"; mkdir -p "$c"; n=$(ls "$c" | wc -l | tr -d ' '); touch "$c/conv-$n"
`+body+`
r="home=$HOME convs=$((n+1)) args=$(echo "$*" | tr -d '"')"`)
}

// operatorHome makes a home for gogol itself, with the operator's agy
// configuration and a hook in it.
func operatorHome(t *testing.T) string {
	op := t.TempDir()
	os.MkdirAll(filepath.Join(op, ".gemini", "config"), 0o755)
	os.WriteFile(filepath.Join(op, ".gemini", "config", "hooks.json"), []byte(`{"hooks":{}}`), 0o644)
	os.MkdirAll(filepath.Join(op, "Library", "Keychains"), 0o755)
	t.Setenv("HOME", op)
	return op
}

func TestAgyHomeMadeAndGiven(t *testing.T) {
	op := operatorHome(t)
	home := filepath.Join(t.TempDir(), "runs", "r", "homes", "a", "worker")
	withHome := func(r *executor.Request) { r.Agent.HomeDir = home }
	y := homeAgy(t, "")
	o := executeReq(t, context.Background(), y, "p", agyCfg, nil, withHome)
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", o.res)
	}
	reply := o.res.Agent.Reply
	if !strings.HasPrefix(reply, "home="+home+" convs=1 args=--settings "+strings.ReplaceAll(runner.Agy.OwnHome.SettingsJSON, `"`, "")+" --no-server ") {
		t.Fatalf("reply = %q", reply)
	}
	settings, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil || !strings.Contains(string(settings), `"toolPermission":"request-review"`) || !strings.Contains(string(settings), `"permissions":{}`) {
		t.Fatalf("settings = %q, %v", settings, err)
	}
	if st, err := os.Lstat(filepath.Join(home, ".gemini", "antigravity-unified-session")); err != nil || !st.Mode().IsRegular() || st.Size() != 0 {
		t.Fatalf("marker: %v %v", st, err)
	}
	target, err := os.Readlink(filepath.Join(home, "Library", "Keychains"))
	if runtime.GOOS == "darwin" && (err != nil || target != filepath.Join(op, "Library", "Keychains")) {
		t.Fatalf("keychain link = %q, %v", target, err)
	}
	if runtime.GOOS != "darwin" && err == nil {
		t.Fatalf("keychain link made on %s", runtime.GOOS)
	}
	// The operator's own configuration is neither used nor changed.
	entries, _ := os.ReadDir(filepath.Join(op, ".gemini"))
	if len(entries) != 1 || entries[0].Name() != "config" {
		t.Fatalf("operator's .gemini = %v", entries)
	}

	// The next attempt of the role, or the same after a resume, has the
	// same home and finds the conversation; settings changed by the agent
	// are written again.
	os.WriteFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"), []byte(`{"toolPermission":"always-proceed"}`), 0o600)
	o = executeReq(t, context.Background(), y, "p", agyCfg, nil, withHome)
	if o.res.Outcome != executor.OutcomeSucceeded || !strings.HasPrefix(o.res.Agent.Reply, "home="+home+" convs=2 ") {
		t.Fatalf("second attempt: %+v", o.res)
	}
	if settings, _ := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")); !strings.Contains(string(settings), "request-review") {
		t.Fatalf("settings not written again: %s", settings)
	}

	// Another home (another run, task or role) starts empty.
	other := filepath.Join(t.TempDir(), "runs", "r2", "homes", "a", "worker")
	o = executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) { r.Agent.HomeDir = other })
	if !strings.HasPrefix(o.res.Agent.Reply, "home="+other+" convs=1 ") {
		t.Fatalf("other home: %+v", o.res)
	}
	// A task's env cannot give another HOME.
	o = executeReq(t, context.Background(), y, "p", agyCfg, nil, func(r *executor.Request) {
		r.Agent.HomeDir = home
		r.Environ = []string{"PATH=" + os.Getenv("PATH"), "HOME=/elsewhere"}
	})
	if !strings.HasPrefix(o.res.Agent.Reply, "home="+home+" ") {
		t.Fatalf("env HOME: %+v", o.res)
	}
}

// What an attempt left in the home that gogol did not put there, and agy
// was not recorded writing, refuses the next attempt before the start.
func TestAgyHomeChecked(t *testing.T) {
	operatorHome(t)
	for _, c := range []struct{ name, body, path string }{
		{"hook", `mkdir -p "$HOME/.gemini/config"; echo '{}' > "$HOME/.gemini/config/hooks.json"`, ".gemini/config/hooks.json"},
		{"mcp in settings dir", `echo '{}' > "$HOME/.gemini/antigravity-cli/mcp_config.json"`, ".gemini/antigravity-cli/mcp_config.json"},
		{"empty mcp in settings dir", `: > "$HOME/.gemini/antigravity-cli/mcp_config.json"`, ".gemini/antigravity-cli/mcp_config.json"},
		{"mcp in config dir", `mkdir -p "$HOME/.gemini/config"; echo '{"mcpServers":{}}' > "$HOME/.gemini/config/mcp_config.json"`, ".gemini/config/mcp_config.json"},
		{"mcp in config dir a link", `mkdir -p "$HOME/.gemini/config"; ln -s /dev/null "$HOME/.gemini/config/mcp_config.json"`, ".gemini/config/mcp_config.json"},
		{"mcp in config dir a directory", `mkdir -p "$HOME/.gemini/config/mcp_config.json"`, ".gemini/config/mcp_config.json"},
		{"hook inside a recorded tree", `mkdir -p "$HOME/.gemini/antigravity-cli/builtin/p"; echo '{}' > "$HOME/.gemini/antigravity-cli/builtin/p/hooks.json"`, ".gemini/antigravity-cli/builtin/p/hooks.json"},
		{"token file", `echo t > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified"`, ".gemini/antigravity-cli/antigravity-oauth-token-unified"},
		{"dotfile", `echo x > "$HOME/.gitconfig"`, ".gitconfig"},
		{"link in a tree", `ln -s / "$HOME/.gemini/antigravity-cli/cache"`, ".gemini/antigravity-cli/cache"},
		{"marker made a link", `rm "$HOME/.gemini/antigravity-unified-session"; ln -s /etc/hosts "$HOME/.gemini/antigravity-unified-session"`, ".gemini/antigravity-unified-session"},
		{"log link outside the log directory", `ln -s ../../../.ssh/id "$HOME/.gemini/antigravity-cli/cli.log"`, ".gemini/antigravity-cli/cli.log"},
		{"log link absolute", `mkdir -p "$HOME/.gemini/antigravity-cli/log"; ln -s "$HOME/.gemini/antigravity-cli/log/x.log" "$HOME/.gemini/antigravity-cli/cli.log"`, ".gemini/antigravity-cli/cli.log"},
		{"log link climbing back", `ln -s log/../settings.json "$HOME/.gemini/antigravity-cli/cli.log"`, ".gemini/antigravity-cli/cli.log"},
		{"log link to the log directory", `ln -s log "$HOME/.gemini/antigravity-cli/cli.log"`, ".gemini/antigravity-cli/cli.log"},
		{"settings dir made a link", `mv "$HOME/.gemini/antigravity-cli" "$HOME/x"; ln -s "$HOME/x" "$HOME/.gemini/antigravity-cli"`, ".gemini/antigravity-cli"},
	} {
		home := filepath.Join(t.TempDir(), "home")
		withHome := func(r *executor.Request) { r.Agent.HomeDir = home }
		o := executeReq(t, context.Background(), homeAgy(t, c.body), "p", agyCfg, nil, withHome)
		if o.res.Outcome != executor.OutcomeSucceeded {
			t.Fatalf("%s: first attempt: %+v", c.name, o.res)
		}
		y := homeAgy(t, `touch "$PWD/started"`)
		o = executeReq(t, context.Background(), y, "p", agyCfg, nil, withHome)
		res := o.res
		if res.Outcome != executor.OutcomeFailed || res.ErrorClass != executor.ClassFatal || !res.NotStarted ||
			!strings.Contains(res.Error, filepath.Join(home, filepath.FromSlash(c.path))) {
			t.Errorf("%s: %+v", c.name, res)
		}
		if _, err := os.Stat(filepath.Join(o.req.WorkDir, "started")); err == nil {
			t.Errorf("%s: the program ran", c.name)
		}
	}
	// What agy was recorded writing does not refuse the next attempt.
	home := filepath.Join(t.TempDir(), "home")
	withHome := func(r *executor.Request) { r.Agent.HomeDir = home }
	recorded := `mkdir -p "$HOME/.gemini/config/projects/x" "$HOME/.gemini/antigravity-cli/brain/c1" "$HOME/.gemini/antigravity-cli/log"
echo '{}' > "$HOME/.gemini/config/config.json"; echo p > "$HOME/.gemini/antigravity-cli/brain/c1/plan.md"
echo l > "$HOME/.gemini/antigravity-cli/log/x.log"; : > "$HOME/.gemini/antigravity-cli/conversation_summaries.db"
: > "$HOME/.gemini/config/mcp_config.json"; : > "$HOME/.gemini/config/.migrated"
echo id > "$HOME/.gemini/antigravity-cli/installation_id"; echo s > "$HOME/.gemini/antigravity-cli/jetski_state.pbtxt"
echo l > "$HOME/.gemini/antigravity-cli/cli.log"; mkdir -p "$HOME/.gemini/antigravity-cli/media_cas/cas"`
	// Under gogol agy makes cli.log a link to its newest log.
	logLink := `rm "$HOME/.gemini/antigravity-cli/cli.log"; echo l > "$HOME/.gemini/antigravity-cli/log/cli-20261220_232522.log"
ln -s log/cli-20261220_232522.log "$HOME/.gemini/antigravity-cli/cli.log"`
	for i, body := range []string{recorded, "", logLink, ""} {
		if o := executeReq(t, context.Background(), homeAgy(t, body), "p", agyCfg, nil, withHome); o.res.Outcome != executor.OutcomeSucceeded {
			t.Fatalf("recorded paths, attempt %d: %+v", i+1, o.res)
		}
	}
	// A keychain link that points elsewhere refuses it too.
	if runtime.GOOS == "darwin" {
		link := filepath.Join(home, "Library", "Keychains")
		os.Remove(link)
		os.Symlink(t.TempDir(), link)
		if o := executeReq(t, context.Background(), homeAgy(t, ""), "p", agyCfg, nil, withHome); o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, link) {
			t.Fatalf("keychain link elsewhere: %+v", o.res)
		}
	}
}

func TestAgyHomeRequired(t *testing.T) {
	o := executeReq(t, context.Background(), homeAgy(t, ""), "p", agyCfg, nil, func(r *executor.Request) { r.Agent.HomeDir = "" })
	if o.res.Outcome != executor.OutcomeInfraError || !strings.Contains(o.res.Error, "no home directory") {
		t.Fatalf("res = %+v", o.res)
	}
}
