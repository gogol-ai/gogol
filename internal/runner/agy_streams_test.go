//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The built-in agy runner and the runner file in docs/runners.md read the
// recorded streams (agy 1.6.1, testdata/README.md): agy wraps its result
// in {"event":"result","result":{...}}.
func TestAgyRecordedStreams(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "runners.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	i := strings.Index(doc, "## The built-in agy runner")
	if i < 0 {
		t.Fatal("docs/runners.md has no section for agy")
	}
	start := strings.Index(doc[i:], "```yaml\n")
	end := strings.Index(doc[i+start+8:], "```")
	if start < 0 || end < 0 {
		t.Fatal("no YAML example in the section for agy")
	}
	fromDoc, err := Decode(strings.NewReader(doc[i+start+8 : i+start+8+end]))
	if err != nil {
		t.Fatalf("the example does not decode: %v", err)
	}
	if !reflect.DeepEqual(fromDoc.Output, builtin(t, "agy").Output) {
		t.Error("the example's output differs from the built-in runner's")
	}
	for _, s := range []*Spec{builtin(t, "agy"), fromDoc} {
		agyStreams(t, s)
	}
}

func agyStreams(t *testing.T, s *Spec) {
	t.Helper()
	for _, c := range []struct {
		file, text, session, errPart string
		denied, incomplete           bool
	}{
		{"agy-stream-plan.jsonl", "I'll start by reading `README.md`", "864e17e1-1df7-4da2-890f-d3f4395a7a01", "", false, false},
		{"agy-stream-accept-edits.jsonl", "done.", "f548ddcd-151b-4b28-851b-44194d71d871", "", false, false},
		{"agy-stream-resume.jsonl", "`hello`", "f548ddcd-151b-4b28-851b-44194d71d871", "", false, false},
		// A refusal is SUCCESS with denied_actions, with or without text.
		{"agy-stream-refused.jsonl", "", "106ecb96-32de-4708-ab43-37c91ad18bc7", "", true, false},
		{"agy-stream-refused-done.jsonl", "I'm holding off", "57c8a8e2-7c6d-4fed-b76b-c784ec0d39cf", "", true, false},
		{"agy-stream-plan-refused.jsonl", "I'll inspect the repository", "ef9d323c-dd71-4eb8-a9c8-b30b795b7135", "", true, false},
		{"agy-stream-bad-model.jsonl", "", "", "invalid model selection", false, true},
		{"agy-stream-interrupted.jsonl", "", "eb012f8e-952f-433c-b874-d6de985b08ef", "interrupted", false, true},
		{"agy-stream-not-signed-in.jsonl", "", "", "authentication failed", false, true},
		{"agy-stream-quota.jsonl", "", "e86302cf-41e9-46cd-9887-3a2459d80ac2", "Individual quota reached", false, true},
	} {
		r, err := ParseResponse(s.Output, fixture(t, c.file))
		if err != nil {
			t.Errorf("%s: %v", c.file, err)
			continue
		}
		if !strings.HasPrefix(r.Text, c.text) || (c.text == "") != (r.Text == "") {
			t.Errorf("%s: text = %q", c.file, r.Text)
		}
		if r.Session != c.session {
			t.Errorf("%s: session = %q", c.file, r.Session)
		}
		if (c.errPart == "") != (r.Error == "") || !strings.Contains(r.Error, c.errPart) {
			t.Errorf("%s: error = %q", c.file, r.Error)
		}
		if want := []string{"Bash: command"}; c.denied != (len(r.Denials) == 1) || (c.denied && r.Denials[0] != want[0]) {
			t.Errorf("%s: denials = %q", c.file, r.Denials)
		}
		if c.incomplete != (r.Incomplete != "") {
			t.Errorf("%s: incomplete = %q", c.file, r.Incomplete)
		}
		// agy's reply names no failure with a typed value: a spent quota
		// says so only in its error text, which decides nothing,
		// so no recorded failure has a class and each fails as unknown.
		if r.Class != "" {
			t.Errorf("%s: class = %q, want none", c.file, r.Class)
		}
	}
}

func TestAgyGolden(t *testing.T) {
	s := builtin(t, "agy")
	argv, _ := BuildArgv(s, Values{Prompt: "do it", PermissionMode: "plan"})
	want := []string{"agy", "--no-server", "--output-format", "stream-json", "--input-format", "stream-json", "-p", "", "--mode", "plan"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	argv, _ = BuildArgv(s, Values{Prompt: "do it", PermissionMode: "accept-edits", Model: "m", Effort: "high", Session: "c1"})
	want = append(want[:8:8], "--mode", "accept-edits", "--model", "m", "--effort", "high", "--conversation", "c1")
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	if s.Progress != ProgressOutput || time.Duration(s.MinStallTimeout) != 5*time.Minute || s.ReadOnly == nil ||
		!reflect.DeepEqual(s.ReadOnly.PermissionModes, []string{"plan"}) || s.OwnSandbox || len(s.SandboxWrite) != 0 {
		t.Fatalf("progress = %q, min_stall_timeout = %v, read_only = %+v, own_sandbox = %v, sandbox_write = %q",
			s.Progress, s.MinStallTimeout, s.ReadOnly, s.OwnSandbox, s.SandboxWrite)
	}
	// Usage from the result line: input without the cache read, output
	// with the thinking, which is reported apart too.
	r, err := ParseResponse(s.Output, fixture(t, "agy-stream-plan.jsonl"))
	if err != nil || !eqUsage(r.Usage, &Usage{Input: i64(17500), CacheRead: i64(22768), Output: i64(2809), Reasoning: i64(922)}) || r.Cost != nil {
		t.Fatalf("usage = %s (%s), cost = %v, err = %v", usageString(r.Usage), r.UsageNote, r.Cost, err)
	}
}
