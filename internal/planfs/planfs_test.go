//go:build unix

package planfs

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/plan"
)

// output is a plan with a task and a prompt for each group; text tells one
// plan's files from another's.
func output(text string, groups ...int) *plan.Output {
	var wf strings.Builder
	fmt.Fprintf(&wf, "%s(%s)\ntasks:\n", plan.HeaderPrefix, text)
	out := &plan.Output{}
	for _, n := range groups {
		fmt.Fprintf(&wf, "  - id: %s\n    prompt: %s\n", plan.TaskID(n), plan.PromptName(n))
		out.Prompts = append(out.Prompts, plan.File{Name: plan.PromptName(n), Data: fmt.Appendf(nil, "%s %d\n", text, n)})
	}
	out.Workflow = []byte(wf.String())
	return out
}

// files are the files out is written as, by name.
func files(out *plan.Output) map[string]string {
	m := map[string]string{plan.WorkflowFile: string(out.Workflow)}
	for _, f := range out.Prompts {
		m[f.Name] = string(f.Data)
	}
	return m
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wantTree fails unless dir holds exactly the files in want.
func wantTree(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		got[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("%s holds\n%q\nwant\n%q", dir, got, want)
	}
}

// wantOnly fails unless the names in dir are exactly names, sorted: no
// temporary directory was left.
func wantOnly(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(names, " ") {
		t.Fatalf("%s holds %q, want %q", dir, got, names)
	}
}

func write(t *testing.T, dir string, out *plan.Output, replace bool) {
	t.Helper()
	target, err := Check(dir, out, replace)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if err := target.Write(); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

// lock takes away the right to change dir until the test ends.
func lock(t *testing.T, dir string) (unlock func()) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	unlock = func() { os.Chmod(dir, 0o755) }
	t.Cleanup(unlock)
	return unlock
}

func TestWriteNewPlan(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dir  string
		make bool
	}{
		{"missing", "o", false},
		{"missing with its parent", "a/o", false},
		{"empty", "o", true},
	} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, replace %v", tc.name, replace), func(t *testing.T) {
				t.Parallel()
				dir := filepath.Join(t.TempDir(), tc.dir)
				if tc.make {
					if err := os.Mkdir(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				out := output("new", 1, 3)
				write(t, dir, out, replace)
				wantTree(t, dir, files(out))
				wantOnly(t, filepath.Dir(dir), "o")
				if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
					t.Errorf("mode of the directory: %v, %v", info.Mode(), err)
				}
			})
		}
	}
}

func TestWriteNewPlanFailureLeavesNothing(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dir := filepath.Join(parent, "o")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lock(t, parent)
	out := output("new", 1)
	target, err := Check(dir, out, false)
	if err != nil {
		t.Fatal(err)
	}
	var we *WriteError
	if err := target.Write(); !errors.As(err, &we) || we.Kept != "" || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Write: %#v", err)
	}
	wantOnly(t, parent, "o")
	wantOnly(t, dir)
}

// The earlier plan's files go, also those the new plan does not have, and
// files it did not generate stay, also one named like a generated prompt.
func TestReplaceLeavesForeignFiles(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "o")
	write(t, dir, output("first", 1, 3), false)
	foreign := map[string]string{
		"runners/r.yaml":     "mine\n",
		"prompts/review.md":  "mine\n",
		"prompts/group-7.md": "mine\n",
	}
	for name, text := range foreign {
		put(t, dir, name, text)
	}
	out := output("second", 3, 4)
	write(t, dir, out, true)
	want := files(out)
	maps.Copy(want, foreign)
	wantTree(t, dir, want)
	wantOnly(t, dir, "prompts", "runners", "workflow.yaml")
}

// A prompt of the earlier plan that somebody removed is no obstacle.
func TestReplaceWithAPromptMissing(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "o")
	write(t, dir, output("first", 1, 3), false)
	if err := os.RemoveAll(filepath.Join(dir, plan.PromptDir)); err != nil {
		t.Fatal(err)
	}
	out := output("second", 1, 3)
	write(t, dir, out, true)
	wantTree(t, dir, files(out))
}

// A failure in the middle of a replacement puts the earlier plan back.
func TestReplaceFailureIsUndone(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, dir string, first *plan.Output, err error) {
		t.Helper()
		var we *WriteError
		if !errors.As(err, &we) || we.Kept != "" {
			t.Fatalf("Write: %#v", err)
		}
		wantTree(t, dir, files(first))
		wantOnly(t, dir, "prompts", "workflow.yaml")
	}
	t.Run("moving the old files", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "o")
		first, second := output("first", 1, 3), output("second", 3)
		write(t, dir, first, false)
		target, err := Check(dir, second, true)
		if err != nil {
			t.Fatal(err)
		}
		// workflow.yaml is moved aside first, then the first prompt
		// cannot be.
		unlock := lock(t, filepath.Join(dir, plan.PromptDir))
		err = target.Write()
		unlock()
		check(t, dir, first, err)
	})
	t.Run("placing the new files", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "o")
		first, second := output("first", 1, 3), output("second", 3)
		// Its directory is staged but does not exist in dir, so every
		// file before this one is in place when the move fails.
		second.Prompts = append(second.Prompts, plan.File{Name: "prompts/sub/x.md", Data: []byte("x\n")})
		write(t, dir, first, false)
		target, err := Check(dir, second, true)
		if err != nil {
			t.Fatal(err)
		}
		check(t, dir, first, target.Write())
	})
}

// Write writes the plan that was checked: a file added to the output
// afterwards, which Check never saw, does not reach the directory.
func TestWriteWritesTheCheckedPlan(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "o")
	write(t, dir, output("first", 1), false)
	own := filepath.Join(dir, "prompts", "own.md")
	if err := os.WriteFile(own, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := output("second", 3)
	target, err := Check(dir, out, true)
	if err != nil {
		t.Fatal(err)
	}
	out.Prompts = append(out.Prompts, plan.File{Name: "prompts/own.md", Data: []byte("overwritten\n")})
	if err := target.Write(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(own); err != nil || string(b) != "mine\n" {
		t.Errorf("the operator's file is %q, %v", b, err)
	}
}

// When the undo fails too, the error names the directory that holds the
// earlier plan's files, and they are there.
func TestReplaceUndoFailureKeepsTheOldFiles(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "o")
	first, second := output("first", 1, 3), output("second", 3)
	second.Prompts = append(second.Prompts, plan.File{Name: "prompts/sub/x.md", Data: []byte("x\n")})
	write(t, dir, first, false)
	target, err := Check(dir, second, true)
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := os.MkdirTemp(dir, ".gogol-plan-*")
	if err != nil {
		t.Fatal(err)
	}
	// The two halves of Write, with the prompts directory locked between
	// them: apply could move files there, undo cannot.
	r := &replacement{dir: dir, tmp: tmp}
	cause := r.apply(target.old, target.files)
	if cause == nil {
		t.Fatal("apply did not fail; the test proves nothing")
	}
	lock(t, filepath.Join(dir, plan.PromptDir))
	we := r.undo(cause)
	if we.Kept != filepath.Join(tmp, "old") {
		t.Fatalf("Kept = %q, want the old files' directory in %s", we.Kept, tmp)
	}
	if !strings.HasPrefix(we.Error(), cause.Error()+" (and undoing it: ") {
		t.Errorf("error %q does not name the cause %q and the failed undo", we, cause)
	}
	// The workflow could be put back; the prompts are kept.
	wantTree(t, we.Kept, map[string]string{"prompts/group-1.md": "first 1\n", "prompts/group-3.md": "first 3\n"})
	if data, err := os.ReadFile(filepath.Join(dir, plan.WorkflowFile)); err != nil || string(data) != string(first.Workflow) {
		t.Errorf("workflow.yaml is not the earlier plan's: %q, %v", data, err)
	}
}

// What Check refuses, with the directory unchanged.
func TestCheckRefuses(t *testing.T) {
	t.Parallel()
	link := func(t *testing.T, target, name string) {
		t.Helper()
		if err := os.RemoveAll(name); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		replace bool
		// setup changes o, which holds a plan with groups 1 and 3;
		// elsewhere is an empty directory outside it.
		setup  func(t *testing.T, o, elsewhere string)
		reason Reason
		want   string
	}{
		{"not empty", false, func(*testing.T, string, string) {}, NotEmpty, "o is not empty"},
		{"no workflow", true, func(t *testing.T, o, _ string) {
			os.Remove(filepath.Join(o, plan.WorkflowFile))
		}, NoEarlierPlan, "o is not empty and holds no workflow.yaml generated by gogol plan"},
		{"a hand-written workflow", true, func(t *testing.T, o, _ string) {
			put(t, o, plan.WorkflowFile, "version: v1\n")
		}, NotGenerated, `o/workflow.yaml was not generated by gogol plan (it does not start with "# Generated by gogol plan")`},
		{"a linked workflow", true, func(t *testing.T, o, elsewhere string) {
			put(t, elsewhere, "w", string(output("x", 1).Workflow))
			link(t, filepath.Join(elsewhere, "w"), filepath.Join(o, plan.WorkflowFile))
		}, NotGenerated, "o/workflow.yaml is not a regular file"},
		{"an unreadable workflow", true, func(t *testing.T, o, _ string) {
			put(t, o, plan.WorkflowFile, plan.HeaderPrefix+"\ntasks: [\n")
		}, 0, "o/workflow.yaml cannot be read as the workflow of an earlier plan: "},
		{"a linked prompts directory", true, func(t *testing.T, o, elsewhere string) {
			put(t, elsewhere, "group-1.md", "not yours\n")
			link(t, elsewhere, filepath.Join(o, plan.PromptDir))
		}, 0, "o/prompts is not a directory (a symbolic link is not followed); the plan writes its prompts there"},
		{"a linked prompt", true, func(t *testing.T, o, elsewhere string) {
			put(t, elsewhere, "p", "not yours\n")
			link(t, filepath.Join(elsewhere, "p"), filepath.Join(o, plan.PromptName(1)))
		}, 0, "o/prompts/group-1.md is not a regular file (a symbolic link is not followed); move it away"},
		{"a new prompt's name is taken", true, func(t *testing.T, o, _ string) {
			put(t, o, plan.PromptName(7), "mine\n")
		}, 0, "o/prompts/group-7.md exists and the earlier plan did not generate it; move it away"},
		{"a linked directory", true, func(t *testing.T, o, elsewhere string) {
			link(t, elsewhere, o)
		}, 0, "o is a symbolic link; name the directory itself"},
		{"a file", true, func(t *testing.T, o, _ string) {
			os.RemoveAll(o)
			put(t, filepath.Dir(o), "o", "mine\n")
		}, 0, "o is not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			o := filepath.Join(root, "o")
			write(t, o, output("first", 1, 3), false)
			tc.setup(t, o, t.TempDir())
			target, err := Check(o, output("second", 3, 7), tc.replace)
			if err == nil {
				t.Fatalf("not refused: %+v", target)
			}
			if !strings.HasPrefix(err.Error(), root+"/"+tc.want) {
				t.Errorf("error %q, want %q", err, root+"/"+tc.want)
			}
			var reason Reason
			var r *Refusal
			if errors.As(err, &r) {
				reason = r.Reason
			}
			if reason != tc.reason {
				t.Errorf("reason %d, want %d", reason, tc.reason)
			}
		})
	}
}
