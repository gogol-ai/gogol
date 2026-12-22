//go:build unix

package cli_test

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// served is a running gogol serve.
type served struct {
	base, token string
	cmd         *exec.Cmd
	stdout      *bytes.Buffer
	stderr      *bytes.Buffer
	done        chan error
}

// startServe starts gogol serve and waits for the URL it prints.
func startServe(t *testing.T, dir string, args ...string) *served {
	t.Helper()
	return startServeWith(t, binary, nil, dir, args...)
}

// startServeWith starts gogol serve from the binary bin with env added to
// the environment.
func startServeWith(t *testing.T, bin string, env []string, dir string, args ...string) *served {
	t.Helper()
	cmd := command(t, bin, append([]string{"serve"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(childEnv(t), env...)
	pr, pw := io.Pipe()
	s := &served{cmd: cmd, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, done: make(chan error, 1)}
	cmd.Stdout = io.MultiWriter(pw, s.stdout)
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { s.done <- cmd.Wait(); pw.Close() }()
	urls := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			if u, ok := strings.CutPrefix(sc.Text(), "Open "); ok {
				urls <- u
			}
		}
		io.Copy(io.Discard, pr)
	}()
	select {
	case u := <-urls:
		s.base, s.token, _ = strings.Cut(u, "/#token=")
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		<-s.done // the output is complete once the process is waited for
		t.Fatalf("serve printed no URL:\n%s\n%s", s.stdout, s.stderr)
	case <-s.done:
		t.Fatalf("serve exited before printing a URL:\n%s\n%s", s.stdout, s.stderr)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-s.done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})
	return s
}

// stop sends SIGTERM and returns the exit code.
func (s *served) stop(t *testing.T) int {
	t.Helper()
	s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
	return s.cmd.ProcessState.ExitCode()
}

func (s *served) get(t *testing.T, path string) (string, int) {
	t.Helper()
	req, _ := http.NewRequest("GET", s.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.StatusCode
}

func TestServeRefusesNonLoopback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.0.2.1:80"} {
		out, errOut, code := gogol(t, dir, "serve", "--addr", addr, "--state-dir", filepath.Join(dir, "state"))
		if code != 2 || out != "" || !strings.Contains(errOut, "loopback") || !strings.Contains(errOut, "ssh -L") {
			t.Errorf("%s: %d %q %q", addr, code, out, errOut)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
		t.Errorf("a refused serve made the state directory: %v", err)
	}
}

func TestServeWithoutState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	s := startServe(t, dir, "--state-dir", state)
	if b, code := s.get(t, "/api/v1/runs"); code != 200 || b != "{\"schema_version\":1,\"runs\":[]}\n" {
		t.Errorf("%d %s", code, b)
	}
	if _, code := s.get(t, "/api/v1/runs/20260101-000000-abcdef"); code != 404 {
		t.Errorf("unknown run: %d", code)
	}
	if _, err := os.Stat(filepath.Join(state, "state.db")); !os.IsNotExist(err) {
		t.Errorf("serve created a database: %v", err)
	}
	if fi, err := os.Stat(state); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state directory: %v %v", fi, err)
	}
	// A run started meanwhile appears without restarting the server.
	wf := writeWF(t, dir, "version: v1\nname: later\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	if out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state); code != 0 {
		t.Fatalf("run: %d %s %s", code, out, errOut)
	}
	if b, _ := s.get(t, "/api/v1/runs"); !strings.Contains(b, `"workflow":"later"`) {
		t.Errorf("run not listed: %s", b)
	}
	if code := s.stop(t); code != 0 || !strings.Contains(s.stdout.String(), "Stopped serving") {
		t.Errorf("stop: %d\n%s\n%s", code, s.stdout, s.stderr)
	}
	if _, err := os.Stat(filepath.Join(state, "serve.json")); !os.IsNotExist(err) {
		t.Errorf("server file left: %v", err)
	}
}

func TestServeSchemaMismatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	gogol(t, dir, "run", wf, "--state-dir", state)
	db, err := sql.Open("sqlite", filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = (SELECT MAX(version) FROM schema_migrations)`); err != nil {
		t.Fatal(err)
	}
	db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	db.Close()
	before, _ := os.ReadFile(filepath.Join(state, "state.db"))
	out, errOut, code := gogol(t, dir, "serve", "--state-dir", state)
	if code != 2 || out != "" || !strings.Contains(errOut, "older than this gogol uses") || !strings.Contains(errOut, "gogol list") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if after, _ := os.ReadFile(filepath.Join(state, "state.db")); !bytes.Equal(before, after) {
		t.Error("the database changed")
	}
}

func TestServeMatchesCLI(t *testing.T) {
	t.Parallel()
	dir, wf, state := landProject(t, true)
	out, _, _ := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	id := landRunID(t, out)
	gogol(t, dir, "land", id, "--state-dir", state)
	bad := writeWF(t, dir, "version: v1\nname: bad\ntasks:\n  - {id: a, executor: shell, command: \"echo out; echo err >&2; false\"}\n  - {id: b, executor: shell, command: \"true\", depends_on: [a]}\n")
	out, _, _ = gogol(t, dir, "run", bad, "--state-dir", state)
	failed := landRunID(t, out)

	s := startServe(t, dir, "--state-dir", state)
	for path, args := range map[string][]string{
		"/api/v1/runs":                       {"list", "--json"},
		"/api/v1/runs?status=failed":         {"list", "--json", "--status", "failed"},
		"/api/v1/runs/" + id:                 {"status", id, "--json"},
		"/api/v1/runs/" + failed:             {"status", failed, "--json"},
		"/api/v1/runs/" + failed + "/report": {"report", failed},
	} {
		want, _, _ := gogol(t, dir, append(args, "--state-dir", state)...)
		if got, code := s.get(t, path); code != 200 || got != want {
			t.Errorf("%s: %d\n got %s\nwant %s", path, code, got, want)
		}
	}
	if b, code := s.get(t, "/api/v1/runs/"+failed+"/tasks/a/attempts/1/logs/stderr"); code != 200 || b != "err\n" {
		t.Errorf("stderr log: %d %q", code, b)
	}
	if b, code := s.get(t, "/api/v1/runs/"+failed+"/journal"); code != 200 || !strings.Contains(b, `"head":"`) {
		t.Errorf("journal: %d %s", code, b)
	}
	if _, code := s.get(t, "/api/v1/runs?status=done"); code != 400 {
		t.Errorf("unknown status: %d", code)
	}
	// One server per state directory.
	out, errOut, code := gogol(t, dir, "serve", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, strings.TrimPrefix(s.base, "http://")) {
		t.Errorf("second server: %d %q %q", code, out, errOut)
	}
}

// TestServeStatusCost: the run object carries the cost, the tokens, the
// run budget, the worktree and the review that gogol report shows, with the
// report's own lines, and the review's logs are served.
func TestServeStatusCost(t *testing.T) {
	t.Parallel()
	dir, _, state, _ := reviewProject(t, true)
	// The reviewer takes a spend cap, as the run budget needs.
	rev, err := os.ReadFile(filepath.Join(dir, "runners", "rev.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(rev), `"{@permission_mode}"]`, `"{@permission_mode}", "{@budget}"]`, 1)
	text = strings.Replace(text, "options:\n", "options:\n  budget: [--max-budget-usd, \"{budget}\"]\n", 1)
	if err := os.WriteFile(filepath.Join(dir, "runners", "rev.yaml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	wf := writeWF(t, dir, `
version: v1
name: reviewed
execution: {max_spend_usd: 10, max_agent_runs: 20}
tasks:
  - id: implement
    executor: agent
    runner: fake
    prompt: prompts/do.md
    max_budget_usd: 2
    checks: [{name: build, command: "true"}]
    review:
      runner: rev
      prompt: prompts/review.md
      model: m2
      permission_mode: look
      max_budget_usd: 1
  - {id: after, executor: shell, command: "true", depends_on: [implement]}
`)
	// A worktree is made from a commit.
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("state/\nxdg/\n"), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	out, errOut, code := gogol(t, dir, "run", wf, "--worktree", "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	report, _, _ := gogol(t, dir, "report", id, "--state-dir", state)
	report = strings.ReplaceAll(report, "\\", "") // the report escapes Markdown

	s := startServe(t, dir, "--state-dir", state)
	b, code := s.get(t, "/api/v1/runs/"+id)
	var st struct {
		Worktree *struct {
			Path, Branch string
			BaseCommit   string `json:"base_commit"`
		} `json:"worktree"`
		Cost *struct {
			USD    float64 `json:"usd"`
			Text   string  `json:"text"`
			Tokens string  `json:"tokens"`
		} `json:"cost"`
		Budget *struct {
			LimitUSD       float64 `json:"limit_usd"`
			SpentUSD       float64 `json:"spent_usd"`
			LimitAgentRuns int     `json:"limit_agent_runs"`
			AgentRuns      int     `json:"agent_runs"`
			Text           string  `json:"text"`
		} `json:"budget"`
		Tasks []struct {
			ID          string `json:"id"`
			Cost        string `json:"cost"`
			LastAttempt struct {
				Review *struct {
					Runner, Model, Verdict string
				} `json:"review"`
			} `json:"last_attempt"`
		} `json:"tasks"`
	}
	if code != 200 || json.Unmarshal([]byte(b), &st) != nil {
		t.Fatalf("status: %d %s", code, b)
	}
	if st.Worktree == nil || !strings.Contains(report, "**Branch:** `"+st.Worktree.Branch+"`") ||
		!strings.Contains(report, "**Base commit:** `"+st.Worktree.BaseCommit+"`") || !strings.Contains(st.Worktree.Path, id) {
		t.Errorf("worktree %+v, report:\n%s", st.Worktree, report)
	}
	if st.Cost == nil || st.Cost.USD != 0.75 || !strings.Contains(report, "**Total:** "+st.Cost.Text+"\n") ||
		(st.Cost.Tokens != "" && !strings.Contains(report, "**Tokens:** "+st.Cost.Tokens+"\n")) {
		t.Errorf("cost %+v, report:\n%s", st.Cost, report)
	}
	if bu := st.Budget; bu == nil || bu.LimitUSD != 10 || bu.SpentUSD != 0.75 || bu.LimitAgentRuns != 20 || bu.AgentRuns != 2 ||
		!strings.Contains(report, "**Budget:** "+bu.Text+"\n") {
		t.Errorf("budget %+v, report:\n%s", st.Budget, report)
	}
	impl, after := st.Tasks[0], st.Tasks[1]
	if impl.ID != "implement" || impl.Cost != "$0.50+$0.25" || !strings.Contains(report, "| "+impl.Cost+" |") || after.Cost != "" {
		t.Errorf("task costs: %+v %+v", impl, after)
	}
	if r := impl.LastAttempt.Review; r == nil || r.Runner != "rev" || r.Model != "m2" || r.Verdict != "pass" {
		t.Errorf("review: %+v", r)
	}
	if b, code := s.get(t, "/api/v1/runs/"+id+"/tasks/implement/attempts/1/logs/review/stdout"); code != 200 || !strings.Contains(b, "rev-1") {
		t.Errorf("review log: %d %q", code, b)
	}
	// A run without an agent task, a worktree or limits has none of them.
	plain := writeWF(t, dir, "version: v1\nname: plain\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ = gogol(t, dir, "run", plain, "--state-dir", state)
	if b, _ := s.get(t, "/api/v1/runs/"+landRunID(t, out)); strings.Contains(b, `"cost"`) || strings.Contains(b, `"budget"`) || strings.Contains(b, `"worktree"`) || strings.Contains(b, `"review"`) {
		t.Errorf("optional fields on a plain run: %s", b)
	}
}

// TestServeGraph: the graph of a run is its stored workflow's, in the order
// and with the rules gogol graph prints for the workflow file.
func TestServeGraph(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: plan
execution:
  max_parallel: 2
tasks:
  - {id: final-check, executor: shell, command: "true", depends_on: [group-a, group-b]}
  - {id: group-b, executor: shell, command: "true", depends_on: [prepare]}
  - {id: prepare, executor: shell, command: "true"}
  - {id: group-a, executor: shell, command: "true", depends_on: [prepare], trigger_rule: all_done}
  - {id: teardown, executor: shell, command: "true", depends_on: [final-check], always_run: true}
`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := landRunID(t, out)
	text, _, code := gogol(t, dir, "graph", wf)
	if code != 0 {
		t.Fatalf("graph: %d %s", code, text)
	}
	s := startServe(t, dir, "--state-dir", state)
	b, code := s.get(t, "/api/v1/runs/"+id+"/graph")
	var g struct {
		Workflow    string `json:"workflow"`
		MaxParallel int    `json:"max_parallel"`
		Tasks       []struct {
			ID        string   `json:"id"`
			DependsOn []string `json:"depends_on"`
			Trigger   string   `json:"trigger"`
			AlwaysRun bool     `json:"always_run"`
		} `json:"tasks"`
	}
	if code != 200 || json.Unmarshal([]byte(b), &g) != nil {
		t.Fatalf("graph: %d %s", code, b)
	}
	// The table gogol graph prints, rebuilt from the API's answer.
	lines := strings.Split(strings.TrimSpace(text), "\n")
	want := lines[3:]
	if lines[0] != fmt.Sprintf("Workflow %q: %d tasks, max_parallel %d", g.Workflow, len(g.Tasks), g.MaxParallel) || len(want) != len(g.Tasks) {
		t.Fatalf("header or count differ:\n%s\n%s", text, b)
	}
	for i, task := range g.Tasks {
		deps := "-"
		if len(task.DependsOn) > 0 {
			deps = strings.Join(task.DependsOn, ", ")
		}
		rule := task.Trigger
		if task.AlwaysRun {
			rule += " (always_run)"
		}
		if got := strings.Fields(strings.ReplaceAll(want[i], ",", "")); strings.Join(got, " ") != strings.Join(append(append([]string{task.ID}, strings.Fields(strings.ReplaceAll(deps, ",", ""))...), strings.Fields(rule)...), " ") {
			t.Errorf("row %d: gogol graph %q, API %+v", i, want[i], task)
		}
	}
	if _, code := s.get(t, "/api/v1/runs/20260101-000000-abcdef/graph"); code != 404 {
		t.Errorf("unknown run: %d", code)
	}
}

// TestServeJournalVerify: the chain check of the API says what gogol
// journal says, and names the first event that breaks the chain.
func TestServeJournalVerify(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: chain\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n  - {id: b, executor: shell, command: \"true\", depends_on: [a]}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := landRunID(t, out)
	s := startServe(t, dir, "--state-dir", state)

	type verification struct {
		Head         string `json:"head"`
		Verification *struct {
			Verified bool   `json:"verified"`
			Events   int    `json:"events"`
			Head     string `json:"head"`
			Break    *struct {
				Seq  int64  `json:"seq"`
				Type string `json:"type"`
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"break"`
		} `json:"verification"`
	}
	get := func(path string) verification {
		t.Helper()
		b, code := s.get(t, path)
		var v verification
		if code != 200 || json.Unmarshal([]byte(b), &v) != nil {
			t.Fatalf("%s: %d %s", path, code, b)
		}
		return v
	}
	if v := get("/api/v1/runs/" + id + "/journal"); v.Verification != nil {
		t.Errorf("verified without verify=1: %+v", v.Verification)
	}
	v := get("/api/v1/runs/" + id + "/journal?verify=1")
	cli, _, code := gogol(t, dir, "journal", id, "--state-dir", state)
	if code != 0 || v.Verification == nil || !v.Verification.Verified || v.Verification.Head != v.Head ||
		!strings.Contains(cli, fmt.Sprintf("ok: %d events, head %s", v.Verification.Events, v.Verification.Head)) {
		t.Fatalf("intact chain: %+v\ngogol journal: %s", v.Verification, cli)
	}
	if _, code := s.get(t, "/api/v1/runs/"+id+"/journal?verify=yes"); code != 400 {
		t.Errorf("verify=yes: %d", code)
	}

	db, err := sql.Open("sqlite", filepath.Join(state, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var edited int64
	if err := db.QueryRow(`SELECT seq FROM execution_events WHERE run_id = ? AND type = 'task.succeeded' ORDER BY seq LIMIT 1`, id).Scan(&edited); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE execution_events SET payload = replace(payload, '"attempt":1', '"attempt":2') WHERE seq = ?`, edited); err != nil {
		t.Fatal(err)
	}
	cli, _, code = gogol(t, dir, "journal", id, "--state-dir", state)
	v = get("/api/v1/runs/" + id + "/journal?verify=1")
	b := v.Verification
	if code != 1 || b == nil || b.Verified || b.Head != "" || b.Break == nil || b.Break.Seq != edited ||
		b.Break.Type != "task.succeeded" || b.Break.Kind != "content" || cli != "broken at "+b.Break.Text+"\n" {
		t.Fatalf("tampered event %d: %+v %+v\ngogol journal: %d %s", edited, b, b.Break, code, cli)
	}
}

// streamUntil reads a run's event stream until match accepts a message or
// the timeout passes.
func streamUntil(t *testing.T, s *served, run string, timeout time.Duration, match func(event, data string) bool) bool {
	t.Helper()
	req, _ := http.NewRequest("GET", s.base+"/api/v1/runs/"+run+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+s.token)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	var event string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return false
		}
		line = strings.TrimSuffix(line, "\n")
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			event = v
		}
		if v, ok := strings.CutPrefix(line, "data: "); ok && match(event, v) {
			return true
		}
	}
}

func TestServeStreamsAnotherProcess(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: waits
tasks:
  - {id: gate, executor: shell, command: "while [ ! -f go ]; do sleep 0.05; done"}
  - {id: implement, executor: agent, runner: fake, prompt: prompts/do.md, depends_on: [gate]}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	const id = "20260101-000000-abc123"
	run := command(t, binary, "run", wf, "--state-dir", state, "--run-id", id)
	run.Dir = dir
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	defer run.Process.Kill()
	waitFile(t, filepath.Join(state, "state.db"))
	s := startServe(t, dir, "--state-dir", state)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, code := s.get(t, "/api/v1/runs/"+id); code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run did not appear")
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := make(chan [2]bool, 1)
	go func() {
		var sawEvent, sawStatus bool
		streamUntil(t, s, id, 20*time.Second, func(event, data string) bool {
			sawEvent = sawEvent || event == "journal" && strings.Contains(data, `"type":"task.needs_human"`)
			sawStatus = sawStatus || event == "status" && strings.Contains(data, `"state":"needs_human"`)
			return sawEvent && sawStatus
		})
		got <- [2]bool{sawEvent, sawStatus}
	}()
	time.Sleep(300 * time.Millisecond)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	if r := <-got; !r[0] || !r[1] {
		t.Fatalf("event %v, status %v", r[0], r[1])
	}
	run.Wait()
}

func TestServeSeesDeadOrchestrator(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: hang\ntasks:\n  - {id: a, executor: shell, command: \"touch started; sleep 60\"}\n")
	const id = "20260101-000000-def456"
	run := command(t, binary, "run", wf, "--state-dir", state, "--run-id", id)
	run.Dir = dir
	run.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-run.Process.Pid, syscall.SIGKILL)
	waitFile(t, filepath.Join(dir, "started"))
	s := startServe(t, dir, "--state-dir", state)
	if b, _ := s.get(t, "/api/v1/runs/"+id); !strings.Contains(b, `"orchestrator_active":true`) {
		t.Fatalf("not active: %s", b)
	}
	got := make(chan bool, 1)
	go func() {
		got <- streamUntil(t, s, id, 15*time.Second, func(event, data string) bool {
			return event == "status" && strings.Contains(data, `"orchestrator_active":false`)
		})
	}()
	time.Sleep(300 * time.Millisecond)
	killed := time.Now()
	run.Process.Kill() // the orchestrator only: no event is written
	run.Wait()
	if !<-got {
		t.Fatal("the stream never said the orchestrator is gone")
	}
	if d := time.Since(killed); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestServeIgnoredByOtherCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: x\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n")
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := landRunID(t, out)
	// What a server leaves when it is killed: its files and an operation.
	os.WriteFile(filepath.Join(state, "serve.json"), []byte(`{"pid":1}`), 0o600)
	os.WriteFile(filepath.Join(state, "serve.lock"), nil, 0o600)
	os.MkdirAll(filepath.Join(state, "serve", "ops", "x"), 0o700)
	for _, args := range [][]string{{"list"}, {"list", "--json"}, {"prune"}, {"prune", id, "--apply"}, {"status", id}, {"doctor", wf, "--no-worktree"}} {
		out, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...)
		if code != 0 || strings.Contains(out+errOut, "serve") {
			t.Errorf("%v: %d\n%s%s", args, code, out, errOut)
		}
	}
	for _, f := range []string{"serve.json", "serve.lock", "serve/ops/x"} {
		if _, err := os.Stat(filepath.Join(state, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// browser finds a Chrome or Chromium for headless tests: GOGOL_TEST_BROWSER,
// then the usual names.
func browser(t *testing.T) string {
	if b := browserPath(); b != "" {
		return b
	}
	t.Skip("no headless browser (set GOGOL_TEST_BROWSER)")
	return ""
}

// browserPath is a Chrome or Chromium to run headless, "" if none.
func browserPath() string {
	if b := os.Getenv("GOGOL_TEST_BROWSER"); b != "" {
		return b
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	for _, p := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// consoleDOM opens a page of the console in a headless browser and returns
// the document as the page's script left it. A browser that cannot start its
// own sandbox (a Linux machine that keeps unprivileged user namespaces from
// it, as hosted CI runners do) is started again without it: the page comes
// from this test's own server.
func consoleDOM(t *testing.T, chrome string, s *served, page string) string {
	t.Helper()
	dom, stderr, err := dumpDOM(t, chrome, s, page)
	if err != nil && strings.Contains(stderr, "No usable sandbox") {
		dom, stderr, err = dumpDOM(t, chrome, s, page, "--no-sandbox")
	}
	if err != nil {
		t.Fatalf("%s: the browser printed no complete document: %v\n%s\n%s", page, err, dom, stderr)
	}
	return dom
}

// dumpDOM runs the browser once and returns the document it printed and its
// standard error; the error is set unless the document is complete. The
// browser is stopped once it has printed the document: its own shutdown can
// hang on a loaded machine until its watchdog ends it with an error, which
// says nothing of the page.
func dumpDOM(t *testing.T, chrome string, s *served, page string, flags ...string) (string, string, error) {
	t.Helper()
	profile, err := os.MkdirTemp("", "gogol-browser-")
	if err != nil {
		t.Fatal(err)
	}
	// Not t.TempDir: a file the stopped browser left behind is no failure.
	defer os.RemoveAll(profile)
	args := append([]string{"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--user-data-dir=" + profile, "--virtual-time-budget=4000"}, flags...)
	cmd := command(t, chrome, append(args, "--dump-dom", s.base+"/#token="+s.token+"&page="+page)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A helper process that outlives the browser must not keep Wait.
	cmd.WaitDelay = 10 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stuck := time.AfterFunc(2*time.Minute, stop) // a browser that prints nothing
	var dom []byte
	buf := make([]byte, 64<<10)
	complete := false
	for !complete {
		n, err := stdout.Read(buf)
		dom = append(dom, buf[:n]...)
		complete = bytes.HasSuffix(bytes.TrimSpace(dom), []byte("</html>"))
		if err != nil {
			break
		}
	}
	if complete {
		stop()
	}
	err = cmd.Wait()
	stuck.Stop()
	if complete {
		return string(dom), stderr.String(), nil
	}
	if err == nil {
		err = errors.New("the browser exited before the document was complete")
	}
	return string(dom), stderr.String(), err
}

// TestConsoleShowsMarkupAsText opens the console's pages in a headless
// browser on a run whose output, verdict reason and report hold markup and
// script, and checks that they are shown as text and created no element.
func TestConsoleShowsMarkupAsText(t *testing.T) {
	chrome := browser(t)
	dir, wf := agentProject(t)
	state := filepath.Join(dir, "state")
	const evil = `<img src=x onerror=document.title='pwned'><script>document.title='pwned'</script>`
	raw := func(v any) string { // JSON without escaping < > &
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.Encode(v)
		return strings.TrimSpace(b.String())
	}
	body := raw("out " + evil + "\n" + raw(map[string]string{"verdict": "human", "reason": evil}))
	setenv(t, "FAKE_REPLY", body[1:len(body)-1]) // a JSON string's body

	out, errOut, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := landRunID(t, out+errOut)
	s := startServe(t, dir, "--state-dir", state)
	for _, page := range []string{"runs", "run/" + id, "run/" + id + "/report", "run/" + id + "/logs/implement/1/stdout"} {
		d := consoleDOM(t, chrome, s, page)
		if strings.Contains(d, "<title>pwned") || strings.Contains(d, "<img") || strings.Count(d, "<script") != strings.Count(d, `<script src="`) || strings.Count(d, `<script src="`) != 4 {
			t.Errorf("%s: markup was rendered:\n%s", page, d)
		}
		// The run page shows the verdict reason, the log page the output;
		// the list and the report carry neither.
		if !strings.HasSuffix(page, "/report") && page != "runs" && !strings.Contains(d, "&lt;img src=x") {
			t.Errorf("%s: the text is not shown:\n%s", page, d)
		}
	}
}
