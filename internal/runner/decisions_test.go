package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A task under assumption approval gets a block of operator
// decisions of up to MaxDecisionsBytes after its prompt and after its
// follow-up prompt, and its reviewer gets the decisions among the review
// facts. A runner that passes the prompt as an argument must have room.

func decisionsRunners(t *testing.T, dir string) *Registry {
	t.Helper()
	runners := filepath.Join(dir, "runners")
	writeRunner(t, runners, "mine.yaml", strings.Replace(projectClaude, "name: claude", "name: mine", 1))
	writeRunner(t, runners, "argvresume.yaml", "name: argvresume\ncustom_program: true\ncommand: [tool, \"{@resume}\", --, \"{prompt}\"]\n"+
		"output: {format: json, text: result, session: session_id}\noptions: {resume: [--resume, \"{session}\"]}\n")
	writeRunner(t, runners, "piped.yaml", "name: piped\ncustom_program: true\ncommand: [my-claude]\nprompt_via: stdin\noutput: {format: text}\n")
	return New(runners, "")
}

const underApproval = "    assumption_approval: task\n"

func TestPrepareReservesRoomForDecisionsAfterThePrompt(t *testing.T) {
	dir := t.TempDir()
	reg := decisionsRunners(t, dir)
	room := MaxArgvPromptBytes - MaxHistoryBytes - MaxDecisionsBytes - 2*len(FeedbackSeparator)
	os.WriteFile(filepath.Join(dir, "fits.md"), []byte(strings.Repeat("x", room)), 0o644)
	os.WriteFile(filepath.Join(dir, "over.md"), []byte(strings.Repeat("x", room+1)), 0o644)

	if _, probs := Prepare(agentWF(t, "mine", "fits.md", underApproval), dir, reg); len(probs) != 0 {
		t.Errorf("exactly the room: %q", probs)
	}
	_, probs := Prepare(agentWF(t, "mine", "over.md", underApproval), dir, reg)
	if len(probs) != 1 || !strings.Contains(probs[0], "plus up to 16384 bytes of earlier attempts plus up to 32768 bytes of operator decisions") {
		t.Errorf("one byte less: %q", probs)
	}
	// Outside the setting the same prompt keeps today's limit.
	if _, probs := Prepare(agentWF(t, "mine", "over.md", ""), dir, reg); len(probs) != 0 {
		t.Errorf("outside the setting: %q", probs)
	}
	// A runner that reads the prompt from stdin has no argument limit.
	if _, probs := Prepare(agentWF(t, "piped", "over.md", underApproval), dir, reg); len(probs) != 0 {
		t.Errorf("stdin runner: %q", probs)
	}
}

func TestPrepareReservesRoomForDecisionsAfterTheFollowupPrompt(t *testing.T) {
	dir := t.TempDir()
	reg := decisionsRunners(t, dir)
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("Implement it."), 0o644)
	withFeedback := MaxArgvPromptBytes - MaxFeedbackBytes - len(FeedbackSeparator)
	room := withFeedback - MaxDecisionsBytes - len(FeedbackSeparator)
	os.WriteFile(filepath.Join(dir, "fits.md"), []byte(strings.Repeat("x", room)), 0o644)
	os.WriteFile(filepath.Join(dir, "over.md"), []byte(strings.Repeat("x", room+1)), 0o644)
	os.WriteFile(filepath.Join(dir, "feedback-only.md"), []byte(strings.Repeat("x", withFeedback)), 0o644)
	loop := "    max_iterations: 3\n    checks: [{name: t, command: \"true\"}]\n"
	prepare := func(extra, followup string) []string {
		t.Helper()
		_, probs := Prepare(agentWF(t, "argvresume", "p.md", extra+loop+"    followup_prompt: "+followup+"\n"), dir, reg)
		return probs
	}

	if probs := prepare(underApproval, "fits.md"); len(probs) != 0 {
		t.Errorf("exactly the room: %q", probs)
	}
	probs := prepare(underApproval, "over.md")
	if len(probs) != 1 || !strings.Contains(probs[0], `followup_prompt "over.md"`) ||
		!strings.Contains(probs[0], "plus up to 65536 bytes of failure feedback plus up to 32768 bytes of operator decisions") {
		t.Errorf("one byte less: %q", probs)
	}
	// A task outside the setting needs room for the feedback only.
	if probs := prepare("", "feedback-only.md"); len(probs) != 0 {
		t.Errorf("outside the setting: %q", probs)
	}
	if probs := prepare(underApproval, "feedback-only.md"); len(probs) != 1 {
		t.Errorf("under the setting, room for the feedback only: %q", probs)
	}
}

// The review facts alone are more than an argument holds, so a runner that
// passes the prompt as an argument cannot review; under the setting the
// message names the decisions among what is reserved.
func TestPrepareArgvReviewerStillRejected(t *testing.T) {
	dir := t.TempDir()
	reg := decisionsRunners(t, dir)
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("Implement it."), 0o644)
	os.WriteFile(filepath.Join(dir, "r.md"), []byte(""), 0o644)
	review := func(runnerName string) string {
		return "    allowed_tools: [Read]\n    review:\n      runner: " + runnerName + "\n      prompt: r.md\n"
	}
	has := func(probs []string, want ...string) bool {
		for _, p := range probs {
			ok := true
			for _, w := range want {
				ok = ok && strings.Contains(p, w)
			}
			if ok {
				return true
			}
		}
		return false
	}
	_, probs := Prepare(agentWF(t, "claude", "p.md", underApproval+review("mine")), dir, reg)
	if !has(probs, `review prompt "r.md"`, "bytes of review facts plus up to 32768 bytes of operator decisions", "passes it as an argument") {
		t.Errorf("argv reviewer under the setting: %q", probs)
	}
	_, probs = Prepare(agentWF(t, "claude", "p.md", review("mine")), dir, reg)
	if !has(probs, `review prompt "r.md"`, "bytes of review facts; runner") {
		t.Errorf("argv reviewer outside the setting: %q", probs)
	}
	// A reviewer that reads its prompt from stdin is not rejected for size.
	_, probs = Prepare(agentWF(t, "claude", "p.md", underApproval+review("piped")), dir, reg)
	if has(probs, "passes it as an argument") {
		t.Errorf("stdin reviewer: %q", probs)
	}
}
