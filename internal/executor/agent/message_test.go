//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// agyRunner is a runner of the agy program at path that passes its
// profile's checks, reading a stream of agy's shape.
func agyRunner(path string) string {
	return `name: fake
prompt_via: stdin_json
prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
command: [` + path + `, --no-server, --output-format, stream-json, --input-format, stream-json, -p, "", "{@permission_mode}"]
options:
  permission_mode: [--mode, "{permission_mode}"]
permission_modes: [plan, accept-edits]
requires: [permission_mode]
output:
  format: jsonl
  text: {path: response, where: {event: result}}
`
}

func TestPromptAsJSONMessage(t *testing.T) {
	// The program keeps what it read on stdin until end-of-file.
	agent := fakeAgent(t, `cat > "$PWD/got-stdin"; echo done`)
	y := `name: fake
prompt_via: stdin_json
prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
custom_program: true
command: [` + agent + `, -p, ""]
output: {format: text}
`
	prompt := "Fix \"the\" bug\nthen run `go test`\n"
	o := execute(t, context.Background(), y, prompt, nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", o.res)
	}
	got, err := os.ReadFile(filepath.Join(o.req.WorkDir, "got-stdin"))
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Event   string
		Message struct{ Role, Content string }
	}
	if len(got) == 0 || got[len(got)-1] != '\n' || json.Unmarshal(got, &msg) != nil {
		t.Fatalf("stdin = %q, want one JSON line", got)
	}
	if msg.Event != "user" || msg.Message.Role != "user" || msg.Message.Content != prompt {
		t.Fatalf("message = %+v", msg)
	}
}

func TestAgyCommandPromptNotStarted(t *testing.T) {
	agy := nativeAgy(t, "touch \"$PWD/ran\"\ncat >/dev/null; echo '{\"event\":\"result\",\"status\":\"SUCCESS\",\"response\":\"ok\"}'\n")
	y := agyRunner(agy)
	plan := map[string]string{workflow.ConfigPermissionMode: "plan"}
	for _, prompt := range []string{"/config", "   /config", "\n/config", " \n\t/plan"} {
		o := execute(t, context.Background(), y, prompt, plan, nil)
		if o.res.Outcome != executor.OutcomeFailed || o.res.ErrorClass != executor.ClassFatal || !o.res.NotStarted ||
			!strings.Contains(o.res.Error, "own commands") {
			t.Fatalf("%q: res = %+v", prompt, o.res)
		}
		if _, err := os.Stat(filepath.Join(o.req.WorkDir, "ran")); err == nil {
			t.Fatalf("%q: the program ran", prompt)
		}
	}
	// The notes collected before the refusal are kept: here a follow-up
	// iteration with no session to continue.
	follow := map[string]string{workflow.ConfigPermissionMode: "plan", runner.ConfigFollowupPrompt: "fix it"}
	o := executeReq(t, context.Background(), y, "/config", follow, nil, func(r *executor.Request) { r.Iteration = 2 })
	notes, _ := os.ReadFile(filepath.Join(o.req.ArtifactDir, "notes.txt"))
	if !o.res.NotStarted || !strings.Contains(o.res.Error, "the attempt was not started") ||
		len(o.res.Artifacts) == 0 || !strings.Contains(string(notes), "no session to continue") {
		t.Fatalf("notes = %q, res = %+v", notes, o.res)
	}
	o = execute(t, context.Background(), y, "Task: show /config", plan, nil)
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("slash inside the text: res = %+v", o.res)
	}
}
