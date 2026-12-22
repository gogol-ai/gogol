//go:build unix

package cli_test

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

type jsonRunList struct {
	SchemaVersion int `json:"schema_version"`
	Runs          []struct {
		RunID    string `json:"run_id"`
		Workflow string `json:"workflow"`
		Status   string `json:"status"`
		Landed   string `json:"landed"`
		Waiting  int    `json:"waiting"`
	} `json:"runs"`
}

func listJSON(t *testing.T, dir string, args ...string) jsonRunList {
	t.Helper()
	out, errOut, code := gogol(t, dir, append([]string{"list", "--json"}, args...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("list --json %v: %d\n%s\n%s", args, code, out, errOut)
	}
	var l jsonRunList
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatalf("not one JSON object: %v\n%s", err, out)
	}
	if l.SchemaVersion != 1 || l.Runs == nil {
		t.Fatalf("schema %d, runs %v:\n%s", l.SchemaVersion, l.Runs, out)
	}
	return l
}

func TestListJSON(t *testing.T) {
	t.Parallel()
	t.Run("no runs", func(t *testing.T) {
		dir := t.TempDir()
		if l := listJSON(t, dir, "--state-dir", filepath.Join(dir, "state")); len(l.Runs) != 0 {
			t.Fatalf("%+v", l)
		}
	})

	dir, wf, state := landProject(t, true)
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	landed := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "land", landed, "--state-dir", state); code != 0 {
		t.Fatalf("land: %d\n%s\n%s", code, out, errOut)
	}
	adir, awf := agentProject(t)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ = gogol(t, adir, "run", awf, "--state-dir", state)
	waiting := landRunID(t, out)
	setenv(t, "FAKE_REPLY", "")
	bad := writeWF(t, dir, "version: v1\nname: bad\ntasks:\n  - {id: a, executor: shell, command: \"false\"}\n")
	out, _, _ = gogol(t, dir, "run", bad, "--state-dir", state)
	failed := landRunID(t, out)

	all := listJSON(t, dir, "--state-dir", state)
	if len(all.Runs) != 3 || all.Runs[0].RunID != failed || all.Runs[2].RunID != landed {
		t.Fatalf("not newest first: %+v", all.Runs)
	}
	byID := map[string]int{}
	for i, r := range all.Runs {
		byID[r.RunID] = i
	}
	if r := all.Runs[byID[landed]]; r.Status != "succeeded" || r.Landed != "ff" {
		t.Errorf("landed run: %+v", r)
	}
	if r := all.Runs[byID[waiting]]; r.Status != "needs_human" || r.Waiting != 1 || r.Workflow != "agents" {
		t.Errorf("waiting run: %+v", r)
	}
	if r := all.Runs[byID[failed]]; r.Status != "failed" || r.Waiting != 0 {
		t.Errorf("failed run: %+v", r)
	}
	if l := listJSON(t, dir, "--status", "failed", "--state-dir", state); len(l.Runs) != 1 || l.Runs[0].RunID != failed {
		t.Errorf("filter failed: %+v", l.Runs)
	}
	if l := listJSON(t, dir, "--status", "landed", "--state-dir", state); len(l.Runs) != 1 || l.Runs[0].RunID != landed {
		t.Errorf("filter landed: %+v", l.Runs)
	}
	out, errOut, code = gogol(t, dir, "list", "--json", "--status", "done", "--state-dir", state)
	if code != 2 || out != "" || errOut == "" {
		t.Errorf("unknown status: %d %q %q", code, out, errOut)
	}
}
