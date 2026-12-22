package runner

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func builtin(t testing.TB, name string) *Spec {
	t.Helper()
	res, err := New("", "").Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	return res.Spec
}

func TestBuiltinsDoNotBypassPermissions(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex", "qwen"} {
		s := builtin(t, name)
		all := append(append([]string{}, s.Command...), s.PermissionModes...)
		for _, f := range s.Options {
			all = append(all, f...)
		}
		for _, a := range all {
			if strings.Contains(a, "dangerously") || a == "--yolo" || a == "danger-full-access" ||
				a == "bypassPermissions" || a == "auto" || a == "manual" || a == "-y" || a == "yolo" {
				t.Errorf("%s: argv or permission modes contain %q", name, a)
			}
		}
	}
	// The prompt never appears in a built-in runner's argv.
	for _, name := range []string{"agy", "claude", "codex", "qwen"} {
		if s := builtin(t, name); s.PromptVia != PromptStdin && s.PromptVia != PromptStdinJSON {
			t.Errorf("%s: prompt_via = %s, want stdin", name, s.PromptVia)
		}
	}
}

func TestClaudeRequiresTools(t *testing.T) {
	if s := builtin(t, "claude"); !reflect.DeepEqual(s.Requires, []string{CapTools}) {
		t.Fatalf("requires = %q", s.Requires)
	}
}

func TestClaudeGolden(t *testing.T) {
	s := builtin(t, "claude")
	argv, ignored := BuildArgv(s, Values{Prompt: "do it", Tools: "Read,Edit,Bash(go test:*),Bash(go vet:*)"})
	want := []string{"claude", "-p", "--restricted", "--strict-mcp-config", "--output-format", "stream-json", "--verbose",
		"--tools", "Read,Edit,Bash", "--allowedTools", "Read,Edit,Bash(go test:*),Bash(go vet:*)"}
	if !reflect.DeepEqual(argv, want) || ignored != nil {
		t.Fatalf("argv = %q ignored = %q", argv, ignored)
	}
	argv, _ = BuildArgv(s, Values{Prompt: "do it", PermissionMode: "dontAsk", Tools: "Read", Budget: "0.5",
		Model: "opus", Effort: "high", Session: "s1"})
	want = []string{"claude", "-p", "--restricted", "--strict-mcp-config", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "dontAsk", "--tools", "Read", "--allowedTools", "Read", "--max-budget-usd", "0.5", "--model", "opus", "--effort", "high", "--resume", "s1"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	if s.Output.Format != FormatJSONL {
		t.Fatalf("output.format = %s", s.Output.Format)
	}
}

const recordedSession = "fde7a1db-2b00-4b01-b70c-72b8c01411b9"

// The real streams of claude 2.1.341 (testdata/README.md).
func TestClaudeRecordedStreams(t *testing.T) {
	s := builtin(t, "claude")
	r, err := ParseResponse(s.Output, fixture(t, "claude-stream-success.jsonl"))
	if err != nil || r.Text != "ok" || r.Session != recordedSession || r.Cost == nil || *r.Cost != 0.0005653 ||
		r.Error != "" || r.Class != "" || len(r.Denials) != 0 || r.SkippedLines != 0 {
		t.Fatalf("success: r=%+v err=%v", r, err)
	}
	// Resumed: the cost is the session's total, and a system event follows
	// the result.
	r, err = ParseResponse(s.Output, fixture(t, "claude-stream-resume.jsonl"))
	if err != nil || r.Text != "hi" || r.Session != recordedSession || r.Cost == nil || *r.Cost != 0.00125354 || r.Error != "" {
		t.Fatalf("resume: r=%+v err=%v", r, err)
	}
}

// Synthetic streams (testdata/README.md).
func TestClaudeSyntheticStreams(t *testing.T) {
	s := builtin(t, "claude")
	// An event after the result, with another session id, changes nothing.
	r, err := ParseResponse(s.Output, fixture(t, "claude-stream-after-result.jsonl"))
	if err != nil || r.Text != "ok" || r.Session != recordedSession {
		t.Fatalf("after result: r=%+v err=%v", r, err)
	}
	// Cut before its result: unusable, whatever the assistant said.
	r, err = ParseResponse(s.Output, fixture(t, "claude-stream-cut.jsonl"))
	if err == nil || err.Error() != "the stream ended without a type=result line" || r.Class != "" || r.Text != "" || r.Session != "" {
		t.Fatalf("cut: r=%+v err=%v", r, err)
	}
	// The 2.1.289 auth failure shape: an error, no typed class (unknown).
	r, err = ParseResponse(s.Output, fixture(t, "claude-stream-auth-error.jsonl"))
	if err != nil || !strings.Contains(r.Error, "Failed to authenticate") || r.Class != "" {
		t.Fatalf("auth: r=%+v err=%v", r, err)
	}
	r, err = ParseResponse(s.Output, fixture(t, "claude-stream-budget.jsonl"))
	if err != nil || r.Class != "budget" || r.Cost == nil || *r.Cost != 0.0512 {
		t.Fatalf("budget: r=%+v err=%v", r, err)
	}
	// A rejected rate-limit event and a 429 result: the class comes from the
	// result's api_error_status, not from the assistant's words.
	r, err = ParseResponse(s.Output, fixture(t, "claude-stream-rejected.jsonl"))
	if err != nil || r.Class != "rate_limited" || r.ClassReason != "api_error_status=429" {
		t.Fatalf("rejected: r=%+v err=%v", r, err)
	}
}

// The reset time of a 429 comes from the stream's rejected rate_limit_event:
// an event that is not the result line.
func TestClaudeRateLimitReset(t *testing.T) {
	s := builtin(t, "claude")
	end := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		fixture string
		class   string
		reset   string // RFC 3339, "" for none
	}{
		{"claude-stream-rejected.jsonl", "rate_limited", "2026-12-13T22:00:00Z"},
		// Only an allowed_warning event: no reset, retried like transient.
		{"claude-stream-limited-no-event.jsonl", "rate_limited", ""},
		// The real success stream carries an allowed_warning event with a
		// resetsAt: neither a class nor a reset.
		{"claude-stream-success.jsonl", "", ""},
	} {
		data := fixture(t, c.fixture)
		whole, err := ParseResponse(s.Output, data)
		if err != nil {
			t.Fatalf("%s: %v", c.fixture, err)
		}
		// The same reply fed one byte at a time.
		sr := NewStreamReader(s.Output, 0)
		for i := range data {
			_, _ = sr.Write(data[i : i+1])
		}
		bytewise, err := sr.Response()
		if err != nil {
			t.Fatalf("%s bytewise: %v", c.fixture, err)
		}
		for _, r := range []Response{whole, bytewise} {
			at, note := r.ResetTime(end)
			got := ""
			if at != nil {
				got = at.Format(time.RFC3339)
			}
			if r.Class != c.class || got != c.reset || note != "" {
				t.Errorf("%s: class %q reset %q note %q, want %q %q", c.fixture, r.Class, got, note, c.class, c.reset)
			}
		}
	}
}

// A project runner shadowing claude with the json output of earlier gogol
// releases stays valid and reads one object after exit.
const jsonClaudeRunner = `name: claude
command: [claude, -p, --restricted, --strict-mcp-config, --output-format, json, "{@tools}"]
prompt_via: stdin
requires: [tools]
output:
  format: json
  text: result
  session: session_id
  cost: total_cost_usd
  cost_scope: session
  error: is_error
  classes:
    - {path: subtype, equals: error_max_budget_usd, class: budget}
    - {path: api_error_status, equals: "429", class: transient}
options:
  tools: [--tools, "{tool_names}", --allowedTools, "{tools}"]
`

func TestClaudeJSONRunnerStillValid(t *testing.T) {
	s, err := Decode(strings.NewReader(jsonClaudeRunner))
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseResponse(s.Output, fixture(t, "claude-success.json"))
	if err != nil || r.Text != "ok" || r.Error != "" || r.Cost == nil || *r.Cost != 0.0123 ||
		r.Session != "0b4f3c1e-1111-4222-8333-944455556666" {
		t.Fatalf("success: r=%+v err=%v", r, err)
	}
	// A real reply recorded while the CLI's login had expired.
	r, err = ParseResponse(s.Output, fixture(t, "claude-error.json"))
	if err != nil || !strings.Contains(r.Error, "Failed to authenticate") {
		t.Fatalf("error: r=%+v err=%v", r, err)
	}
	// Its api_error_status is null: no typed signal, so no class (unknown).
	if r.Class != "" {
		t.Fatalf("auth failure classified as %q", r.Class)
	}
}

func TestClaudeClasses(t *testing.T) {
	s := builtin(t, "claude")
	for body, want := range map[string]string{
		`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":""}`:            "budget",
		`{"type":"result","subtype":"error_max_turns","is_error":false,"result":"stopped"}`:         "unmet",
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"x"}`: "rate_limited",
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":529,"result":"x"}`: "transient",
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":503,"result":"x"}`: "transient",
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"x"}`: "fatal",
		`{"type":"result","subtype":"success","is_error":true,"api_error_status":418,"result":"x"}`: "",
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`:                    "",
	} {
		r, err := ParseResponse(s.Output, []byte(body))
		if err != nil || r.Class != want {
			t.Errorf("%s: class = %q (err %v), want %q", body, r.Class, err, want)
		}
	}
	// Class values in other events are never read.
	r, err := ParseResponse(s.Output, []byte(`{"type":"system","subtype":"error_max_budget_usd","api_error_status":429}`+"\n"+
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}`+"\n"))
	if err != nil || r.Class != "" || r.Text != "done" {
		t.Errorf("class from another event: r=%+v err=%v", r, err)
	}
}

func TestCodexRequiresPermissionMode(t *testing.T) {
	if s := builtin(t, "codex"); !reflect.DeepEqual(s.Requires, []string{CapPermissionMode}) {
		t.Fatalf("requires = %q", s.Requires)
	}
}

func TestCodexGolden(t *testing.T) {
	s := builtin(t, "codex")
	argv, ignored := BuildArgv(s, Values{Prompt: "do it", Effort: "high", PermissionMode: "read-only"})
	want := []string{"codex", "exec", "--sandbox", "read-only", "--json", "--ignore-user-config", "-"}
	if !reflect.DeepEqual(argv, want) || !reflect.DeepEqual(ignored, []string{"effort"}) {
		t.Fatalf("argv = %q ignored = %q", argv, ignored)
	}
	argv, _ = BuildArgv(s, Values{Prompt: "do it", Model: "gpt-5", PermissionMode: "workspace-write", Session: "th-9"})
	// codex exec resume has no --sandbox: the sandbox goes before resume
	// (seen with codex-cli 0.175.0).
	want = []string{"codex", "exec", "--sandbox", "workspace-write", "--json", "resume", "th-9", "--model", "gpt-5", "--ignore-user-config", "-"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}

	// A real transcript (codex-cli 0.175.0): two agent messages, the reply
	// is the last.
	r, err := ParseResponse(s.Output, fixture(t, "codex-events.jsonl"))
	if err != nil || !strings.HasPrefix(r.Text, "CODEWORD: fern-orbit-kettle") || r.Session != "01a262b4-7899-7e32-926e-6f4c3fcb60a2" || r.Cost != nil {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

// Reasoning items also carry item.text; the reply is the last agent message.
func TestCodexReplyIsAgentMessage(t *testing.T) {
	s := builtin(t, "codex")
	body := `{"type":"thread.started","thread_id":"th-2"}
{"type":"item.completed","item":{"type":"agent_message","text":"the answer"}}
{"type":"item.completed","item":{"type":"reasoning","text":"thinking about it"}}
{"type":"turn.completed"}
`
	r, err := ParseResponse(s.Output, []byte(body))
	if err != nil || r.Text != "the answer" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

// Codex confines itself and cannot run inside another sandbox; Claude Code
// is wrapped and needs its configuration paths.
func TestBuiltinSandboxFields(t *testing.T) {
	if s := builtin(t, "codex"); !s.OwnSandbox || len(s.SandboxWrite) != 0 {
		t.Errorf("codex: own_sandbox=%v sandbox_write=%v", s.OwnSandbox, s.SandboxWrite)
	}
	s := builtin(t, "claude")
	if s.OwnSandbox || !reflect.DeepEqual(s.SandboxWrite, []string{"~/.claude", "~/.claude.json"}) {
		t.Errorf("claude: own_sandbox=%v sandbox_write=%v", s.OwnSandbox, s.SandboxWrite)
	}
}
