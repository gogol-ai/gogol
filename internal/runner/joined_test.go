package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// deltaRunner maps a stream of assistant chunks, Gemini-style: the reply is
// the text of the last turn, the program has finished only with a result
// whose status is success, and the plan-mode tools are forbidden.
const deltaRunner = `name: deltas
prompt_via: stdin
custom_program: true
command: [x]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  session: {path: session_id, where: {type: init}}
  error: {path: error.message, where: {type: result}}
  completed: {path: status, where: {type: result}, equals: success}
  forbidden_tools: {path: tool_name, where: {type: tool_use}, names: [enter_plan_mode, exit_plan_mode]}
`

func deltaOutput(t *testing.T) Output {
	t.Helper()
	return mustDecode(t, deltaRunner).Output
}

// The reply is the text after the last tool result, joined from its
// chunks, whether the stream arrives at once or a byte at a time.
func TestJoinedDeltas(t *testing.T) {
	data := lines(
		`{"type":"init","session_id":"s1"}`,
		`{"type":"message","role":"user","content":"do it"}`,
		`{"type":"message","role":"assistant","content":"I will ","delta":true}`,
		`{"type":"message","role":"assistant","content":"look.","delta":true}`,
		`{"type":"tool_use","tool_name":"read_file","tool_id":"t1"}`,
		`{"type":"tool_result","tool_id":"t1","status":"success"}`,
		`{"type":"message","role":"assistant","content":"Done. ","delta":true}`,
		`{"type":"message","role":"assistant","content":"VERDICT: pass","delta":true}`,
		`{"type":"result","status":"success","stats":{}}`,
	)
	o := deltaOutput(t)
	for _, chunk := range []int{0, 1, 7} {
		_, resp, err := feed(o, 0, data, chunk)
		if err != nil || resp.Text != "Done. VERDICT: pass" || resp.Session != "s1" || resp.Incomplete != "" || resp.Forbidden != "" {
			t.Fatalf("chunk %d: %+v, %v", chunk, resp, err)
		}
	}
	whole, err := ParseResponse(o, data)
	if err != nil || whole.Text != "Done. VERDICT: pass" {
		t.Fatalf("ParseResponse: %+v, %v", whole, err)
	}
}

// A turn with no text after the last tool result has no reply text.
func TestJoinedRestartLeavesNoText(t *testing.T) {
	data := lines(
		`{"type":"message","role":"assistant","content":"I will look.","delta":true}`,
		`{"type":"tool_result","tool_id":"t1","status":"success"}`,
		`{"type":"result","status":"success"}`,
	)
	_, resp, err := feed(deltaOutput(t), 0, data, 0)
	if err == nil || resp.Text != "" {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
}

// A chunk that is not a string makes the reply unusable, as a text field
// that is not a string does.
func TestJoinedNonString(t *testing.T) {
	data := lines(
		`{"type":"message","role":"assistant","content":"a"}`,
		`{"type":"message","role":"assistant","content":7}`,
		`{"type":"message","role":"assistant","content":"b"}`,
		`{"type":"result","status":"success"}`,
	)
	_, _, err := feed(deltaOutput(t), 0, data, 0)
	if err == nil || !strings.Contains(err.Error(), "not a string") {
		t.Fatalf("err = %v", err)
	}
}

// A joined text past MaxJoinedBytes keeps its end, with a note.
func TestJoinedKeepsEnd(t *testing.T) {
	chunk := strings.Repeat("x", 1<<20)
	var ls []string
	for range 5 {
		ls = append(ls, `{"type":"message","role":"assistant","content":"`+chunk+`"}`)
	}
	ls = append(ls, `{"type":"message","role":"assistant","content":"END"}`, `{"type":"result","status":"success"}`)
	_, resp, err := feed(deltaOutput(t), 0, lines(ls...), 0)
	if err != nil || len(resp.Text) != MaxJoinedBytes || !strings.HasSuffix(resp.Text, "END") || resp.TextNote == "" {
		t.Fatalf("len %d, note %q, err %v", len(resp.Text), resp.TextNote, err)
	}
}

// The completion field: missing result line, missing value, other value,
// and met.
func TestCompleted(t *testing.T) {
	text := `{"type":"message","role":"assistant","content":"hi"}`
	cases := []struct {
		last, want string
	}{
		{``, "the stream ended without a type=result line"},
		{`{"type":"result"}`, `has no "status"`},
		{`{"type":"result","status":"error"}`, `status="error", not success`},
		{`{"type":"result","status":"success"}`, ""},
	}
	for _, c := range cases {
		data := lines(text)
		if c.last != "" {
			data = lines(text, c.last)
		}
		_, resp, err := feed(deltaOutput(t), 0, data, 0)
		if err != nil {
			t.Fatalf("%s: %v", c.last, err)
		}
		if (c.want == "") != (resp.Incomplete == "") || !strings.Contains(resp.Incomplete, c.want) {
			t.Errorf("%s: incomplete = %q, want %q", c.last, resp.Incomplete, c.want)
		}
	}
}

// A forbidden tool is reported once, from Write, as soon as its line is
// read, and stays the first one.
func TestForbiddenTools(t *testing.T) {
	r := NewStreamReader(deltaOutput(t), 0)
	var told []string
	r.OnForbidden(func(tool string) { told = append(told, tool) })
	r.Write([]byte(`{"type":"tool_use","tool_name":"read_file"}` + "\n"))
	if len(told) != 0 {
		t.Fatalf("told %v for an allowed tool", told)
	}
	r.Write([]byte(`{"type":"tool_use","tool_name":"exit_plan_mode"}` + "\n"))
	if !reflect.DeepEqual(told, []string{"exit_plan_mode"}) {
		t.Fatalf("told %v after the forbidden line", told)
	}
	r.Write([]byte(`{"type":"tool_use","tool_name":"enter_plan_mode"}` + "\n" + `{"type":"result","status":"success"}` + "\n"))
	resp, _ := r.Response()
	if len(told) != 1 || resp.Forbidden != "exit_plan_mode" || r.Forbidden() != "exit_plan_mode" {
		t.Fatalf("told %v, forbidden %q", told, resp.Forbidden)
	}
}

func TestJoinCompletedForbiddenValidation(t *testing.T) {
	base := "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x]\noutput:\n"
	cases := map[string]string{
		"  format: jsonl\n  text: {path: t}\n  session: {path: s, join: true}\n":          "output.session: join and restart are only allowed on output.text",
		"  format: json\n  text: {path: t, join: true}\n":                                 "output.text: join is only allowed with format jsonl",
		"  format: jsonl\n  text: {path: t, restart: {type: x}}\n":                        "output.text: restart requires join: true",
		"  format: json\n  text: t\n  completed: {path: status, equals: ok}\n":            "output.completed: only allowed with format jsonl",
		"  format: jsonl\n  text: t\n  completed: {path: status}\n":                       "output.completed: equals is required",
		"  format: jsonl\n  text: t\n  forbidden_tools: {path: tool, names: []}\n":        "output.forbidden_tools: names must list at least one tool",
		"  format: json\n  text: t\n  forbidden_tools: {path: tool, names: [x]}\n":        "output.forbidden_tools: only allowed with format jsonl",
		"  format: jsonl\n  text: {path: t, join: true, restart: {type: null}}\n":         "where value must not be null",
		"  format: jsonl\n  text: t\n  completed: {path: status, equals: ok, other: 1}\n": `field "other" not found`,
	}
	for out, want := range cases {
		if _, err := decode(t, base+out); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", out, err, want)
		}
	}
	if _, err := decode(t, deltaRunner); err != nil {
		t.Fatalf("valid runner: %v", err)
	}
}

// The parser change leaves every recorded stream of the built-ins as it
// was: no fixture of theirs uses the new fields, and each one's reply,
// session, usage, error and class are the same through the stream reader
// as through ParseResponse, which shares it, and carry no completion or
// forbidden-tool finding.
func TestBuiltinFixturesUntouchedByNewFields(t *testing.T) {
	for _, name := range []string{"claude", "codex", "qwen"} {
		o := builtin(t, name).Output
		if o.Completed != nil || o.ForbiddenTools != nil || (o.Text != nil && (o.Text.Join || len(o.Text.Restart) > 0)) {
			t.Fatalf("%s declares a new field", name)
		}
		files, _ := filepath.Glob(filepath.Join("testdata", name+"-*.jsonl"))
		if name == "codex" {
			files = append(files, filepath.Join("testdata", "codex-events.jsonl"))
		}
		if len(files) == 0 {
			t.Fatalf("%s: no fixtures", name)
		}
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			whole, werr := ParseResponse(o, data)
			_, streamed, serr := feed(o, 0, data, 3)
			if errText(werr) != errText(serr) || whole.Text != streamed.Text || whole.Session != streamed.Session ||
				whole.Error != streamed.Error || whole.Class != streamed.Class || !reflect.DeepEqual(whole.Usage, streamed.Usage) {
				t.Errorf("%s: whole %+v (%v), streamed %+v (%v)", f, whole, werr, streamed, serr)
			}
			if streamed.Incomplete != "" || streamed.Forbidden != "" || streamed.TextNote != "" {
				t.Errorf("%s: new findings %+v", f, streamed)
			}
		}
	}
}

// A stream cut mid-turn keeps the joined text so far, and says it did not
// finish.
func TestJoinedCutMidTurn(t *testing.T) {
	data := lines(
		`{"type":"message","role":"assistant","content":"Half ","delta":true}`,
		`{"type":"message","role":"assistant","content":"a reply","delta":true}`,
	)
	_, resp, err := feed(deltaOutput(t), 0, data, 1)
	if err != nil || resp.Text != "Half a reply" || resp.Incomplete == "" {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
}

// resultGuard waits for a forbidden call's successful result.
const resultGuard = `name: guard
prompt_via: stdin
custom_program: true
command: [x]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  forbidden_tools:
    path: tool_name
    where: {type: tool_use}
    names: [exit_plan_mode]
    id: tool_id
    result: {where: {type: tool_result, status: success}, id: tool_id}
`

// With result, a forbidden call stops nothing until its result shows it
// succeeded; a refused call, a result of another call and an allowed tool
// never do.
func TestForbiddenToolsOnResult(t *testing.T) {
	r := NewStreamReader(mustDecode(t, resultGuard).Output, 0)
	var told []string
	r.OnForbidden(func(tool string) { told = append(told, tool) })
	write := func(ls ...string) { r.Write(lines(ls...)) }
	write(`{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":"a"}`,
		`{"type":"tool_use","tool_name":"read_file","tool_id":"b"}`,
		`{"type":"tool_result","tool_id":"b","status":"success"}`,
		`{"type":"tool_result","tool_id":"a","status":"error","error":"Tool \"exit_plan_mode\" not found"}`)
	if len(told) != 0 {
		t.Fatalf("told %v before a successful forbidden call", told)
	}
	write(`{"type":"tool_use","tool_name":"exit_plan_mode","tool_id":7}`)
	if len(told) != 0 {
		t.Fatalf("told %v on the call itself", told)
	}
	write(`{"type":"tool_result","tool_id":7,"status":"success"}`)
	if !reflect.DeepEqual(told, []string{"exit_plan_mode"}) {
		t.Fatalf("told %v after the successful result", told)
	}
	if resp, _ := r.Response(); resp.Forbidden != "exit_plan_mode" {
		t.Fatalf("forbidden %q", resp.Forbidden)
	}
}

func TestForbiddenToolsResultValidation(t *testing.T) {
	base := "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x]\noutput:\n  format: jsonl\n  text: t\n  forbidden_tools:\n    path: tool\n    names: [x]\n"
	cases := map[string]string{
		"    id: id\n": "output.forbidden_tools: id and result go together",
		"    result: {where: {type: r}, id: id}\n":                   "output.forbidden_tools: id and result go together",
		"    id: id\n    result: {id: id}\n":                         "output.forbidden_tools.result: where is required",
		"    id: id\n    result: {where: {type: r}, id: id, x: 1}\n": `field "x" not found`,
	}
	for extra, want := range cases {
		if _, err := decode(t, base+extra); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", extra, err, want)
		}
	}
}

// Lines over the line limit are counted as unchecked only when the
// mapping declares forbidden tools.
func TestUncheckedLines(t *testing.T) {
	long := `{"type":"tool_use","tool_name":"exit_plan_mode","pad":"` + strings.Repeat("x", 200) + `"}`
	data := lines(long, `{"type":"result","status":"success"}`)
	r, _, _ := feed(deltaOutput(t), 100, data, 0)
	if n := r.Unchecked(); n != 1 || r.Forbidden() != "" {
		t.Fatalf("unchecked %d, forbidden %q", n, r.Forbidden())
	}
	plain := deltaOutput(t)
	plain.ForbiddenTools = nil
	r, _, _ = feed(plain, 100, data, 0)
	if n := r.Unchecked(); n != 0 {
		t.Fatalf("unchecked %d without forbidden_tools", n)
	}
}

// Many small chunks are kept as they come and joined once, when the
// reply is read: no string of the whole text is built per chunk (the cost
// that grew with the square of the reply), and a cut keeps whole UTF-8
// characters.
func TestJoinedManyChunks(t *testing.T) {
	r := NewStreamReader(deltaOutput(t), 0)
	line := []byte(`{"type":"message","role":"assistant","content":"ab"}` + "\n")
	for range 20000 {
		r.Write(line)
	}
	text := len(r.fields) - 1
	if r.vals[text] != nil || len(r.joinChunks) != 20000 || r.joinBytes != 40000 {
		t.Fatalf("before the reply is read: value %T, %d chunks, %d bytes", r.vals[text], len(r.joinChunks), r.joinBytes)
	}
	r.Write([]byte(`{"type":"result","status":"success"}` + "\n"))
	resp, err := r.Response()
	if err != nil || len(resp.Text) != 40000 {
		t.Fatalf("len %d, err %v", len(resp.Text), err)
	}
	r = NewStreamReader(deltaOutput(t), 0)
	r.Write([]byte(`{"type":"message","role":"assistant","content":"` + strings.Repeat("é", MaxJoinedBytes/2) + `"}` + "\n"))
	r.Write([]byte(`{"type":"message","role":"assistant","content":"x"}` + "\n"))
	resp, _ = r.Response()
	if !utf8.ValidString(resp.Text) || !strings.HasSuffix(resp.Text, "éx") || len(resp.Text) > MaxJoinedBytes || resp.TextNote == "" {
		t.Fatalf("len %d, valid %v, note %q", len(resp.Text), utf8.ValidString(resp.Text), resp.TextNote)
	}
}

func TestJoinOnUsageRefused(t *testing.T) {
	y := "name: x\nprompt_via: stdin\ncustom_program: true\ncommand: [x]\noutput:\n  format: jsonl\n  text: content\n  usage:\n    input: {path: input_tokens, join: true}\n    output: output_tokens\n"
	if _, err := decode(t, y); err == nil || !strings.Contains(err.Error(), "output.usage.input: join and restart are only allowed on output.text") {
		t.Fatalf("err = %v", err)
	}
}

// OnUnchecked is told once, as soon as a line passes the limit (before
// the line ends), and only with forbidden_tools.
func TestOnUnchecked(t *testing.T) {
	r := NewStreamReader(deltaOutput(t), 100)
	calls := 0
	r.OnUnchecked(func() { calls++ })
	r.Write([]byte(`{"type":"tool_use","pad":"` + strings.Repeat("x", 150)))
	if calls != 1 {
		t.Fatalf("%d calls before the long line ended", calls)
	}
	r.Write([]byte(strings.Repeat("y", 500) + "\"}\n" + `{"pad":"` + strings.Repeat("z", 200) + "\"}\n"))
	if calls != 1 {
		t.Fatalf("%d calls, want 1", calls)
	}
	plain := deltaOutput(t)
	plain.ForbiddenTools = nil
	r = NewStreamReader(plain, 100)
	r.OnUnchecked(func() { calls++ })
	r.Write([]byte(strings.Repeat("x", 300) + "\n"))
	if calls != 1 {
		t.Fatal("called without forbidden_tools")
	}
}
