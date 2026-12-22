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

// replyScript replies with what the binary was started as and saw.
const replyScript = "cat >/dev/null\n" +
	`printf '{"event":"result","status":"SUCCESS","response":"argv0=%s update=%s"}\n' "$FAKEAGY_ARGV0" "${AGY_CLI_DISABLE_AUTO_UPDATE-unset}"` + "\n"

// wrapper writes the recorded form of agy's command wrapper for target.
func wrapper(t *testing.T, target string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agy")
	body := "#!/bin/bash\nAGY_CLI_DISABLE_AUTO_UPDATE=\"true\" exec \"" + target + "\"  \"$@\"\n"
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func calls(t *testing.T, bin string) int {
	b, _ := os.ReadFile(bin + ".calls")
	return strings.Count(string(b), "version")
}

func TestAgyBinaryStartedDirectly(t *testing.T) {
	bin := nativeAgy(t, replyScript)
	real, _ := filepath.EvalSymlinks(bin)
	// The wrapper names the binary through a symbolic link: had the
	// wrapper run, the binary would be started by the link's name.
	link := filepath.Join(t.TempDir(), "antigravity")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	e := &Executor{}
	o := execute(t, context.Background(), agyRunner(wrapper(t, link)), "p", agyCfg, e)
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "argv0="+real+" update=true" {
		t.Fatalf("res = %+v", o.res)
	}
	// The version is read once per binary and run.
	execute(t, context.Background(), agyRunner(bin), "p", agyCfg, e)
	if n := calls(t, bin); n != 1 {
		t.Fatalf("version read %d times in one run", n)
	}
	executeReq(t, context.Background(), agyRunner(bin), "p", agyCfg, e, func(r *executor.Request) { r.RunID = "r2" })
	if n := calls(t, bin); n != 2 {
		t.Fatalf("version read %d times in two runs", n)
	}
}

func TestAgyVersionGate(t *testing.T) {
	bin := nativeAgy(t, replyScript)
	os.WriteFile(bin+".version", []byte("1.7.0\n"), 0o644)
	o := execute(t, context.Background(), agyRunner(bin), "p", agyCfg, nil)
	if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !o.res.NotStarted ||
		!strings.Contains(o.res.Error, `"1.7.0"`) || !strings.Contains(o.res.Error, "recorded: 1.6.1") {
		t.Fatalf("res = %+v", o.res)
	}
}

// Between two attempts of a run the binary is replaced and the wrapper is
// left as it was: the second attempt reads the version again.
func TestAgyBinaryReplacedBehindWrapper(t *testing.T) {
	bin := nativeAgy(t, replyScript)
	w := wrapper(t, bin)
	e := &Executor{}
	if o := execute(t, context.Background(), agyRunner(w), "p", agyCfg, e); o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("first: %+v", o.res)
	}
	newer := nativeAgy(t, replyScript)
	os.WriteFile(newer+".version", []byte("1.7.0\n"), 0o644)
	os.Rename(newer+".version", bin+".version")
	if err := os.Rename(newer, bin); err != nil {
		t.Fatal(err)
	}
	o := execute(t, context.Background(), agyRunner(w), "p", agyCfg, e)
	if o.res.ErrorClass != executor.ClassFatal || !o.res.NotStarted || !strings.Contains(o.res.Error, `"1.7.0"`) {
		t.Fatalf("second: %+v", o.res)
	}
}

func TestAgyUnknownWrapper(t *testing.T) {
	bin := nativeAgy(t, replyScript)
	for name, body := range map[string]string{
		"another shell":   "#!/bin/sh\nexec \"" + bin + "\" \"$@\"\n",
		"a second line":   "#!/bin/bash\necho hi\nexec \"" + bin + "\" \"$@\"\n",
		"another setting": "#!/bin/bash\nAGY_LS_ADDRESS=x exec \"" + bin + "\" \"$@\"\n",
		"no arguments":    "#!/bin/bash\nexec \"" + bin + "\"\n",
		"plain script":    "#!/bin/bash\ncat >/dev/null; echo '{}'\n",
	} {
		p := filepath.Join(t.TempDir(), "agy")
		os.WriteFile(p, []byte(body), 0o755)
		o := execute(t, context.Background(), agyRunner(p), "p", agyCfg, nil)
		if o.res.ErrorClass != executor.ClassFatal || !o.res.NotStarted || !strings.Contains(o.res.Error, "cannot tell which binary it runs") {
			t.Errorf("%s: %+v", name, o.res)
		}
	}
	// A wrapper whose target is not named antigravity, or is a script.
	other := filepath.Join(filepath.Dir(bin), "other")
	os.Link(bin, other)
	script := filepath.Join(t.TempDir(), "antigravity")
	os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755)
	for _, target := range []string{other, script} {
		o := execute(t, context.Background(), agyRunner(wrapper(t, target)), "p", agyCfg, nil)
		if o.res.ErrorClass != executor.ClassFatal || !strings.Contains(o.res.Error, "cannot tell which binary it runs") {
			t.Errorf("%s: %+v", target, o.res)
		}
	}
}

func TestWrapperTarget(t *testing.T) {
	w := runner.Agy.Wrapper
	for _, c := range []struct{ script, want string }{
		{"#!/bin/bash\nAGY_CLI_DISABLE_AUTO_UPDATE=\"true\" exec \"/opt/a b,1/antigravity\"  \"$@\"\n", "/opt/a b,1/antigravity"},
		{"#!/bin/bash\nexec /opt/x/antigravity \"$@\"", "/opt/x/antigravity"},
		{"#!/bin/bash\nAGY_CLI_DISABLE_AUTO_UPDATE=true exec /opt/x/antigravity \"$@\"\n", "/opt/x/antigravity"},
		{"#!/bin/bash\nexec \"$HOME/antigravity\" \"$@\"\n", ""},
		{"#!/bin/bash\nexec antigravity \"$@\"\n", ""},
		{"#!/bin/bash\nexec /opt/x/antigravity \"$@\"; rm -rf /\n", ""},
		{"#!/bin/bash\nexec /opt/x/antigravity `id` \"$@\"\n", ""},
		{"#!/bin/bash\n\nexec /opt/x/antigravity \"$@\"\n", ""},
	} {
		got, why := wrapperTarget(w, []byte(c.script))
		if got != c.want || (c.want == "") != (why != "") {
			t.Errorf("%q: %q, %q", c.script, got, why)
		}
	}
}

func TestAgyRefusedOnOtherSystems(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("agy was recorded on macOS")
	}
	o := execute(t, context.Background(), agyRunner("/opt/agy/agy"), "p", agyCfg, nil)
	if o.res.ErrorClass != executor.ClassFatal || !o.res.NotStarted || !strings.Contains(o.res.Error, "not supported on "+runtime.GOOS) {
		t.Fatalf("res = %+v", o.res)
	}
}
