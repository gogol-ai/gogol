//go:build unix

package cli_test

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/serve"
)

// Decisions through the API, with the real gogol resume.

type opAnswer struct {
	Error         string `json:"error"`
	Message       string `json:"message"`
	Operation     string `json:"operation"`
	DecisionState string `json:"decision_state"`
	RefusalReason string `json:"refusal_reason"`
	JournalSeq    int64  `json:"journal_seq"`
	JournalHead   string `json:"journal_head"`
	ProcessState  string `json:"process_state"`
	ExitCode      *int   `json:"exit_code"`
}

func (s *served) resume(t *testing.T, run, key, body string) (int, opAnswer) {
	t.Helper()
	req, _ := http.NewRequest("POST", s.base+"/api/v1/runs/"+run+"/resume", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Idempotency-Key", key)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var a opAnswer
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatalf("answer %d: %s", resp.StatusCode, b)
	}
	return resp.StatusCode, a
}

// shownHead is the journal head the run's status shows.
func (s *served) shownHead(t *testing.T, run string) string {
	t.Helper()
	b, code := s.get(t, "/api/v1/runs/"+run)
	var st struct {
		Journal struct {
			Head string `json:"head"`
		} `json:"journal"`
	}
	if code != 200 || json.Unmarshal([]byte(b), &st) != nil || st.Journal.Head == "" {
		t.Fatalf("status %d: %s", code, b)
	}
	return st.Journal.Head
}

func decision(head, extra string) string {
	return `{"expected_journal_head":"` + head + `",` + extra + `}`
}

func waitStatus(t *testing.T, dir, state, id, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
		if regexp.MustCompile(`Status:\s+` + want).MatchString(out) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run is not %s:\n%s", want, out)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestServeApproveThenStale(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	s := startServe(t, dir, "--state-dir", state)
	head := s.shownHead(t, id)
	code, first := s.resume(t, id, "approve-1", decision(head, `"approve":["review"],"reason":"checked by hand"`))
	seq, hash := eventOf(t, state, id, "task.approved")
	if code != 202 || first.DecisionState != "accepted" || first.JournalSeq != seq || first.JournalHead != hash || first.Operation == "" {
		t.Fatalf("%d %+v; task.approved is %d %s", code, first, seq, hash)
	}
	waitStatus(t, dir, state, id, "succeeded")

	// The page still shows the old state: refused, nothing written.
	before := journalOf(t, state, id)
	code, a := s.resume(t, id, "approve-2", decision(head, `"approve":["review"]`))
	if code != 409 || a.Error != "stale_state" || a.DecisionState != "refused" || a.JournalHead != before.head {
		t.Errorf("%d %+v", code, a)
	}
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
	// The first answer again for the first key, nothing started.
	if code, again := s.resume(t, id, "approve-1", decision(head, `"approve":["review"],"reason":"checked by hand"`)); code != 202 || again.Operation != first.Operation || again.JournalSeq != seq {
		t.Errorf("repeated: %d %+v", code, again)
	}
	if out, _, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Errorf("journal: %d\n%s", code, out)
	}
}

func TestServeRefusedAndOwned(t *testing.T) {
	t.Parallel()
	dir, state, id := waitingRun(t)
	s := startServe(t, dir, "--state-dir", state)
	head := s.shownHead(t, id)
	before := journalOf(t, state, id)

	code, a := s.resume(t, id, "k1", decision(head, `"approve":["after"]`))
	if code != 409 || a.Error != "resume_refused" || a.DecisionState != "refused" || !strings.Contains(a.Message, "after") {
		t.Errorf("does not fit: %d %+v", code, a)
	}
	code, a = s.resume(t, "20200101-000000-aaaaaa", "k2", decision(head, `"approve":["review"]`))
	if code != 404 || a.Error != "run_not_found" {
		t.Errorf("unknown run: %d %+v", code, a)
	}
	// Another process holds the run, as a resume typed in a terminal just
	// before would.
	release := holdLock(t, filepath.Join(state, "runs", id, "owner.lock"))
	code, a = s.resume(t, id, "k3", decision(head, `"approve":["review"]`))
	release()
	if code != 409 || a.Error != "run_owned" || a.DecisionState != "refused" {
		t.Errorf("owned: %d %+v", code, a)
	}
	if after := journalOf(t, state, id); after != before {
		t.Errorf("journal %+v, was %+v", after, before)
	}
	// Read-only: refused before anything starts.
	s.stop(t)
	ro := startServe(t, dir, "--state-dir", state, "--read-only")
	if code, a := ro.resume(t, id, "k4", decision(head, `"approve":["review"]`)); code != 403 || a.Error != "read_only" {
		t.Errorf("read-only: %d %+v", code, a)
	}
	if _, err := os.Stat(filepath.Join(state, "serve", "ops", serve.OpID("k4"))); err == nil {
		t.Error("the read-only server reserved the key")
	}
}

// The resume the server started outlives it.
func TestServeStopLeavesResumeRunning(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, `
version: v1
name: waits
tasks:
  - {id: review, executor: agent, runner: fake, prompt: prompts/do.md}
  - {id: after, executor: shell, depends_on: [review], command: "while [ ! -f go ]; do sleep 0.05; done"}
`)
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	s := startServe(t, dir, "--state-dir", state)
	code, a := s.resume(t, id, "k", decision(s.shownHead(t, id), `"approve":["review"]`))
	if code != 202 || a.DecisionState != "accepted" {
		t.Fatalf("%d %+v", code, a)
	}
	if c := s.stop(t); c != 0 {
		t.Fatalf("serve exited %d", c)
	}
	var p struct {
		PID int `json:"pid"`
	}
	b, _ := os.ReadFile(filepath.Join(state, "serve", "ops", a.Operation, "pid"))
	if json.Unmarshal(b, &p) != nil || p.PID <= 1 || syscall.Kill(p.PID, 0) != nil {
		t.Fatalf("the resume is not running after the server stopped: %s", b)
	}
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	waitStatus(t, dir, state, id, "succeeded")
}

// A server killed around a launch: before the request was stored, the
// reservation is taken over; after, nothing is started again.
func TestServeKilledAroundALaunch(t *testing.T) {
	t.Parallel()
	hooked := hookedBinary(t)
	dir, state, id := waitingRun(t)
	body := func(head string) string { return decision(head, `"approve":["review"]`) }
	post := func(s *served, key, head string) error {
		req, _ := http.NewRequest("POST", s.base+"/api/v1/runs/"+id+"/resume", strings.NewReader(body(head)))
		req.Header.Set("Authorization", "Bearer "+s.token)
		req.Header.Set("Idempotency-Key", key)
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	head := journalOf(t, state, id).head

	// Killed after the request was stored, before the child started.
	s := startServeWith(t, hooked, []string{"GOGOL_TEST_HOOK=serve:stored=kill"}, dir, "--state-dir", state)
	if err := post(s, "stored", head); err == nil {
		t.Fatal("the server answered")
	}
	s.died()
	s = startServe(t, dir, "--state-dir", state)
	code, a := s.resume(t, id, "stored", body(head))
	if code != 500 || a.Error != "resume_outcome_unknown" || a.DecisionState != "unknown" || a.ProcessState != "unknown" {
		t.Errorf("%d %+v", code, a)
	}
	if out, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(out, "needs_human") {
		t.Errorf("a resume ran:\n%s", out)
	}
	s.stop(t)

	// Killed after the reservation, before the request was stored.
	s = startServeWith(t, hooked, []string{"GOGOL_TEST_HOOK=serve:reserved=kill"}, dir, "--state-dir", state)
	if err := post(s, "reserved", head); err == nil {
		t.Fatal("the server answered")
	}
	s.died()
	s = startServe(t, dir, "--state-dir", state)
	code, a = s.resume(t, id, "reserved", body(head))
	if code != 202 || a.DecisionState != "accepted" {
		t.Fatalf("%d %+v", code, a)
	}
	waitStatus(t, dir, state, id, "succeeded")
	if n := approvals(t, state, id); n != 1 {
		t.Errorf("%d approvals", n)
	}
}

// died waits for a killed server, leaving its end for the cleanup.
func (s *served) died() {
	err := <-s.done
	s.done <- err
}

// approvals counts the run's task.approved events.
func approvals(t *testing.T, state, id string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(state, "state.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM execution_events WHERE run_id = ? AND type = 'task.approved'`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
