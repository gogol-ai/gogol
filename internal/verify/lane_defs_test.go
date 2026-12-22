package verify

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

func parseLanes(t *testing.T, y string) *workflow.Workflow {
	t.Helper()
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: t\nexecution: {worktree: true}\ntasks:\n" + y))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Lane fields are trusted definitions.
func TestCompareDefinitionsLaneFields(t *testing.T) {
	t.Parallel()
	const base = `
  - {id: group-1, executor: agent, runner: claude, prompt: p.md, allowed_tools: [Read], writes: ["a/**"], isolation: worktree,
     checks: [{name: tests, command: "true"}, {name: scope, command: "true", lane_only: true}]}
`
	trusted := parseLanes(t, base)
	if d := CompareDefinitions(trusted, parseLanes(t, base), ""); len(d) != 0 {
		t.Fatalf("identical: %s", kinds(d))
	}
	for _, c := range []struct{ name, from, to, want string }{
		{"lane_only added in the snapshot", `{name: tests, command: "true"}`, `{name: tests, command: "true", lane_only: true}`, "group-1|definition check tests lane_only|yes|no"},
		{"lane_only removed from the snapshot", `, lane_only: true}`, `}`, "group-1|definition check scope lane_only|no|yes"},
	} {
		d := CompareDefinitions(trusted, parseLanes(t, strings.Replace(base, c.from, c.to, 1)), "")
		if len(d) != 1 || kinds(d) != c.want || d[0].Contrib != Mismatch || d[0].Count != CountDefinition {
			t.Errorf("%s: %s", c.name, kinds(d))
		}
	}
	// Isolation removed from the snapshot (with its lane-only check, which
	// a task without isolation may not have).
	const plain = `
  - {id: group-1, executor: agent, runner: claude, prompt: p.md, allowed_tools: [Read], writes: ["a/**"], isolation: worktree,
     checks: [{name: tests, command: "true"}]}
`
	d := CompareDefinitions(parseLanes(t, plain), parseLanes(t, strings.Replace(plain, ", isolation: worktree", "", 1)), "")
	if len(d) != 1 || kinds(d) != "group-1|definition isolation|none|worktree" || d[0].Contrib != Mismatch {
		t.Errorf("isolation removed: %s", kinds(d))
	}
}
