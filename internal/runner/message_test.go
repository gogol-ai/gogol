package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

const jsonMessageRunner = `name: x
custom_program: true
command: [x, -p, ""]
prompt_via: stdin_json
prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
output: {format: text}
`

func TestPromptMessageLoadsAndFreezes(t *testing.T) {
	s, err := Decode(strings.NewReader(jsonMessageRunner))
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot is the spec's JSON: the message survives it and still
	// validates.
	b, _ := json.Marshal(s)
	back, err := SpecFromConfig(map[string]string{ConfigRunnerSpec: string(b)})
	if err != nil {
		t.Fatalf("stored runner: %v", err)
	}
	for _, spec := range []*Spec{s, back} {
		line, err := PromptLine(spec, "say \"hi\"\n<b>&\nbye")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(string(line), "}\n") || strings.Count(string(line), "\n") != 1 {
			t.Fatalf("line = %q, want one JSON line", line)
		}
		var got struct {
			Event   string `json:"event"`
			Message struct{ Role, Content string }
		}
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatal(err)
		}
		if got.Event != "user" || got.Message.Role != "user" || got.Message.Content != "say \"hi\"\n<b>&\nbye" {
			t.Fatalf("message = %+v", got)
		}
	}
}

func TestPromptMessageValidation(t *testing.T) {
	base := "name: x\ncustom_program: true\ncommand: [x]\noutput: {format: text}\n"
	for name, c := range map[string]struct{ yaml, want string }{
		"message without stdin_json": {base + "prompt_via: stdin\nprompt_message: {content: \"{prompt}\"}\n", "prompt_message is used only with prompt_via stdin_json"},
		"message with argv":          {"name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nprompt_message: {content: \"{prompt}\"}\n", "prompt_message is used only with prompt_via stdin_json"},
		"stdin_json without message": {base + "prompt_via: stdin_json\n", "requires prompt_message"},
		"no placeholder":             {base + "prompt_via: stdin_json\nprompt_message: {content: hello}\n", "found 0"},
		"empty message":              {base + "prompt_via: stdin_json\nprompt_message: {}\n", "found 0"},
		"two placeholders":           {base + "prompt_via: stdin_json\nprompt_message: {a: \"{prompt}\", b: [\"{prompt}\"]}\n", "found 2"},
		"part of a value":            {base + "prompt_via: stdin_json\nprompt_message: {content: \"Task: {prompt}\"}\n", "must be a whole string value"},
		"placeholder in command":     {"name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\nprompt_via: stdin_json\nprompt_message: {content: \"{prompt}\"}\n", "must not use {prompt} in command"},
		"non-string key":             {base + "prompt_via: stdin_json\nprompt_message: {content: \"{prompt}\", m: {1: x}}\n", "keys must be strings"},
		"not an object":              {base + "prompt_via: stdin_json\nprompt_message: [\"{prompt}\"]\n", "prompt_message"},
	} {
		_, err := Decode(strings.NewReader(c.yaml))
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "prompt") {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// Other values are kept as they are.
	ok := base + "prompt_via: stdin_json\nprompt_message: {n: 1, f: 2.5, b: true, z: null, l: [a, {c: \"{prompt}\"}]}\n"
	s, err := Decode(strings.NewReader(ok))
	if err != nil {
		t.Fatal(err)
	}
	line, err := PromptLine(s, "p")
	if err != nil || string(line) != `{"b":true,"f":2.5,"l":["a",{"c":"p"}],"n":1,"z":null}`+"\n" {
		t.Fatalf("line = %s, err %v", line, err)
	}
}

func TestCommandPrompt(t *testing.T) {
	agy := &Spec{Command: []string{"/opt/homebrew/bin/agy", "-p", ""}}
	for _, p := range []string{"/config", "  /config", "\n/config", "\r\n\t /plan do it", "\n\n  /"} {
		if why := CommandPrompt(agy, p); !strings.Contains(why, "agy would read") {
			t.Errorf("%q: not refused (%q)", p, why)
		}
	}
	for _, p := range []string{"Task: run /config", "a/b", "", "  \n", "fix ./cmd/x/main.go"} {
		if why := CommandPrompt(agy, p); why != "" {
			t.Errorf("%q: refused: %s", p, why)
		}
	}
	if why := CommandPrompt(&Spec{Command: []string{"/opt/antigravity/bin/antigravity"}}, "/x"); !strings.Contains(why, "agy would read") {
		t.Errorf("antigravity: %q", why)
	}
	for _, c := range [][]string{{"claude", "-p"}, {"qwen"}, {"node", "agy-wrapper.js"}} {
		if why := CommandPrompt(&Spec{Command: c}, "/config"); why != "" {
			t.Errorf("%v: refused: %s", c, why)
		}
	}
}
