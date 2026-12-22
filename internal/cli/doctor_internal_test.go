//go:build unix

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runner"
)

// doctor reports an administrator's settings file for agy, which refuses
// every attempt, before the run meets it; a program gogol does not know
// and a machine without the file report nothing.
func TestDoctorSystemFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var out bytes.Buffer
	r := &doctorReport{out: &out}
	agy := &runnerUse{runner: "agy", users: []string{"task a", "review of a"}, profile: runner.Agy}
	if doctorSystemFiles(r, agy, root) || doctorSystemFiles(r, &runnerUse{runner: "mine"}, root) || r.failed != 0 || out.Len() != 0 {
		t.Fatalf("without the file: failed = %d, out = %q", r.failed, out.String())
	}
	p := filepath.Join(root, "Library", "Application Support", "Antigravity", "admin_settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !doctorSystemFiles(r, agy, root) || r.failed != 1 {
		t.Fatalf("with the file: failed = %d, out = %q", r.failed, out.String())
	}
	for _, want := range []string{"FAIL", "runner", "agy: " + p + " exists", "permission preset", "every attempt would be refused (task a, review of a)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %q", want, out.String())
		}
	}
}

// doctor reports a runner whose program gogol does not run on this
// system, as an attempt would refuse it; on a supported system and for a
// program gogol does not know it reports nothing.
func TestDoctorSystem(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	r := &doctorReport{out: &out}
	agy := &runnerUse{runner: "agy", users: []string{"task a", "review of a"}, profile: runner.Agy}
	if doctorSystem(r, agy, "darwin") || doctorSystem(r, &runnerUse{runner: "mine"}, "linux") || r.failed != 0 || out.Len() != 0 {
		t.Fatalf("supported: failed = %d, out = %q", r.failed, out.String())
	}
	if !doctorSystem(r, agy, "linux") || r.failed != 1 {
		t.Fatalf("linux: failed = %d, out = %q", r.failed, out.String())
	}
	for _, want := range []string{"FAIL", "runner", "agy: ", "is not supported on linux yet", "sign-in", "every attempt would be refused (task a, review of a)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %q", want, out.String())
		}
	}
}
