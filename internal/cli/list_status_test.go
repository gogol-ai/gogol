//go:build unix

package cli_test

import (
	"strings"
	"testing"
)

func TestListStatusFilter(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, true)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	landed := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "land", landed, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	out, _, _ = gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	unlanded := landRunID(t, out)
	ok := writeWF(t, dir, "version: v1\nname: ok\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "run", ok, "--state-dir", state)
	succeeded := landRunID(t, out)
	bad := writeWF(t, dir, "version: v1\nname: bad\ntasks:\n  - {id: a, executor: shell, command: \"false\"}\n")
	out, _, _ = gogol(t, dir, "run", bad, "--state-dir", state)
	failed := landRunID(t, out)

	all := []string{landed, unlanded, succeeded, failed}
	// check runs list --status and expects exactly the wanted runs among all.
	check := func(t *testing.T, args []string, want ...string) {
		t.Helper()
		list, errOut, code := gogol(t, dir, append([]string{"list"}, append(args, "--state-dir", state)...)...)
		if code != 0 {
			t.Fatalf("list %v: %d\n%s\n%s", args, code, list, errOut)
		}
		for _, id := range all {
			has := strings.Contains(list, id)
			wanted := false
			for _, w := range want {
				wanted = wanted || w == id
			}
			if has != wanted {
				t.Errorf("list %v: run %s present=%v, want %v:\n%s", args, id, has, wanted, list)
			}
		}
		if !strings.HasPrefix(list, "RUN") && !strings.Contains(strings.SplitN(list, "\n", 2)[0], "STATUS") {
			t.Errorf("list %v: no header line:\n%s", args, list)
		}
	}

	t.Run("succeeded", func(t *testing.T) {
		list, _, code := gogol(t, dir, "list", "--status", "succeeded", "--state-dir", state)
		if code != 0 || !strings.Contains(list, succeeded) || strings.Contains(list, failed) {
			t.Errorf("%d\n%s", code, list)
		}
		if strings.Contains(list, "failed") {
			t.Errorf("a failed row in:\n%s", list)
		}
	})
	t.Run("failed", func(t *testing.T) {
		check(t, []string{"--status", "failed"}, failed)
	})
	t.Run("landed", func(t *testing.T) {
		check(t, []string{"--status", "landed"}, landed)
	})
	t.Run("unknown value", func(t *testing.T) {
		out, errOut, code := gogol(t, dir, "list", "--status", "bogus", "--state-dir", state)
		if code != 2 || out != "" || !strings.Contains(errOut, "bogus") {
			t.Fatalf("%d\nstdout: %q\nstderr: %s", code, out, errOut)
		}
		for _, s := range []string{"running", "succeeded", "failed", "cancelled", "interrupted", "needs_human", "landed"} {
			if !strings.Contains(errOut, s) {
				t.Errorf("stderr does not list %q:\n%s", s, errOut)
			}
		}
	})
	t.Run("nobody has it", func(t *testing.T) {
		out, errOut, code := gogol(t, dir, "list", "--status", "cancelled", "--state-dir", state)
		if code != 0 || out != "no runs with status cancelled\n" || errOut != "" {
			t.Errorf("%d\nstdout: %q\nstderr: %q", code, out, errOut)
		}
	})
	t.Run("no flag", func(t *testing.T) {
		check(t, nil, all...)
	})
}
