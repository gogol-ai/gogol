package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var jsonOut = Output{Format: FormatJSON, Text: &Field{Path: "result"}, Session: &Field{Path: "session_id"},
	Cost: &Field{Path: "total_cost_usd"}, Error: &Field{Path: "is_error"}}

var jsonlOut = Output{Format: FormatJSONL,
	Text:    &Field{Path: "item.text", Where: map[string]string{"type": "item.completed"}},
	Session: &Field{Path: "thread_id", Where: map[string]string{"type": "thread.started"}},
	Error:   &Field{Path: "error.message", Where: map[string]string{"type": "turn.failed"}}}

func TestJSONObject(t *testing.T) {
	r, err := ParseResponse(jsonOut, []byte(`{"result":"done","session_id":"s1","total_cost_usd":0.42,"is_error":false}`))
	if err != nil || r.Text != "done" || r.Session != "s1" || r.Cost == nil || *r.Cost != 0.42 || r.Error != "" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestJSONNestedPath(t *testing.T) {
	o := Output{Format: FormatJSON, Text: &Field{Path: "a.b.c"}}
	r, err := ParseResponse(o, []byte(`{"a":{"b":{"c":"deep"}}}`))
	if err != nil || r.Text != "deep" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestJSONErrorFlagWithText(t *testing.T) {
	r, err := ParseResponse(jsonOut, []byte(`{"result":"API overloaded","is_error":true}`))
	if err != nil || !strings.Contains(r.Error, "API overloaded") {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestCostNotANumberIsUnreported(t *testing.T) {
	r, err := ParseResponse(jsonOut, []byte(`{"result":"x","total_cost_usd":"0.4"}`))
	if err != nil || r.Cost != nil {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

// A negative cost would lower what the run has spent: it is not taken,
// and the attempt's notes say why. A large one is taken as reported (the
// budget saturates it).
func TestCostNegativeIsUnreported(t *testing.T) {
	r, err := ParseResponse(jsonOut, []byte(`{"result":"x","total_cost_usd":-3}`))
	if err != nil || r.Cost != nil || !strings.Contains(r.CostNote, "negative") {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	r, err = ParseResponse(jsonOut, []byte(`{"result":"x","total_cost_usd":1e20}`))
	if err != nil || r.Cost == nil || *r.Cost != 1e20 || r.CostNote != "" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestUnusableJSON(t *testing.T) {
	for name, body := range map[string]string{
		"invalid":   `not json`,
		"truncated": `{"result":"half a rep`,
		"array":     `[1,2]`,
		"no text":   `{"session_id":"s"}`,
		"trailing":  `{"result":"a"} {"result":"b"}`,
	} {
		if _, err := ParseResponse(jsonOut, []byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestJSONLinesLastMatchingLine(t *testing.T) {
	r, err := ParseResponse(jsonlOut, fixture(t, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Text != "final answer" || r.Session != "th-1" || r.Error != "" || r.SkippedLines != 1 || r.Cost != nil {
		t.Fatalf("r = %+v", r)
	}
}

func TestJSONLinesFailure(t *testing.T) {
	body := `{"type":"thread.started","thread_id":"th-2"}
{"type":"turn.failed","error":{"message":"usage limit reached"}}
`
	r, err := ParseResponse(jsonlOut, []byte(body))
	if err != nil || r.Error != "usage limit reached" || r.Session != "th-2" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestJSONLinesWithoutAnyJSON(t *testing.T) {
	if _, err := ParseResponse(jsonlOut, []byte("warning: hi\n")); err == nil {
		t.Fatal("accepted")
	}
}

func TestTextFormat(t *testing.T) {
	r, err := ParseResponse(Output{Format: FormatText}, []byte("plain\nreply\n"))
	if err != nil || r.Text != "plain\nreply\n" || r.Cost != nil || r.Session != "" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
}

func TestClassRules(t *testing.T) {
	o := Output{Format: FormatJSONL, Text: &Field{Path: "text"}, Classes: []ClassRule{
		{Path: "code", Where: map[string]string{"type": "fail"}, Equals: "rate_limited", Class: "transient"},
		{Path: "code", Equals: "rate_limited", Class: "fatal"}, // shadowed by the first rule
		{Path: "retryable", Equals: "false", Class: "fatal"},
	}}
	r, err := ParseResponse(o, []byte(`{"type":"start"}`+"\n"+`{"type":"fail","code":"rate_limited"}`+"\n"))
	if err != nil || r.Class != "transient" || r.ClassReason != "code=rate_limited" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	r, _ = ParseResponse(o, []byte(`{"type":"x","retryable":false,"text":"t"}`))
	if r.Class != "fatal" {
		t.Fatalf("bool value: r=%+v", r)
	}
	r, _ = ParseResponse(o, []byte(`{"type":"x","code":{"n":1},"text":"t"}`))
	if r.Class != "" {
		t.Fatalf("composite value matched: r=%+v", r)
	}
}

func TestDenials(t *testing.T) {
	o := Output{Format: FormatJSON, Text: &Field{Path: "result"},
		Denials: &DenialsField{Path: "permission_denials", Name: "tool_name", Detail: []string{"tool_input.command", "tool_input.file_path"}}}
	r, err := ParseResponse(o, []byte(`{"result":"x","permission_denials":[
		{"tool_name":"Bash","tool_input":{"command":"rm -rf\n  /tmp/x"}},
		{"tool_name":"Edit","tool_input":{"file_path":"a.go"}},
		{"tool_name":"Glob","tool_input":{}},
		"plain text",
		{"other":1}]}`))
	want := []string{"Bash: rm -rf /tmp/x", "Edit: a.go", "Glob", "plain text", `{"other":1}`}
	if err != nil || strings.Join(r.Denials, "|") != strings.Join(want, "|") {
		t.Fatalf("denials = %q, err %v", r.Denials, err)
	}
	// Capped, the last entry counting the rest.
	many := `{"result":"x","permission_denials":[` + strings.TrimSuffix(strings.Repeat(`"d",`, MaxDenials+5), ",") + `]}`
	r, _ = ParseResponse(o, []byte(many))
	if len(r.Denials) != MaxDenials || r.Denials[MaxDenials-1] != "... and 6 more" {
		t.Fatalf("capped denials = %q", r.Denials)
	}
	// Missing or not a list: none.
	for _, reply := range []string{`{"result":"x"}`, `{"result":"x","permission_denials":"no"}`} {
		if r, _ := ParseResponse(o, []byte(reply)); r.Denials != nil {
			t.Errorf("%s: denials = %q", reply, r.Denials)
		}
	}
}

func TestBuiltinClaudeReadsDenials(t *testing.T) {
	s := builtin(t, "claude")
	r, err := ParseResponse(s.Output, []byte(`{"type":"result","result":"x","is_error":false,"permission_denials":[{"tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"touch ran.txt","description":"Create"}}]}`))
	if err != nil || len(r.Denials) != 1 || r.Denials[0] != "Bash: touch ran.txt" {
		t.Fatalf("denials = %q, err %v", r.Denials, err)
	}
}

// Found by review (tenth round): data after the JSON object that started
// with "}" or "]" was ignored, so a second object reporting an error was
// dropped.
func TestJSONTrailingCloser(t *testing.T) {
	o := Output{Format: FormatJSON, Text: &Field{Path: "result"}}
	for _, out := range []string{`{"result":"ok"}}`, `{"result":"ok"}]`, "{\"result\":\"ok\"}\n}{\"is_error\":true}"} {
		if _, err := ParseResponse(o, []byte(out)); err == nil || !strings.Contains(err.Error(), "trailing data") {
			t.Errorf("%q: err = %v", out, err)
		}
	}
	if _, err := ParseResponse(o, []byte("{\"result\":\"ok\"}\n")); err != nil {
		t.Errorf("trailing newline: %v", err)
	}
}
