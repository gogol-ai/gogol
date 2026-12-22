//go:build unix

package cli_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fakeClaude puts a program named claude first on PATH. With
// --output-format stream-json it prints a claude-shaped event stream: the
// file $STREAM_FILE if set, else an init event, $FAKE_EVENTS (lines), and a
// result whose session is "s-run" and text $FAKE_CLAUDE_REPLY and whose cumulative cost grows with the
// iteration ($FAKE_COSTS: space-separated totals). $FAKE_NO_RESULT stops it
// before the result with exit code 1. With --output-format json it prints
// the single object of earlier claude releases ($FAKE_FAIL: an error).
func fakeClaude(t *testing.T) (dir string) {
	t.Helper()
	dir, _ = agentProject(t)
	// What the fake claude was sent goes outside the project: a reviewer may
	// not write there.
	setenv(t, "FAKE_OUT", filepath.Join(dir, "..", "fake-out"))
	os.MkdirAll(getenv(t, "FAKE_OUT"), 0o755)
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
cat > "$FAKE_OUT/received.$GOGOL_TASK_ID.$GOGOL_ATTEMPT"
echo "$@" > "$FAKE_OUT/args.$GOGOL_TASK_ID.$GOGOL_ATTEMPT"
reply=${FAKE_CLAUDE_REPLY:-'done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}'}
case "$*" in
*"--output-format json"*)
  if [ -n "$FAKE_FAIL" ]; then echo '{"type":"result","result":"Failed to authenticate","is_error":true}'; exit 1; fi
  printf '{"type":"result","result":"%s","session_id":"s-json","total_cost_usd":0.5,"is_error":false}\n' "$reply"
  exit 0;;
esac
if [ -n "$STREAM_FILE" ]; then cat "$STREAM_FILE"; exit 0; fi
echo '{"type":"system","subtype":"init","session_id":"s-run","claude_code_version":"2.1.341"}'
[ -n "$FAKE_EVENTS" ] && printf '%s\n' "$FAKE_EVENTS"
if [ -n "$FAKE_NO_RESULT" ]; then exit 1; fi
set -- ${FAKE_COSTS:-0.25}
shift $(( ${GOGOL_ITERATION:-1} - 1 ))
printf '{"type":"result","subtype":"success","is_error":false,"result":"%s","session_id":"s-run","total_cost_usd":%s,"permission_denials":[]}\n' "$reply" "$1"
echo '{"type":"system","subtype":"task_summary","session_id":"other"}'
`), 0o755)
	setenv(t, "PATH", bin+":"+getenv(t, "PATH"))
	return dir
}

const claudeWF = `
version: v1
name: streams
tasks:
  - id: implement
    executor: agent
    runner: claude
    allowed_tools: [Read]
    prompt: prompts/do.md
    max_attempts: 2
`

// The built-in claude reads its reply from the stream, also beyond the log
// cap; logs list the stream tail and the notes before the capped log.
func TestClaudeStreamLargerThanCap(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	state := filepath.Join(dir, "state")
	var b strings.Builder
	b.WriteString(`{"type":"system","subtype":"init","session_id":"s-big"}` + "\n")
	b.WriteString(`{"type":"user","pad":"` + strings.Repeat("u", 10<<20) + `"}` + "\n") // over the line limit
	for b.Len() < 11<<20 {
		b.WriteString(`{"type":"user","message":{"content":"tool output"}}` + "\n")
	}
	b.WriteString(`{"type":"result","is_error":false,"result":"big done\n{\"verdict\":\"pass\",\"reason\":\"ok\"}","session_id":"s-big","total_cost_usd":0.25}` + "\n")
	stream := filepath.Join(t.TempDir(), "stream.jsonl")
	os.WriteFile(stream, []byte(b.String()), 0o600)
	setenv(t, "STREAM_FILE", stream)
	out, errOut, code := gogol(t, dir, "run", writeWF(t, dir, claudeWF), "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	tail := regexp.MustCompile(`(?m)^# stream tail: (\S+)$`).FindStringSubmatch(logs)
	note := regexp.MustCompile(`(?m)^# note: (\S+)$`).FindStringSubmatch(logs)
	if tail == nil || note == nil || !strings.Contains(logs, "# session: s-big") || !strings.Contains(logs, "# cost: $0.25") {
		t.Fatalf("logs:\n%.2000s", logs)
	}
	if strings.Index(logs, "# stream tail:") > strings.Index(logs, "==> stdout <==") ||
		!strings.Contains(logs, "(output was truncated at the size limit)") {
		t.Errorf("tail not listed before the capped log, or no truncation notice")
	}
	tb, _ := os.ReadFile(tail[1])
	if !strings.HasSuffix(string(tb), `"reason\":\"ok\"}","session_id":"s-big","total_cost_usd":0.25}`+"\n") {
		t.Errorf("tail ends %q", tb[max(0, len(tb)-80):])
	}
	nb, _ := os.ReadFile(note[1])
	if !strings.Contains(string(nb), "1 line(s) of the reply were over the line limit") {
		t.Errorf("notes = %q", nb)
	}
}

// A stream that fits lists no tail, and its log follows as before.
func TestClaudeCleanStream(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	state := filepath.Join(dir, "state")
	out, errOut, code := gogol(t, dir, "run", writeWF(t, dir, claudeWF), "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	logs, _, _ := gogol(t, dir, "logs", runID(t, out), "implement", "--state-dir", state)
	if strings.Contains(logs, "# stream tail") || strings.Contains(logs, "# note:") ||
		!strings.Contains(logs, "# session: s-run") || !strings.Contains(logs, "==> stdout <==\n{\"type\":\"system\"") {
		t.Fatalf("logs:\n%s", logs)
	}
	args, _ := os.ReadFile(filepath.Join(getenv(t, "FAKE_OUT"), "args.implement.1"))
	if !strings.HasPrefix(string(args), "-p --restricted --strict-mcp-config --output-format stream-json --verbose ") {
		t.Errorf("args = %q", args)
	}
}

// A stream that ends before its result fails unknown and is not retried,
// even when the agent wrote about a rate limit.
func TestClaudeStreamWithoutResult(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	setenv(t, "FAKE_NO_RESULT", "1")
	setenv(t, "FAKE_EVENTS", `{"type":"assistant","message":{"content":[{"type":"text","text":"rate limit reached"}]}}`)
	out, _, code := gogol(t, dir, "run", writeWF(t, dir, claudeWF), "--state-dir", filepath.Join(dir, "state"))
	if code != 1 || !strings.Contains(out, "the stream ended without a type=result line") ||
		!strings.Contains(out, "failed (unknown)") || !regexp.MustCompile(`implement\s+failed\s+1/2`).MatchString(out) {
		t.Fatalf("%d\n%s", code, out)
	}
}

// A continued iteration resumes the stream's session and is charged the
// increase of its cumulative cost (the recorded claude 2.1.341 totals).
func TestClaudeStreamContinuation(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	state := filepath.Join(dir, "state")
	setenv(t, "FAKE_COSTS", "0.0005653 0.00125354")
	os.WriteFile(filepath.Join(dir, "prompts", "fix.md"), []byte("Fix it."), 0o644)
	wf := writeWF(t, dir, `
version: v1
name: streams
tasks:
  - id: implement
    executor: agent
    runner: claude
    allowed_tools: [Read]
    prompt: prompts/do.md
    max_iterations: 3
    followup_prompt: prompts/fix.md
    checks:
      - {name: second, command: 'test "$GOGOL_ITERATION" -ge 2'}
`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	id := runID(t, out)
	args, _ := os.ReadFile(filepath.Join(getenv(t, "FAKE_OUT"), "args.implement.2"))
	if !strings.Contains(string(args), "--resume s-run") {
		t.Errorf("iteration 2 args = %q", args)
	}
	note, _ := os.ReadFile(filepath.Join(state, "runs", id, "artifacts", "implement", "2", "notes.txt"))
	if !strings.Contains(string(note), "this attempt is charged $0.00068824") {
		t.Errorf("notes of attempt 2: %q", note)
	}
}

// A reviewer using the built-in claude reads its verdict from the result.
func TestClaudeStreamReviewer(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	state := filepath.Join(dir, "state")
	gitInit(t, dir, map[string]string{"a.go": "package a\n"})
	os.WriteFile(filepath.Join(dir, "prompts", "review.md"), []byte("Judge."), 0o644)
	wf := writeWF(t, dir, `
version: v1
name: streams
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    review:
      runner: claude
      prompt: prompts/review.md
      permission_mode: dontAsk
      allowed_tools: [Read]
`)
	setenv(t, "FAKE_CLAUDE_REPLY", `looked\n{\"verdict\":\"fail\",\"reason\":\"tests missing\"}`)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code == 0 || !strings.Contains(out+errOut, "tests missing") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	logs, _, _ := gogol(t, dir, "logs", runID(t, out), "implement", "--state-dir", state)
	if !strings.Contains(logs, "# review: fail: tests missing") || !strings.Contains(logs, "# review session: s-run") {
		t.Errorf("logs:\n%s", logs)
	}
}

// A run started with a claude runner that reads one JSON object keeps it:
// resumed by this build, it runs and parses as before.
func TestClaudeJSONSnapshotResumes(t *testing.T) {
	t.Parallel()
	dir := fakeClaude(t)
	state := filepath.Join(dir, "state")
	old, err := os.ReadFile("testdata/claude-json-runner.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(old), "--output-format, json") {
		t.Fatalf("not the json runner:\n%s", old)
	}
	os.WriteFile(filepath.Join(dir, "runners", "claude.yaml"), old, 0o644)
	wf := writeWF(t, dir, claudeWF)
	setenv(t, "FAKE_FAIL", "1")
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 1 || !strings.Contains(out, "Failed to authenticate") {
		t.Fatalf("%d\n%s", code, out)
	}
	id := runID(t, out)
	os.Remove(filepath.Join(dir, "runners", "claude.yaml")) // only the built-in stream runner is left
	setenv(t, "FAKE_FAIL", "")
	out, errOut, code := gogol(t, dir, "resume", id, "--retry", "implement", "--state-dir", state)
	if code != 0 {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errOut)
	}
	args, _ := os.ReadFile(filepath.Join(getenv(t, "FAKE_OUT"), "args.implement.2"))
	if !strings.Contains(string(args), "--output-format json") {
		t.Errorf("resumed attempt args = %q", args)
	}
	logs, _, _ := gogol(t, dir, "logs", id, "implement", "--state-dir", state)
	if !strings.Contains(logs, "# session: s-json") || strings.Contains(logs, "# stream tail") ||
		!strings.Contains(logs, "==> stdout <==\n{\"type\":\"result\",\"result\":\"done") {
		t.Errorf("logs:\n%s", logs)
	}
}
