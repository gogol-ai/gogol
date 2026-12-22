package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// homeFixture adds two homes to the state directory: this attempt's, with a
// runtime directory and a settings file beside it, and another one's.
func homeFixture(t *testing.T, f fixture) (runtime, settings, other string) {
	t.Helper()
	home := filepath.Join(f.state, "runs", "r", "homes", "a", "worker")
	runtime = filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	settings = filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	other = filepath.Join(f.state, "runs", "r", "homes", "a", "reviewer", ".gemini", "antigravity-cli", "conversations")
	for _, d := range []string{runtime, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(settings, []byte("{}"), 0o600)
	return runtime, settings, other
}

// The home's runtime paths gogol grants are writable, for a worker and a
// reviewer; the rest of the home, another home and the state stay
// read-only.
func TestHomeGrant(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	rt, settings, other := homeFixture(t, f)
	for _, ro := range []bool{false, true} {
		p := f.policy()
		p.ReadOnlyWorkDir = ro
		p.Home = []string{rt}
		mustWrite(t, p, f.work, filepath.Join(rt, "conv"))
		mustFail(t, p, f.work, "echo x > '"+settings+"'")
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(filepath.Dir(settings), "hooks.json")+"'")
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(other, "conv")+"'")
		mustFail(t, p, f.work, "echo x > '"+filepath.Join(f.state, "evil")+"'")
	}
}

// With the state inside a read-only working directory, the reviewer's own
// home is still writable, and the tree is not.
func TestHomeInsideReadOnlyWorkDir(t *testing.T) {
	requireSandbox(t)
	work := filepath.Join(t.TempDir(), "work")
	f := fixture{work: work, state: filepath.Join(work, ".gogol")}
	rt, settings, _ := homeFixture(t, f)
	p := Policy{WorkDir: work, StateDir: f.state, ReadOnlyWorkDir: true, Home: []string{rt}}
	mustWrite(t, p, work, filepath.Join(rt, "plan.md"))
	mustFail(t, p, work, "echo x > '"+filepath.Join(work, "a.txt")+"'")
	mustFail(t, p, work, "echo x > '"+settings+"'")
	// Protect wins over the home.
	p.Protect = []string{filepath.Join(rt, "pinned")}
	mustFail(t, p, work, "echo x > '"+filepath.Join(rt, "pinned")+"'")
}

func TestHomeAndDeviceRefusals(t *testing.T) {
	f := newFixture(t)
	p := f.policy()
	p.Home = []string{f.outside}
	if _, err := Wrap(p, "/bin/true", nil); err == nil || !strings.Contains(err.Error(), "not inside the state directory") {
		t.Errorf("home outside the state: %v", err)
	}
	p = f.policy()
	p.Devices = []string{"/etc/passwd"}
	if _, err := Wrap(p, "/bin/true", nil); err == nil || !strings.Contains(err.Error(), "not a device file") {
		t.Errorf("device: %v", err)
	}
	// sandbox_write still may not name the state, a home included.
	p = f.policy()
	p.Write = []string{filepath.Join(f.state, "runs", "r", "homes")}
	if _, err := Wrap(p, "/bin/true", nil); err == nil {
		t.Error("a sandbox_write path in the state was accepted")
	}
}

// The pseudo-terminal device is writable only when the policy names it.
func TestDevice(t *testing.T) {
	requireSandbox(t)
	if runtime.GOOS != "darwin" {
		t.Skip("bubblewrap binds /dev whole")
	}
	f := newFixture(t)
	open := "exec 3<>/dev/ptmx"
	mustFail(t, f.policy(), f.work, open)
	p := f.policy()
	p.Devices = []string{"/dev/ptmx"}
	if out, ok := sh(t, p, f.work, open); !ok {
		t.Errorf("open /dev/ptmx: %s", out)
	}
}
