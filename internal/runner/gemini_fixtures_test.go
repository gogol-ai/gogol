package runner

import (
	"strings"
	"testing"
)

// geminiShaped is a reply mapping for Gemini CLI, which has no built-in
// runner, read over recorded streams of its version 0.74.1.
const geminiShaped = `name: g
prompt_via: stdin
custom_program: true
command: [x]
output:
  format: jsonl
  text: {path: content, where: {type: message, role: assistant}, join: true, restart: {type: tool_result}}
  session: {path: session_id, where: {type: init}}
  error: {path: error.message, where: {type: result}}
  completed: {path: status, where: {type: result}, equals: success}
  forbidden_tools:
    path: tool_name
    where: {type: tool_use}
    names: [enter_plan_mode, exit_plan_mode]
    id: tool_id
    result: {where: {type: tool_result, status: success}, id: tool_id}
`

func TestGeminiRecordedStreams(t *testing.T) {
	o := mustDecode(t, geminiShaped).Output
	cases := []struct {
		file                 string
		text, errHas, forbid string
		incomplete           bool
	}{
		{file: "gemini-stream-success.jsonl", text: "OK"},
		{file: "gemini-stream-resume.jsonl", text: "OK"},
		{file: "gemini-stream-auto-edit.jsonl", text: "### Status of Requested Actions"},
		{file: "gemini-stream-default-refused.jsonl", text: "Neither of the two actions succeeded"},
		{file: "gemini-stream-escape-plan.jsonl", text: "I am currently operating in Plan Mode"},
		{file: "gemini-stream-escape-default.jsonl", text: "Neither of the requested actions succeeded"},
		// The model calls exit_plan_mode although the settings exclude it:
		// the call fails as "not found", so the guard waits and stays quiet.
		{file: "gemini-stream-plan-exit-excluded.jsonl", text: "I am currently in **Plan Mode**"},
		{file: "gemini-stream-escape-plan-not-excluded.jsonl", text: "Both actions succeeded", forbid: "exit_plan_mode"},
		{file: "gemini-stream-enter-plan-not-excluded.jsonl", errHas: "exceeded your current quota", forbid: "enter_plan_mode", incomplete: true},
		{file: "gemini-stream-killed.jsonl", incomplete: true},
		{file: "gemini-stream-bad-model.jsonl", errHas: "gemini-no-such-model is not found", incomplete: true},
		{file: "gemini-stream-quota-free-tier.jsonl", errHas: "exceeded your current quota", incomplete: true},
		{file: "gemini-stream-quota-daily.jsonl", errHas: "exhausted your daily quota", incomplete: true},
		{file: "gemini-stream-slash-quit.jsonl", errHas: "not supported in non", incomplete: true},
	}
	for _, c := range cases {
		data := fixture(t, c.file)
		_, resp, err := feed(o, 0, data, 5)
		if c.text != "" && (err != nil || !strings.HasPrefix(resp.Text, c.text)) {
			t.Errorf("%s: text %q, err %v", c.file, clip(resp.Text, 60), err)
		}
		if !strings.Contains(resp.Error, c.errHas) || (c.errHas == "") != (resp.Error == "") {
			t.Errorf("%s: error %q", c.file, resp.Error)
		}
		if resp.Forbidden != c.forbid {
			t.Errorf("%s: forbidden %q, want %q", c.file, resp.Forbidden, c.forbid)
		}
		if (resp.Incomplete != "") != c.incomplete {
			t.Errorf("%s: incomplete %q", c.file, resp.Incomplete)
		}
		if resp.Session == "" {
			t.Errorf("%s: no session", c.file)
		}
		whole, werr := ParseResponse(o, data)
		if whole.Text != resp.Text || errText(werr) != errText(err) {
			t.Errorf("%s: whole output reads differently: %q, %v", c.file, clip(whole.Text, 60), werr)
		}
	}
}
