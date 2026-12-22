//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/sandbox"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// fakeAgent writes an executable script and returns its path.
func fakeAgent(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agent")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func jsonRunner(program string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `, "{@model}"]
output: {format: json, text: result, session: session_id, cost: total_cost_usd, error: is_error}
options:
  model: [--model, "{model}"]
`
}

type outcome struct {
	res   executor.Result
	req   executor.Request
	files map[string]string // artifact kind -> content
}

func execute(t *testing.T, ctx context.Context, runnerYAML, prompt string, cfg map[string]string, e *Executor) outcome {
	t.Helper()
	return executeReq(t, ctx, runnerYAML, prompt, cfg, e, nil)
}

// executeReq is execute with a hook that adjusts the request.
func executeReq(t *testing.T, ctx context.Context, runnerYAML, prompt string, cfg map[string]string, e *Executor,
	adjust func(*executor.Request)) outcome {
	t.Helper()
	spec, err := runner.Decode(strings.NewReader(runnerYAML))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(spec)
	dir := t.TempDir()
	req := executor.Request{
		RunID: "r", TaskID: "a", Attempt: 1, WorkDir: dir,
		Config:     map[string]string{runner.ConfigRunnerSpec: string(b), runner.ConfigPrompt: prompt},
		StdoutPath: filepath.Join(dir, "logs", "out"), StderrPath: filepath.Join(dir, "logs", "err"),
		ArtifactDir: filepath.Join(dir, "artifacts"),
		Agent:       executor.AgentRequest{HomeDir: filepath.Join(dir, "home")},
	}
	os.MkdirAll(req.ArtifactDir, 0o755)
	for k, v := range cfg {
		req.Config[k] = v
	}
	if adjust != nil {
		adjust(&req)
	}
	if e == nil {
		e = &Executor{}
	}
	res, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, a := range res.Artifacts {
		c, err := os.ReadFile(a.Path)
		if err != nil {
			t.Fatalf("artifact %s: %v", a.Kind, err)
		}
		files[a.Kind] = string(c)
	}
	return outcome{res, req, files}
}

func TestSuccessRecordsReplySessionCost(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/got-prompt"; echo '{"result":"all done","session_id":"s-1","total_cost_usd":0.25,"is_error":false}'`)
	o := execute(t, context.Background(), jsonRunner(agent), "Implement X", nil, nil)
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", o.res)
	}
	if o.res.Agent.SessionID != "s-1" || o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != 0.25 {
		t.Fatalf("res = %+v", o.res)
	}
	if o.files[KindPrompt] != "Implement X" || o.files[KindReply] != "all done" {
		t.Fatalf("files = %v", o.files)
	}
	if got, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "got-prompt")); string(got) != "Implement X" {
		t.Fatalf("stdin prompt = %q", got)
	}
}

func TestErrorFlagWithExitZeroFails(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '{"result":"overloaded","is_error":true}'`)
	o := execute(t, context.Background(), jsonRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || !strings.Contains(o.res.Error, "overloaded") {
		t.Fatalf("res = %+v", o.res)
	}
}

func TestNonZeroExitKeepsRunnerMessage(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '{"result":"Failed to authenticate","is_error":true,"session_id":"s-9"}'; exit 1`)
	o := execute(t, context.Background(), jsonRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || !strings.Contains(o.res.Error, "Failed to authenticate") ||
		o.res.ExitCode == nil || *o.res.ExitCode != 1 || o.res.Agent.SessionID != "s-9" {
		t.Fatalf("res = %+v", o.res)
	}
}

func TestUnparseableReplyFails(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo 'this is not json'`)
	o := execute(t, context.Background(), jsonRunner(agent), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeFailed || !strings.Contains(o.res.Error, "unusable reply") {
		t.Fatalf("res = %+v", o.res)
	}
	if o.res.Agent.CostUSD != nil {
		t.Fatalf("cost = %v, want unknown", *o.res.Agent.CostUSD)
	}
}

func TestTruncatedReplyFails(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; printf '{"result":"%0500d","is_error":false}' 0`)
	o := execute(t, context.Background(), jsonRunner(agent), "p", nil, &Executor{MaxLogBytes: 100})
	if o.res.Outcome != executor.OutcomeFailed || !o.res.Truncated || !strings.Contains(o.res.Error, "truncated") {
		t.Fatalf("res = %+v", o.res)
	}
}

func TestMissingProgramIsInfraError(t *testing.T) {
	o := execute(t, context.Background(), jsonRunner("/nonexistent/agent-cli"), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("res = %+v", o.res)
	}
}

func TestTimeoutStopsAgent(t *testing.T) {
	// The agent ignores SIGTERM, so it must be killed after the grace period.
	// Time out only once the trap is installed, or SIGTERM could arrive first.
	ready := filepath.Join(t.TempDir(), "ready")
	agent := fakeAgent(t, `trap '' TERM; touch `+ready+`; sleep 60`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var stopped time.Time
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		stopped = time.Now()
		cancel()
	}()
	o := executeWithGrace(t, ctx, jsonRunner(agent), 200*time.Millisecond)
	if o.Outcome != executor.OutcomeCancelled {
		t.Fatalf("res = %+v", o)
	}
	if d := time.Since(stopped); d < 150*time.Millisecond || d > 15*time.Second {
		t.Fatalf("stopped %v after cancellation: want the kill grace; res=%+v", d, o)
	}
}

func executeWithGrace(t *testing.T, ctx context.Context, runnerYAML string, grace time.Duration) executor.Result {
	t.Helper()
	spec, _ := runner.Decode(strings.NewReader(runnerYAML))
	b, _ := json.Marshal(spec)
	dir := t.TempDir()
	res, err := (&Executor{}).Execute(ctx, executor.Request{
		WorkDir: dir, KillGrace: grace, ArtifactDir: dir,
		Config:     map[string]string{runner.ConfigRunnerSpec: string(b), runner.ConfigPrompt: "p"},
		StdoutPath: filepath.Join(dir, "o"), StderrPath: filepath.Join(dir, "e"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCapabilitiesPassedOrNoted(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo "$@" > "$PWD/args"; echo '{"result":"ok"}'`)
	o := execute(t, context.Background(), jsonRunner(agent), "p",
		map[string]string{workflow.ConfigModel: "big", workflow.ConfigEffort: "high"}, nil)
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", o.res)
	}
	args, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "args"))
	if strings.TrimSpace(string(args)) != "--model big" {
		t.Fatalf("args = %q", args)
	}
	if !strings.Contains(o.files[KindNote], `does not support effort`) || !strings.Contains(o.files[KindNote], `"high"`) {
		t.Fatalf("note = %q", o.files[KindNote])
	}
}

func TestArgvPromptIsLiteral(t *testing.T) {
	agent := fakeAgent(t, `printf '%s' "$1" > "$PWD/arg1"; echo ok`)
	y := "name: t\ncustom_program: true\ncommand: [" + agent + ", \"{prompt}\"]\noutput: {format: text}\n"
	prompt := `it's "quoted"; $(echo pwned) && rm -rf ~`
	o := execute(t, context.Background(), y, prompt, nil, nil)
	got, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "arg1"))
	if o.res.Outcome != executor.OutcomeSucceeded || string(got) != prompt || o.files[KindReply] != "ok\n" {
		t.Fatalf("res=%+v arg=%q files=%v", o.res, got, o.files)
	}
}

func TestMissingSpecIsInfraError(t *testing.T) {
	res, err := (&Executor{}).Execute(context.Background(), executor.Request{Config: map[string]string{}})
	if err != nil || res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func classRunner(program string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `]
output:
  format: json
  text: result
  error: is_error
  classes:
    - {path: status, equals: "429", class: transient}
    - {path: stop, equals: gave_up, class: unmet}
`
}

func TestFailureClasses(t *testing.T) {
	cases := []struct {
		name, body string
		outcome    executor.Outcome
		class      executor.ErrorClass
	}{
		{"typed transient", `cat >/dev/null; echo '{"result":"slow down","is_error":true,"status":429}'; exit 1`, executor.OutcomeFailed, executor.ClassTransient},
		{"rule fails exit 0", `cat >/dev/null; echo '{"result":"partial","is_error":false,"stop":"gave_up"}'`, executor.OutcomeFailed, executor.ClassUnmet},
		{"untyped error", `cat >/dev/null; echo '{"result":"login expired","is_error":true,"status":null}'; exit 1`, executor.OutcomeFailed, executor.ClassUnknown},
		{"not JSON", `cat >/dev/null; echo 'usage: bad flag' >&2; exit 2`, executor.OutcomeFailed, executor.ClassUnknown},
		{"success", `cat >/dev/null; echo '{"result":"done","is_error":false}'`, executor.OutcomeSucceeded, ""},
	}
	for _, c := range cases {
		o := execute(t, context.Background(), classRunner(fakeAgent(t, c.body)), "p", nil, nil)
		if o.res.Outcome != c.outcome || o.res.ErrorClass != c.class {
			t.Errorf("%s: outcome=%s class=%q error=%q", c.name, o.res.Outcome, o.res.ErrorClass, o.res.Error)
		}
	}
}

func TestTimeoutAndMissingProgramHaveNoClass(t *testing.T) {
	o := execute(t, context.Background(), classRunner("/nonexistent/agent-cli"), "p", nil, nil)
	if o.res.Outcome != executor.OutcomeInfraError || o.res.ErrorClass != "" {
		t.Fatalf("res = %+v", o.res)
	}
}

func TestPromptNotInArgvAndNotesDirExported(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo "$@" > "$PWD/args"; echo "$GOGOL_ARTIFACT_DIR" > "$PWD/notes"; echo '{"result":"ok"}'`)
	spec, _ := runner.Decode(strings.NewReader(jsonRunner(agent)))
	b, _ := json.Marshal(spec)
	dir := t.TempDir()
	res, _ := (&Executor{}).Execute(context.Background(), executor.Request{
		WorkDir: dir, ArtifactDir: dir, NotesDir: "/notes/dir",
		Config:     map[string]string{runner.ConfigRunnerSpec: string(b), runner.ConfigPrompt: "SECRET-PROMPT"},
		StdoutPath: filepath.Join(dir, "o"), StderrPath: filepath.Join(dir, "e"),
	})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", res)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	notes, _ := os.ReadFile(filepath.Join(dir, "notes"))
	if strings.Contains(string(args), "SECRET-PROMPT") || strings.TrimSpace(string(notes)) != "/notes/dir" {
		t.Fatalf("args=%q notes=%q", args, notes)
	}
}

func resumeRunner(program string) string {
	return `name: fake
prompt_via: stdin
custom_program: true
command: [` + program + `, "{@resume}", "{@tools}", "{@model}"]
output: {format: json, text: result, session: session_id}
options:
  resume: [--resume, "{session}"]
  tools: [--allowedTools, "{tools}"]
  model: [--model, "{model}"]
`
}

// A continued iteration resumes the session with the follow-up and the
// feedback on stdin, keeps every limit flag, and saves what it sent.
func TestContinueSessionSendsFollowup(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo "$@" > "$PWD/args"; echo '{"result":"ok","session_id":"s2"}'`)
	cfg := map[string]string{runner.ConfigFollowupPrompt: "Fix what failed.", workflow.ConfigAllowedTools: "Read,Edit",
		workflow.ConfigModel: "big"}
	o := executeReq(t, context.Background(), resumeRunner(agent), "Implement it.", cfg, nil, func(r *executor.Request) {
		r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback = 2, 2, "s1", "--- gogol: block ---\n"
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.SessionID != "s2" {
		t.Fatalf("res = %+v", o.res)
	}
	args, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "args"))
	stdin, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
	if got := strings.TrimSpace(string(args)); got != "--resume s1 --allowedTools Read,Edit --model big" {
		t.Errorf("args = %q", got)
	}
	want := "Fix what failed.\n\n--- gogol: block ---\n"
	if string(stdin) != want || o.files[KindPrompt] != want {
		t.Errorf("stdin = %q, prompt artifact = %q, want %q", stdin, o.files[KindPrompt], want)
	}
}

// Iteration 1, and a later iteration without a session to continue, send the
// prompt to a fresh session; the latter says why.
func TestContinueFallsBackToFreshStart(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo "$@" > "$PWD/args"; echo '{"result":"ok"}'`)
	cfg := map[string]string{runner.ConfigFollowupPrompt: "Fix what failed."}
	for _, c := range []struct {
		iteration int
		note      string
	}{{1, ""}, {3, "no session to continue from iteration 2"}} {
		o := executeReq(t, context.Background(), resumeRunner(agent), "Implement it.", cfg, nil, func(r *executor.Request) {
			r.Iteration = c.iteration
		})
		args, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "args"))
		stdin, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
		if strings.TrimSpace(string(args)) != "" || string(stdin) != "Implement it." {
			t.Errorf("iteration %d: args=%q stdin=%q", c.iteration, args, stdin)
		}
		if (c.note == "") != (o.files[KindNote] == "") || !strings.Contains(o.files[KindNote], c.note) {
			t.Errorf("iteration %d: note = %q", c.iteration, o.files[KindNote])
		}
	}
}

// A runner reporting the cost of the whole session charges a continued
// attempt only the increase, and the whole total whenever the increase
// cannot be known safely.
func TestContinuedSessionChargesIncrease(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		name, scope, replySession string
		counted                   *float64
		want                      float64
		note                      string
	}{
		{"increase", "session", "s1", f(0.25), 0.5, "charged $0.5"},
		{"per invocation", "", "s1", f(0.25), 0.75, ""},
		{"earlier cost unknown", "session", "s1", nil, 0.75, "counted in full"},
		{"other session", "session", "s9", f(0.25), 0.75, "instead of"},
		{"total below counted", "session", "s1", f(1), 0.75, "below"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			agent := fakeAgent(t, `cat >/dev/null; echo '{"result":"ok","session_id":"`+c.replySession+`","total_cost_usd":0.75}'`)
			yaml := strings.Replace(resumeRunner(agent), "session: session_id}", "session: session_id, cost: total_cost_usd, cost_scope: "+c.scope+"}", 1)
			if c.scope == "" {
				yaml = strings.Replace(resumeRunner(agent), "session: session_id}", "session: session_id, cost: total_cost_usd}", 1)
			}
			cfg := map[string]string{runner.ConfigFollowupPrompt: "Fix it."}
			o := executeReq(t, context.Background(), yaml, "Do it.", cfg, nil, func(r *executor.Request) {
				r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.SessionCostUSD = 2, 2, "s1", "fb\n", c.counted
			})
			if o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != c.want {
				t.Fatalf("cost = %v, want %v (res %+v)", o.res.Agent.CostUSD, c.want, o.res)
			}
			if !strings.Contains(o.files[KindNote], c.note) || (c.note == "" && o.files[KindNote] != "") {
				t.Errorf("notes = %q, want %q", o.files[KindNote], c.note)
			}
		})
	}
}

// A fresh attempt is charged what it reports, whatever the cost scope.
func TestFreshAttemptChargesReportedCost(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '{"result":"ok","session_id":"s1","total_cost_usd":0.75}'`)
	yaml := strings.Replace(resumeRunner(agent), "session: session_id}", "session: session_id, cost: total_cost_usd, cost_scope: session}", 1)
	f := 0.25
	o := executeReq(t, context.Background(), yaml, "Do it.", nil, nil, func(r *executor.Request) { r.Agent.SessionCostUSD = &f })
	if o.res.Agent.CostUSD == nil || *o.res.Agent.CostUSD != 0.75 {
		t.Fatalf("cost = %v", o.res.Agent.CostUSD)
	}
}

func TestSandboxConfinesTheAgent(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	state := t.TempDir()
	victim := filepath.Join(state, "evil")
	// The agent tries the state directory, then the notes directory it is
	// allowed to write, and replies either way.
	agent := fakeAgent(t, `cat >/dev/null
(echo x > "$FAKE_VICTIM") 2>/dev/null && r=wrote || r=denied
echo n > "$GOGOL_ARTIFACT_DIR/note" && n=noted || n=refused
echo '{"result":"'$r $n'","is_error":false}'`)
	t.Setenv("FAKE_VICTIM", victim)
	o := executeReq(t, context.Background(), jsonRunner(agent), "p", nil, nil, func(r *executor.Request) {
		r.Sandbox = &executor.Sandbox{StateDir: state}
		r.NotesDir = filepath.Join(state, "notes")
		os.MkdirAll(r.NotesDir, 0o755)
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "denied noted" {
		t.Fatalf("res = %+v", o.res)
	}
	if _, err := os.Stat(victim); err == nil {
		t.Error("the agent wrote the state directory")
	}
	if !strings.Contains(o.files[KindNote], "sandbox") {
		t.Errorf("the attempt's notes do not say it was sandboxed: %q", o.files[KindNote])
	}
}

// A runner that confines itself is not wrapped, and the notes say so.
func TestSandboxLeavesSelfConfiningRunnerAlone(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null
(echo x > "$FAKE_VICTIM") 2>/dev/null && r=wrote || r=denied
echo '{"result":"'$r'","is_error":false}'`)
	victim := filepath.Join(t.TempDir(), "evil")
	t.Setenv("FAKE_VICTIM", victim)
	y := `name: own
prompt_via: stdin
custom_program: true
command: [` + agent + `, "{@mode}"]
output: {format: json, text: result, session: session_id, error: is_error}
permission_modes: [read-only]
options:
  permission_mode: [--mode, "{permission_mode}"]
own_sandbox: true
`
	// Not "{@mode}": the splice name is the capability's.
	y = strings.Replace(y, `"{@mode}"`, `"{@permission_mode}"`, 1)
	o := executeReq(t, context.Background(), y, "p", map[string]string{workflow.ConfigPermissionMode: "read-only"}, nil,
		func(r *executor.Request) { r.Sandbox = &executor.Sandbox{StateDir: filepath.Dir(victim)} })
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "wrote" {
		t.Fatalf("res = %+v", o.res)
	}
	if n := o.files[KindNote]; !strings.Contains(n, "confines itself") || !strings.Contains(n, "read-only") {
		t.Errorf("notes = %q", n)
	}
}

// An attempt that is rollback-eligible because its runner confines itself
// says in its notes that this confinement is trusted, not checked.
func TestTrustedOwnSandboxNote(t *testing.T) {
	agent := fakeAgent(t, `cat >/dev/null; echo '{"result":"ok","is_error":false}'`)
	o := executeReq(t, context.Background(), jsonRunner(agent), "p", nil, nil,
		func(r *executor.Request) { r.Agent.TrustedOwnSandbox = true })
	if o.res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("res = %+v", o.res)
	}
	if n := o.files[KindNote]; !strings.Contains(n, "rollback-eligible on that trust") || !strings.Contains(n, "does not check") {
		t.Errorf("notes = %q", n)
	}
}

// If the sandbox cannot be set up the agent does not run.
func TestSandboxFailureIsInfraError(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	agent := fakeAgent(t, `touch `+ran+`; echo '{"result":"x","is_error":false}'`)
	o := executeReq(t, context.Background(), jsonRunner(agent), "p", nil, nil, func(r *executor.Request) {
		r.Sandbox = &executor.Sandbox{StateDir: "relative/state"}
	})
	if o.res.Outcome != executor.OutcomeInfraError {
		t.Fatalf("res = %+v", o.res)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the agent ran although the sandbox could not be set up")
	}
}

// A review request sends the reviewer's prompt and gogol's block
// to a fresh session: no resume, no feedback, no inputs, and no notes
// directory in its environment.
func TestReviewRequest(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo "$@" > "$PWD/args"; echo "[$GOGOL_ARTIFACT_DIR]" > "$PWD/notes"; echo '{"result":"ok","session_id":"r1"}'`)
	cfg := map[string]string{workflow.ConfigAllowedTools: "Read", workflow.ConfigModel: "other"}
	o := executeReq(t, context.Background(), resumeRunner(agent), "Review the change.", cfg, nil, func(r *executor.Request) {
		r.Iteration, r.Agent.Review = 2, "--- gogol: review facts ---\nbody\n--- end of gogol block ---\n"
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.SessionID != "r1" {
		t.Fatalf("res = %+v", o.res)
	}
	args, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "args"))
	stdin, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
	notes, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "notes"))
	if got := strings.TrimSpace(string(args)); got != "--allowedTools Read --model other" {
		t.Errorf("args = %q", got)
	}
	want := "Review the change.\n\n--- gogol: review facts ---\nbody\n--- end of gogol block ---\n"
	if string(stdin) != want || o.files[KindPrompt] != want {
		t.Errorf("stdin = %q, want %q", stdin, want)
	}
	if strings.TrimSpace(string(notes)) != "[]" {
		t.Errorf("the reviewer got a notes directory: %q", notes)
	}
}

// A sandboxed reviewer cannot write its working directory.
func TestSandboxedReviewerCannotWrite(t *testing.T) {
	if err := sandbox.Check(); err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	agent := fakeAgent(t, `cat >/dev/null
(echo x > "$PWD/edit.txt") 2>/dev/null && r=wrote || r=denied
echo '{"result":"'$r'","is_error":false}'`)
	state := t.TempDir()
	o := executeReq(t, context.Background(), jsonRunner(agent), "p", nil, nil, func(r *executor.Request) {
		r.Agent.Review = "block"
		r.Sandbox = &executor.Sandbox{StateDir: state, ReadOnlyWorkDir: true}
	})
	if o.res.Outcome != executor.OutcomeSucceeded || o.res.Agent.Reply != "denied" {
		t.Fatalf("res = %+v", o.res)
	}
	if !strings.Contains(o.files[KindNote], "sandbox") {
		t.Errorf("notes = %q", o.files[KindNote])
	}
}

// The earlier-attempts block goes last in a fresh session: prompt,
// inputs block, block; prompt.md holds exactly what was sent. A continued
// session and a review ignore it.
func TestHistoryAppendedToFreshSession(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo "$@" > "$PWD/args"; echo '{"result":"ok","session_id":"s9"}'`)
	const hist = "--- gogol: earlier attempts of this task ---\nfacts\n--- end of gogol block ---\n"
	plan := inputFile(t, "plan", []byte("step one\n"))
	cases := []struct {
		name   string
		cfg    map[string]string
		adjust func(*executor.Request)
		want   string
	}{
		{"fresh with inputs", nil, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.History, r.Inputs = 2, 2, hist, []executor.Input{plan}
		}, "Implement it.\n\n" + InputsBlock([]executor.Input{plan}) + "\n\n" + hist},
		{"fresh without a session to continue", map[string]string{runner.ConfigFollowupPrompt: "Fix what failed."}, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.History = 2, 2, hist
		}, "Implement it.\n\n" + hist},
		{"continued", map[string]string{runner.ConfigFollowupPrompt: "Fix what failed."}, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.History = 2, 2, "s1", "--- gogol: why ---\n", hist
		}, "Fix what failed.\n\n--- gogol: why ---\n"},
		{"review", nil, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.Review, r.Agent.History = 2, 2, "--- gogol: review facts ---\n", hist
		}, "Implement it.\n\n--- gogol: review facts ---\n"},
		{"first attempt", nil, nil, "Implement it."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := executeReq(t, context.Background(), resumeRunner(agent), "Implement it.", c.cfg, nil, c.adjust)
			stdin, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
			if string(stdin) != c.want || o.files[KindPrompt] != c.want {
				t.Errorf("stdin = %q\nprompt.md = %q\nwant %q", stdin, o.files[KindPrompt], c.want)
			}
		})
	}
}

// The operator decisions block goes after the inputs and before
// the earlier-attempts block in a fresh session, and after the feedback in
// a continued one; prompt.md holds exactly what was sent. A review ignores
// it.
func TestDecisionsBlockPlacement(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo "$@" > "$PWD/args"; echo '{"result":"ok","session_id":"s9"}'`)
	const hist = "--- gogol: earlier attempts of this task ---\nfacts\n--- end of gogol block ---\n"
	const dec = "--- gogol: operator decisions for this task ---\nrejected a1.1: x\n  answer: y\n--- end of operator decisions ---\n"
	plan := inputFile(t, "plan", []byte("step one\n"))
	follow := map[string]string{runner.ConfigFollowupPrompt: "Fix what failed."}
	cases := []struct {
		name   string
		cfg    map[string]string
		adjust func(*executor.Request)
		want   string
	}{
		{"fresh with inputs and history", nil, func(r *executor.Request) {
			r.Attempt, r.Agent.Decisions, r.Agent.History, r.Inputs = 2, dec, hist, []executor.Input{plan}
		}, "Implement it.\n\n" + InputsBlock([]executor.Input{plan}) + "\n\n" + dec + "\n\n" + hist},
		{"fresh without inputs", nil, func(r *executor.Request) {
			r.Attempt, r.Agent.Decisions, r.Agent.History = 2, dec, hist
		}, "Implement it.\n\n" + dec + "\n\n" + hist},
		{"fresh without a session to continue", follow, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.Decisions = 2, 2, dec
		}, "Implement it.\n\n" + dec},
		{"continued", follow, func(r *executor.Request) {
			r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback, r.Agent.Decisions, r.Agent.History = 2, 2, "s1", "--- gogol: why ---\n", dec, hist
		}, "Fix what failed.\n\n--- gogol: why ---\n\n\n" + dec},
		{"review", nil, func(r *executor.Request) {
			r.Attempt, r.Agent.Review, r.Agent.Decisions = 2, "--- gogol: review facts ---\n", dec
		}, "Implement it.\n\n--- gogol: review facts ---\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := executeReq(t, context.Background(), resumeRunner(agent), "Implement it.", c.cfg, nil, c.adjust)
			stdin, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
			if string(stdin) != c.want || o.files[KindPrompt] != c.want {
				t.Errorf("stdin = %q\nprompt.md = %q\nwant %q", stdin, o.files[KindPrompt], c.want)
			}
		})
	}
}
