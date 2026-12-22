//go:build unix

package cli_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The plans of the built-in providers, byte for byte. The files under
// testdata/plangolden/want were written by the providers as they were when
// each was a Go package of its own; set GOGOL_UPDATE_GOLDEN=1 to write them
// again, which is a decision to change every such plan.
func TestPlanGolden(t *testing.T) {
	t.Parallel()
	golden, err := filepath.Abs(filepath.Join("testdata", "plangolden"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, provider, dir string }{
		{"add-greeting", "openspec", "openspec/changes/add-greeting"},
		{"add-report", "openspec", "openspec/changes/add-report"},
		{"bare", "openspec", "openspec/changes/bare"},
		{"001-search", "speckit", "specs/001-search"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setenv(t, "XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(filepath.Join(golden, "in"))); err != nil {
				t.Fatal(err)
			}
			out, errOut, code := gogol(t, dir, "plan", c.provider, c.dir, "--out", "plan", "--profile", "profile.yaml")
			if code != 0 {
				t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
			}
			got := tree(t, filepath.Join(dir, "plan"))
			want := filepath.Join(golden, "want", c.name)
			if os.Getenv("GOGOL_UPDATE_GOLDEN") != "" {
				os.RemoveAll(want)
				for name, data := range got {
					writeFile(t, filepath.Join(want, filepath.FromSlash(name)), data, 0o644)
				}
				return
			}
			expected := tree(t, want)
			if len(expected) == 0 {
				t.Fatalf("no golden files in %s", want)
			}
			for name, data := range expected {
				if got[name] != data {
					t.Errorf("%s differs from the golden file:\n%s", name, got[name])
				}
			}
			for name := range got {
				if _, ok := expected[name]; !ok {
					t.Errorf("%s was written and is not among the golden files", name)
				}
			}
		})
	}
}

// tree reads every file under root, by slash-separated relative path.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		files[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return files
}

// specKitWithOutsideMemory makes a Spec Kit project whose .specify/memory is
// a symbolic link to a directory outside the project that holds a
// constitution.
func specKitWithOutsideMemory(t *testing.T) string {
	t.Helper()
	dir := planDir(t)
	writeFile(t, filepath.Join(dir, "specs", "001-x", "tasks.md"), "## Phase 1: Setup\n\n- [ ] T001 do it\n", 0o644)
	writeFile(t, filepath.Join(dir, "specs", "001-x", "plan.md"), "# Plan\n", 0o644)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "constitution.md"), "# Principles\n", 0o644)
	if err := os.MkdirAll(filepath.Join(dir, ".specify"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".specify", "memory")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A constitution reached through a link that leaves the project is not
// named: the files a provider selects are opened inside the project only.
// The provider that was a Go package named it; this is one of the two
// inputs for which a built-in provider's plan changed on purpose. The next
// place Spec Kit keeps a constitution in is taken instead.
func TestPlanSpecKitConstitutionBehindALinkOutside(t *testing.T) {
	t.Parallel()
	dir := specKitWithOutsideMemory(t)
	prompt := func() string {
		t.Helper()
		out, errOut, code := gogol(t, dir, "plan", "speckit", "specs/001-x", "--out", "plan", "--profile", "p.yaml", "--force")
		if code != 0 {
			t.Fatalf("plan: %d\n%s\n%s", code, out, errOut)
		}
		data, err := os.ReadFile(filepath.Join(dir, "plan", "prompts", "group-1.md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := prompt(); strings.Contains(got, "constitution.md") {
		t.Errorf("the prompt names a constitution outside the project:\n%s", got)
	}
	writeFile(t, filepath.Join(dir, "memory", "constitution.md"), "# Principles\n", 0o644)
	if got := prompt(); !strings.Contains(got, "`memory/constitution.md`") || strings.Contains(got, ".specify/memory") {
		t.Errorf("the second place of a constitution is not taken:\n%s", got)
	}

	// The same link to a directory inside the project still names the file.
	os.Remove(filepath.Join(dir, ".specify", "memory"))
	writeFile(t, filepath.Join(dir, "shared", "constitution.md"), "# Principles\n", 0o644)
	// An absolute link, as a relative one, stays inside when its target does.
	if err := os.Symlink(filepath.Join(dir, "shared"), filepath.Join(dir, ".specify", "memory")); err != nil {
		t.Fatal(err)
	}
	if got := prompt(); !strings.Contains(got, "`.specify/memory/constitution.md`") {
		t.Errorf("a constitution behind a link inside the project is not named:\n%s", got)
	}
}
