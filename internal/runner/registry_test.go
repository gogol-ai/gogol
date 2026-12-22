package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeRunner(t *testing.T, dir, file, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const projectClaude = "name: claude\ncustom_program: true\ncommand: [my-claude, \"{prompt}\"]\noutput: {format: text}\n"

func TestBuiltinsResolveWithoutFiles(t *testing.T) {
	r := New(filepath.Join(t.TempDir(), "none"), filepath.Join(t.TempDir(), "none"))
	for _, name := range []string{"claude", "codex"} {
		res, err := r.Resolve(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Source != SourceBuiltin || res.Location != "builtin:"+name {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

func TestProjectShadowsBuiltin(t *testing.T) {
	proj := t.TempDir()
	writeRunner(t, proj, "claude.yaml", projectClaude)
	r := New(proj, "")
	res, err := r.Resolve("claude")
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != SourceProject || res.Spec.Program() != "my-claude" {
		t.Fatalf("res = %+v", res)
	}
	for _, l := range r.List() {
		if l.Name == "claude" {
			if l.Source != SourceProject || !reflect.DeepEqual(l.Shadows, []string{"builtin:claude"}) {
				t.Fatalf("listing = %+v", l)
			}
			return
		}
	}
	t.Fatal("claude not listed")
}

func TestUserLevelBetweenProjectAndBuiltin(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	writeRunner(t, user, "claude.yaml", projectClaude)
	writeRunner(t, proj, "claude.yaml", strings.Replace(projectClaude, "my-claude", "proj-claude", 1))
	r := New(proj, user)
	res, _ := r.Resolve("claude")
	if res.Spec.Program() != "proj-claude" {
		t.Fatalf("project level did not win: %+v", res)
	}
	r = New(filepath.Join(proj, "none"), user)
	res, _ = r.Resolve("claude")
	if res.Source != SourceUser {
		t.Fatalf("user level did not win over builtin: %+v", res)
	}
}

func TestUnknownRunnerNamesSearchedLocations(t *testing.T) {
	proj, user := t.TempDir(), t.TempDir()
	_, err := New(proj, user).Resolve("gemini")
	if err == nil || !strings.Contains(err.Error(), proj) || !strings.Contains(err.Error(), user) ||
		!strings.Contains(err.Error(), "built-in") {
		t.Fatalf("err = %v", err)
	}
}

func TestNameMismatch(t *testing.T) {
	proj := t.TempDir()
	writeRunner(t, proj, "foo.yaml", "name: bar\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n")
	if _, err := New(proj, "").Resolve("foo"); err == nil || !strings.Contains(err.Error(), "bar") {
		t.Fatalf("err = %v", err)
	}
}

func TestBrokenFileDoesNotFallThrough(t *testing.T) {
	user := t.TempDir()
	writeRunner(t, user, "claude.yaml", "name: claude\nbogus: 1\n")
	r := New("", user)
	if _, err := r.Resolve("claude"); err == nil || !strings.Contains(err.Error(), filepath.Join(user, "claude.yaml")) {
		t.Fatalf("err = %v", err)
	}
	var found bool
	for _, l := range r.List() {
		if l.Name == "claude" {
			found = l.Err != nil && l.Source == SourceUser
		}
	}
	if !found {
		t.Fatal("broken runner not listed with its error")
	}
}

func TestInvalidNameIsNotAPath(t *testing.T) {
	if _, err := New(t.TempDir(), "").Resolve("../etc/passwd"); err == nil {
		t.Fatal("accepted")
	}
}

func TestDefaultUserDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	if got := DefaultUserDir(); got != "/cfg/gogol/runners" {
		t.Errorf("got %q", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/nonexistent/u")
	if got := DefaultUserDir(); got != "/nonexistent/u/.config/gogol/runners" {
		t.Errorf("got %q", got)
	}
}

func TestForWorkflowUsesSiblingRunnersDir(t *testing.T) {
	dir := t.TempDir()
	writeRunner(t, filepath.Join(dir, ProjectDirName), "mine.yaml",
		"name: mine\ncustom_program: true\ncommand: [mine, \"{prompt}\"]\noutput: {format: text}\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := ForWorkflow(filepath.Join(dir, "wf.yaml")).Resolve("mine"); err != nil {
		t.Fatal(err)
	}
}

// A project runner file that exists but cannot be read (a dangling symlink,
// no permission) is an error, never a silent fall-through to the built-in.
func TestUnreadableFileDoesNotFallThrough(t *testing.T) {
	proj := t.TempDir()
	if err := os.Symlink(filepath.Join(proj, "missing.yaml"), filepath.Join(proj, "claude.yaml")); err != nil {
		t.Fatal(err)
	}
	if res, err := New(proj, "").Resolve("claude"); err == nil {
		t.Fatalf("dangling symlink resolved to %s", res.Location)
	}

	proj = t.TempDir()
	writeRunner(t, proj, "claude.yaml", projectClaude)
	if err := os.Chmod(proj, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(proj, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if res, err := New(proj, "").Resolve("claude"); err == nil {
		t.Fatalf("unreadable project directory resolved to %s", res.Location)
	}
}

// A symbolic link to a runner file is a definition like the file itself.
func TestSymlinkToRunnerFileResolves(t *testing.T) {
	store, proj := t.TempDir(), t.TempDir()
	writeRunner(t, store, "real.yaml", projectClaude)
	if err := os.Symlink(filepath.Join(store, "real.yaml"), filepath.Join(proj, "claude.yaml")); err != nil {
		t.Fatal(err)
	}
	res, err := New(proj, "").Resolve("claude")
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != SourceProject || res.Spec.Program() != "my-claude" {
		t.Fatalf("res = %+v", res)
	}
}

// Resolving looks one name up and does not list the directory: a directory
// that may be searched and not listed still resolves.
func TestSearchableUnlistableDirResolves(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	proj := t.TempDir()
	writeRunner(t, proj, "claude.yaml", projectClaude)
	if err := os.Chmod(proj, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(proj, 0o755) })
	r := New(proj, "")
	res, err := r.Resolve("claude")
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != SourceProject {
		t.Fatalf("res = %+v", res)
	}
	if res, err := r.Resolve("codex"); err != nil || res.Source != SourceBuiltin {
		t.Fatalf("codex: %+v, %v", res, err)
	}
}

// A directory in place of a runner file is that name's definition and does
// not load; the built-in below it is not used.
func TestDirectoryInPlaceOfRunnerFile(t *testing.T) {
	proj := t.TempDir()
	if err := os.Mkdir(filepath.Join(proj, "claude.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	if res, err := New(proj, "").Resolve("claude"); err == nil {
		t.Fatalf("a directory resolved to %s", res.Location)
	}
}
