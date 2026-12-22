//go:build unix

package serve

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/web"
)

// The resume endpoint and its operations, with a fake
// gogol that writes the acknowledgement its mode file names.

const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// fakeResume is a stand-in for gogol resume. Its mode, read from the file
// $dir/mode when it starts: accept, accept-exit1, stale, owned, bad,
// notfound, error, none (exits 1 without an acknowledgement), slow (accepts
// once $dir/go exists), hang (writes nothing until $dir/go exists, then
// exits 0), corrupt (makes its operation's request.json unreadable, then
// exits 0). Each start appends its arguments to $dir/starts.
type fakeResume struct{ dir, exe string }

func newFakeResume(t *testing.T, mode string) *fakeResume {
	t.Helper()
	f := &fakeResume{dir: t.TempDir()}
	f.exe = filepath.Join(f.dir, "gogol")
	script := `#!/bin/sh
d='` + f.dir + `'
ack=""
for a in "$@"; do case "$a" in --ack-file=*) ack="${a#--ack-file=}";; esac; done
printf '%s\n' "$*" >> "$d/starts"
mode=$(cat "$d/mode")
write() { printf '%s' "$1" > "$ack.tmp" && mv "$ack.tmp" "$ack"; }
refuse() { echo "gogol: $2" >&2; write "{\"decision\":\"refused\",\"reason\":\"$1\",\"message\":\"$2\",\"journal_seq\":3,\"journal_head\":\"` + head + `\"}"; }
case "$mode" in
accept) write '{"decision":"accepted","journal_seq":7,"journal_head":"` + head + `"}' ;;
accept-exit1) write '{"decision":"accepted","journal_seq":7,"journal_head":"` + head + `"}'; exit 1 ;;
stale) refuse stale_state "run changed"; exit 2 ;;
owned) refuse run_owned "run is being orchestrated by another process"; exit 1 ;;
bad) refuse bad_decision "invalid decision: task build is pending"; exit 2 ;;
notfound) refuse not_found "no such run"; exit 1 ;;
error) refuse error "disk full"; exit 1 ;;
none) echo "applied one of two" >&2; exit 1 ;;
slow) while [ ! -f "$d/go" ]; do sleep 0.02; done; write '{"decision":"accepted","journal_seq":7,"journal_head":"` + head + `"}' ;;
hang) while [ ! -f "$d/go" ]; do sleep 0.02; done ;;
corrupt) printf x > "$(dirname "$ack")/request.json" ;;
esac
`
	if err := os.WriteFile(f.exe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.mode(t, mode)
	return f
}

func (f *fakeResume) mode(t *testing.T, m string) {
	t.Helper()
	os.Remove(filepath.Join(f.dir, "go"))
	if err := os.WriteFile(filepath.Join(f.dir, "mode"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeResume) release() { os.WriteFile(filepath.Join(f.dir, "go"), nil, 0o644) }

func (f *fakeResume) starts() []string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "starts"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")[:strings.Count(string(b), "\n")]
}

func (s testServer) post(t *testing.T, path, key, body string) (*http.Response, Operation) {
	t.Helper()
	req, _ := http.NewRequest("POST", s.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var v Operation
	json.Unmarshal([]byte(body2(t, resp)), &v)
	return resp, v
}

func body2(t *testing.T, r *http.Response) string { return body(t, r) }

func approve(h string) string {
	return `{"expected_journal_head":"` + h + `","approve":["review"],"reason":"checked by hand"}`
}

func TestDecodeResumeRequest(t *testing.T) {
	for name, b := range map[string]string{
		"kill orphans":   `{"expected_journal_head":"` + head + `","kill_orphans":true}`,
		"unknown key":    `{"expected_journal_head":"` + head + `","approve":["a"],"land":true}`,
		"no head":        `{"approve":["a"]}`,
		"short head":     `{"expected_journal_head":"abc","approve":["a"]}`,
		"flag as id":     `{"expected_journal_head":"` + head + `","approve":["--kill-orphans"]}`,
		"dash id":        `{"expected_journal_head":"` + head + `","retry":["-x"]}`,
		"path id":        `{"expected_journal_head":"` + head + `","fail":["../a"]}`,
		"long id":        `{"expected_journal_head":"` + head + `","reject":["` + strings.Repeat("a", 65) + `"]}`,
		"nul reason":     `{"expected_journal_head":"` + head + `","approve":["a"],"reason":"a\u0000b"}`,
		"long reason":    `{"expected_journal_head":"` + head + `","approve":["a"],"reason":"` + strings.Repeat("r", 4097) + `"}`,
		"no decision":    `{"expected_journal_head":"` + head + `","reason":"why"}`,
		"two values":     `{"expected_journal_head":"` + head + `","approve":["a"]} {}`,
		"stray brace":    `{"expected_journal_head":"` + head + `","approve":["a"]}}`,
		"stray bracket":  `{"expected_journal_head":"` + head + `","approve":["a"]}]`,
		"trailing word":  `{"expected_journal_head":"` + head + `","approve":["a"]} x`,
		"bad utf-8":      `{"expected_journal_head":"` + head + `","approve":["a"],"reason":"a` + "\xff" + `b"}`,
		"twice":          `{"expected_journal_head":"` + head + `","approve":["a"],"approve":["b"]}`,
		"head twice":     `{"expected_journal_head":"` + head + `","approve":["a"],"expected_journal_head":"` + head + `"}`,
		"nested twice":   `{"expected_journal_head":"` + head + `","assumption_decisions":[{"task":"a","attempt":1,"decisions":[{"id":"a1.1","decision":"accept","decision":"reject"}]}]}`,
		"other case":     `{"expected_journal_head":"` + head + `","Approve":["a"]}`,
		"nested case":    `{"expected_journal_head":"` + head + `","assumption_decisions":[{"Task":"a","attempt":1,"decisions":[{"id":"a1.1","decision":"accept"}]}]}`,
		"bad assumption": `{"expected_journal_head":"` + head + `","assumption_decisions":[{"task":"a","attempt":1,"decisions":[{"id":"a1.1","decision":"maybe"}]}]}`,
		"zero spend":     `{"expected_journal_head":"` + head + `","max_spend_usd":0}`,
		"not an object":  `[]`,
	} {
		if _, err := DecodeResumeRequest(strings.NewReader(b)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if name == "kill orphans" && !strings.Contains(err.Error(), "not offered") {
			t.Errorf("kill_orphans: %v", err)
		} else if strings.HasSuffix(name, "twice") && !strings.Contains(err.Error(), "twice in one object") {
			t.Errorf("%s: %v", name, err)
		} else if strings.HasSuffix(name, "case") && !strings.Contains(err.Error(), "is not a key of a decision") {
			t.Errorf("%s: %v", name, err)
		}
	}
	r, err := DecodeResumeRequest(strings.NewReader(`{"expected_journal_head":"` + strings.ToUpper(head) + `","approve":["a"]}` + " \n"))
	if err != nil || r.ExpectedJournalHead != head {
		t.Fatalf("%+v %v", r, err)
	}
	// The same key in two objects is two keys.
	r, err = DecodeResumeRequest(strings.NewReader(`{"expected_journal_head":"` + head + `","reason":"r","assumption_decisions":[` +
		`{"task":"a","attempt":1,"decisions":[{"id":"a1.1","decision":"accept"},{"id":"a1.2","decision":"reject","answer":"no"}]},` +
		`{"task":"b","attempt":2,"decisions":[{"id":"a2.1","decision":"accept"}]}]}`))
	if err != nil || len(r.AssumptionDecisions) != 2 || r.AssumptionDecisions[0].Decisions[1].Answer != "no" {
		t.Fatalf("nested: %+v %v", r, err)
	}
	if _, err := DecodeResumeRequest(strings.NewReader(`{"expected_journal_head":"` + head + `","approve":["a"],"approve":["b"]}`)); err == nil ||
		!strings.Contains(err.Error(), `"approve" twice`) {
		t.Errorf("twice: %v", err)
	}
}

func TestResumeArgs(t *testing.T) {
	spend, runs := 12.5, 40
	op := t.TempDir()
	r := ResumeRequest{ExpectedJournalHead: head, Approve: []string{"review"}, Reject: []string{"lint"}, Retry: []string{"build"},
		Fail: []string{"deploy"}, AcceptChanges: []string{"review"}, Reason: "it's $HOME; rm -rf /\nsecond line",
		MaxSpendUSD: &spend, MaxAgentRuns: &runs,
		AssumptionDecisions: []AssumptionDecisions{{Task: "api", Attempt: 2, Decisions: []AssumptionDecision{
			{ID: "a2.1", Decision: "accept"}, {ID: "a2.2", Decision: "reject", Answer: "Return 404: \"not found\"\n- not a list"}}}}}
	got := ResumeArgs("20260101-000000-abc123", "/s", op, r)
	want := []string{"resume", "20260101-000000-abc123", "--state-dir=/s", "--expect-head=" + head, "--ack-file=" + filepath.Join(op, "ack.json"),
		"--retry=build", "--fail=deploy", "--approve=review", "--reject=lint", "--accept-changes=review",
		"--assumption-decisions=" + filepath.Join(op, "assumptions-1.yaml"), "--max-spend-usd=12.5", "--max-agent-runs=40",
		"--reason=it's $HOME; rm -rf /\nsecond line"}
	if !slices.Equal(got, want) {
		t.Errorf("args:\n%q\nwant\n%q", got, want)
	}
	if err := writeAssumptionFiles(op, r); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(op, "assumptions-1.yaml")
	fi, _ := os.Stat(p)
	data, _ := os.ReadFile(p)
	f, err := engine.ParseDecisionsFile(p, data)
	if err != nil || fi.Mode().Perm() != 0o600 || f.Task != "api" || f.Attempt != 2 || len(f.Decisions) != 2 ||
		!f.Decisions[0].Accept || f.Decisions[1].Accept || f.Decisions[1].Answer != "Return 404: \"not found\"\n- not a list" {
		t.Errorf("file %v: %+v %v\n%s", fi.Mode(), f, err, data)
	}
}

// Each acknowledgement, and its absence, gets its answer; every answer
// names the operation and its decision state.
func TestResumeAnswers(t *testing.T) {
	fr := newFakeResume(t, "accept")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	for mode, want := range map[string]struct {
		status   int
		code     string
		decision string
	}{
		"accept":   {202, "", DecisionAccepted},
		"stale":    {409, "stale_state", DecisionRefused},
		"owned":    {409, "run_owned", DecisionRefused},
		"bad":      {409, "resume_refused", DecisionRefused},
		"notfound": {404, "run_not_found", DecisionRefused},
		"error":    {500, "resume_failed", DecisionRefused},
		"none":     {500, "resume_outcome_unknown", DecisionUnknown},
	} {
		fr.mode(t, mode)
		resp, v := s.post(t, "/api/v1/runs/r1/resume", "key-"+mode, approve(head))
		if resp.StatusCode != want.status || v.Error != want.code || v.DecisionState != want.decision || v.Operation != OpID("key-"+mode) || v.RunID != "r1" {
			t.Errorf("%s: %d %+v", mode, resp.StatusCode, v)
		}
		switch mode {
		case "accept":
			if v.JournalSeq != 7 || v.JournalHead != head {
				t.Errorf("accepted: %+v", v)
			}
		case "bad":
			if v.Message != "invalid decision: task build is pending" || v.RefusalReason != RefusalBadDecision {
				t.Errorf("refused: %+v", v)
			}
		case "none":
			if !strings.Contains(v.OutputTail, "applied one of two") {
				t.Errorf("unknown: %+v", v)
			}
		}
	}
}

// A launched resume whose operation cannot be read is reported as an
// operation of unknown outcome, never as an error that says nothing of it.
func TestResumeOutcomeUnreadable(t *testing.T) {
	fr := newFakeResume(t, "corrupt")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 500 || v.Error != "resume_outcome_unknown" || v.Operation != OpID("k") || v.RunID != "r1" ||
		v.DecisionState != DecisionUnknown || v.ProcessState != ProcessUnknown {
		t.Fatalf("%d %+v", resp.StatusCode, v)
	}
	if n := len(fr.starts()); n != 1 {
		t.Errorf("%d resumes started", n)
	}
}

func TestResumePendingThenAccepted(t *testing.T) {
	old := ackWait
	ackWait = 300 * time.Millisecond
	defer func() { ackWait = old }()
	fr := newFakeResume(t, "slow")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 202 || v.DecisionState != DecisionPending || v.ProcessState != ProcessRunning {
		t.Fatalf("%d %+v", resp.StatusCode, v)
	}
	fr.release()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var got Operation
		json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/operations/"+v.Operation))), &got)
		if got.DecisionState == DecisionAccepted && got.ProcessState == ProcessExited && *got.ExitCode == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation = %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r := s.get(t, "/api/v1/operations/"+strings.Repeat("0", 32)); r.StatusCode != 404 || errorCode(t, r) != "operation_not_found" {
		t.Errorf("unknown operation: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/operations/..%2f..%2fx"); r.StatusCode != 400 && r.StatusCode != 404 {
		t.Errorf("bad operation id: %d", r.StatusCode)
	}
}

func TestResumeRequestRefusals(t *testing.T) {
	fr := newFakeResume(t, "accept")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	for name, c := range map[string]struct{ path, key, body, code string }{
		"no key":       {"/api/v1/runs/r1/resume", "", approve(head), "idempotency_key_required"},
		"long key":     {"/api/v1/runs/r1/resume", strings.Repeat("k", 129), approve(head), "idempotency_key_required"},
		"kill orphans": {"/api/v1/runs/r1/resume", "k1", `{"expected_journal_head":"` + head + `","kill_orphans":true}`, "bad_request"},
		"flag id":      {"/api/v1/runs/r1/resume", "k2", `{"expected_journal_head":"` + head + `","approve":["--fail"]}`, "bad_request"},
		"bad run":      {"/api/v1/runs/..%2fx/resume", "k3", approve(head), "bad_request"},
	} {
		resp, v := s.post(t, c.path, c.key, c.body)
		if resp.StatusCode != 400 || (v.Error != c.code && name != "bad run") {
			t.Errorf("%s: %d %+v", name, resp.StatusCode, v)
		}
	}
	if n := len(fr.starts()); n != 0 {
		t.Errorf("%d resumes started", n)
	}
}

func TestResumeReadOnly(t *testing.T) {
	fr := newFakeResume(t, "accept")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe, ReadOnly: true})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 403 || v.Error != "read_only" || len(fr.starts()) != 0 {
		t.Errorf("%d %+v, %d started", resp.StatusCode, v, len(fr.starts()))
	}
	if _, err := os.Stat(filepath.Join(s.stateDir, "serve", "ops")); err == nil {
		t.Error("an operation directory was made")
	}
}

// At most once per key: concurrent and repeated requests start one resume.
func TestResumeIdempotency(t *testing.T) {
	fr := newFakeResume(t, "accept")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	var wg sync.WaitGroup
	ops := make([]string, 20)
	codes := make([]int, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, v := s.post(t, "/api/v1/runs/r1/resume", "same", approve(head))
			ops[i], codes[i] = v.Operation, resp.StatusCode
		}()
	}
	wg.Wait()
	if n := len(fr.starts()); n != 1 {
		t.Fatalf("%d resumes started", n)
	}
	for i := range ops {
		if ops[i] != OpID("same") || codes[i] != 202 {
			t.Errorf("request %d: %d %s", i, codes[i], ops[i])
		}
	}
	// The key with another decision, or for another run: a conflict.
	if resp, v := s.post(t, "/api/v1/runs/r1/resume", "same", `{"expected_journal_head":"`+head+`","reject":["review"]}`); resp.StatusCode != 409 || v.Error != "idempotency_conflict" || v.Operation != OpID("same") {
		t.Errorf("other body: %d %+v", resp.StatusCode, v)
	}
	if resp, v := s.post(t, "/api/v1/runs/r2/resume", "same", approve(head)); resp.StatusCode != 409 || v.Error != "idempotency_conflict" {
		t.Errorf("other run: %d %+v", resp.StatusCode, v)
	}
	// Spacing and key order do not make another request.
	if resp, _ := s.post(t, "/api/v1/runs/r1/resume", "same", `{ "reason":"checked by hand", "approve":["review"], "expected_journal_head":"`+strings.ToUpper(head)+`" }`); resp.StatusCode != 202 {
		t.Errorf("same request, other spelling: %d", resp.StatusCode)
	}
	if n := len(fr.starts()); n != 1 {
		t.Fatalf("%d resumes started", n)
	}
}

// opDir makes an operation's directory as a server that stopped at some
// point would have left it.
func opDir(t *testing.T, stateDir, key string, files map[string]any) string {
	t.Helper()
	d := filepath.Join(stateDir, "serve", "ops", OpID(key))
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, v := range files {
		b, _ := json.Marshal(v)
		if s, ok := v.(string); ok {
			b = []byte(s)
		}
		if err := os.WriteFile(filepath.Join(d, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func storedRequest(t *testing.T, key, run string, body string) opRequest {
	t.Helper()
	r, err := DecodeResumeRequest(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return opRequest{Key: key, Hash: requestHash(run, r), RunID: run, Args: []string{"resume", run}, Launch: "reserved", CreatedAt: time.Now().Add(-30 * 24 * time.Hour)}
}

// A server that stopped between the reservation and the stored request
// started nothing: the reservation is taken over and one resume starts.
func TestResumeTakesOverAReservation(t *testing.T) {
	fr := newFakeResume(t, "accept")
	state := filepath.Join(t.TempDir(), "state")
	opDir(t, state, "k", map[string]any{".request.json.tmp-1": "{"})
	s := startCfg(t, Config{StateDir: state, Source: newFake(), Executable: fr.exe})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 202 || v.DecisionState != DecisionAccepted || len(fr.starts()) != 1 {
		t.Fatalf("%d %+v, %d started", resp.StatusCode, v, len(fr.starts()))
	}
	if _, err := os.Stat(filepath.Join(state, "serve", "ops", OpID("k"), ".request.json.tmp-1")); err == nil {
		t.Error("the temporary file was left")
	}
}

// The first launch creates the directories that lead to its operation,
// down from a state directory that does not exist yet, before its child.
func TestLaunchMakesItsDirectories(t *testing.T) {
	fr := newFakeResume(t, "accept")
	state := filepath.Join(t.TempDir(), "new", "state")
	o := newOps(state, fr.exe, slog.New(slog.DiscardHandler))
	op, err := o.launch("r1", "k", ResumeRequest{ExpectedJournalHead: head, Approve: []string{"review"}})
	if err != nil || !o.durable {
		t.Fatalf("launch: %v, durable %v", err, o.durable)
	}
	if v, err := o.wait(t.Context(), op); err != nil || v.DecisionState != DecisionAccepted {
		t.Fatalf("%+v %v", v, err)
	}
	if fi, err := os.Stat(filepath.Join(state, "serve", "ops")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("ops: %v %v", fi, err)
	}
	// The child acknowledges before it exits; its exit is recorded after.
	waitReaped(t)
}

// A server that stopped after the stored request and before it recorded
// the child never starts it again: the operation reports unknown.
func TestResumeNeverRelaunchesAStoredRequest(t *testing.T) {
	fr := newFakeResume(t, "accept")
	state := filepath.Join(t.TempDir(), "state")
	opDir(t, state, "k", map[string]any{requestName: storedRequest(t, "k", "r1", approve(head))})
	acked := opDir(t, state, "k2", map[string]any{requestName: storedRequest(t, "k2", "r1", approve(head)),
		ackName: Ack{Decision: AckAccepted, JournalSeq: 4, JournalHead: head}})
	s := startCfg(t, Config{StateDir: state, Source: newFake(), Executable: fr.exe})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 500 || v.Error != "resume_outcome_unknown" || v.DecisionState != DecisionUnknown || v.ProcessState != ProcessUnknown {
		t.Errorf("%d %+v", resp.StatusCode, v)
	}
	// The child ran and acknowledged before the server stopped.
	resp, v = s.post(t, "/api/v1/runs/r1/resume", "k2", approve(head))
	if resp.StatusCode != 202 || v.DecisionState != DecisionAccepted || v.ProcessState != ProcessUnknown || v.JournalSeq != 4 {
		t.Errorf("%d %+v", resp.StatusCode, v)
	}
	if n := len(fr.starts()); n != 0 {
		t.Errorf("%d resumes started", n)
	}
	if _, err := os.Stat(acked); err != nil {
		t.Error("a kept operation was removed")
	}
}

// Old operations: only a recorded end more than 7 days ago removes one,
// and its key is then a new key.
func TestOperationsPrunedAtStart(t *testing.T) {
	fr := newFakeResume(t, "accept")
	state := filepath.Join(t.TempDir(), "state")
	long := time.Now().Add(-8 * 24 * time.Hour)
	expired := opDir(t, state, "expired", map[string]any{requestName: storedRequest(t, "expired", "r1", approve(head)),
		pidName: opPID{PID: 999999, Start: "kern:1.000000"}, exitName: opExit{Code: 0, At: long}})
	recent := opDir(t, state, "recent", map[string]any{requestName: storedRequest(t, "recent", "r1", approve(head)),
		exitName: opExit{Code: 0, At: time.Now().Add(-6 * 24 * time.Hour)}})
	unknown := opDir(t, state, "unknown", map[string]any{requestName: storedRequest(t, "unknown", "r1", approve(head))})
	gone := opDir(t, state, "gone", map[string]any{requestName: storedRequest(t, "gone", "r1", approve(head)),
		pidName: opPID{PID: 999999, Start: "kern:1.000000"}})
	s := startCfg(t, Config{StateDir: state, Source: newFake(), Executable: fr.exe})
	for d, kept := range map[string]bool{expired: false, recent: true, unknown: true, gone: true} {
		if _, err := os.Stat(d); (err == nil) != kept {
			t.Errorf("%s: kept %v, want %v", filepath.Base(d), err == nil, kept)
		}
	}
	var v Operation
	json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/operations/"+OpID("gone")))), &v)
	if v.ProcessState != ProcessUnknown || v.DecisionState != DecisionUnknown {
		t.Errorf("gone without a recorded exit: %+v", v)
	}
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "expired", approve(head))
	if resp.StatusCode != 202 || len(fr.starts()) != 1 {
		t.Errorf("expired key: %d %+v", resp.StatusCode, v)
	}
}

// An acknowledged decision whose run then failed: accepted, exited 1.
func TestOperationAcceptedThenExit1(t *testing.T) {
	fr := newFakeResume(t, "accept-exit1")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	resp, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if resp.StatusCode != 202 || v.DecisionState != DecisionAccepted {
		t.Fatalf("%d %+v", resp.StatusCode, v)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/operations/"+v.Operation))), &v)
		if v.ProcessState == ProcessExited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation = %+v", v)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v.DecisionState != DecisionAccepted || *v.ExitCode != 1 {
		t.Errorf("operation = %+v", v)
	}
}

// A server restarted while its resume runs reports it running, and once it
// ended without a recorded exit, unknown: the acknowledgement still says
// accepted.
func TestOperationAcrossARestart(t *testing.T) {
	old := ackWait
	ackWait = 200 * time.Millisecond
	defer func() { ackWait = old }()
	fr := newFakeResume(t, "slow")
	state := filepath.Join(t.TempDir(), "state")
	s := startCfg(t, Config{StateDir: state, Source: newFake(), Executable: fr.exe})
	_, v := s.post(t, "/api/v1/runs/r1/resume", "k", approve(head))
	if v.DecisionState != DecisionPending {
		t.Fatalf("%+v", v)
	}
	s.stop()
	// The first server is gone: its wait never records the exit (in this
	// test it lives on in the test process, so a directory in the way of
	// the file stands for that). A later server knows only the pid file.
	if err := os.Mkdir(filepath.Join(state, "serve", "ops", v.Operation, exitName), 0o700); err != nil {
		t.Fatal(err)
	}
	s = startCfg(t, Config{StateDir: state, Source: newFake(), Executable: fr.exe})
	json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/operations/"+v.Operation))), &v)
	if v.ProcessState != ProcessRunning || v.DecisionState != DecisionPending {
		t.Fatalf("after the restart: %+v", v)
	}
	fr.release()
	deadline := time.Now().Add(10 * time.Second)
	for {
		json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/operations/"+v.Operation))), &v)
		if v.ProcessState == ProcessUnknown {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation = %+v", v)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v.DecisionState != DecisionAccepted {
		t.Errorf("operation = %+v", v)
	}
}

// TestConsoleDecisionCommand runs the console's resumeWords and
// decisionsYAML under node (skipped without it): the shown command pasted
// into sh gives gogol resume exactly the decision, and the shown file is
// the decisions file gogol reads.
func TestConsoleDecisionCommand(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	var src []byte
	for _, f := range []string{"quote.js", "decide.js"} {
		b, err := web.FS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src = append(append(src, b...), '\n')
	}
	reason := "it's $HOME; rm -rf /\n`id` \"q\""
	answer := "Return 404: \"not found\"\n# not a comment - not a list é"
	d := map[string]any{"expected_journal_head": head, "approve": []string{"review"}, "accept_changes": []string{"review"}, "reason": reason,
		"assumption_decisions": []map[string]any{{"task": "api", "attempt": 2, "decisions": []map[string]any{
			{"id": "a2.1", "decision": "accept"}, {"id": "a2.2", "decision": "reject", "answer": answer}}}}}
	in, _ := json.Marshal(d)
	script := string(src) + "\nconst d = " + string(in) + ";\n" +
		"process.stdout.write(JSON.stringify({cmd: resumeWords('r1', d).map(shellQuote).join(' '), yaml: decisionsYAML(d.assumption_decisions[0])}));"
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Cmd, YAML string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	// The command's words are pasted as the arguments of a loop that
	// prints them back.
	words, err := exec.Command("sh", "-c", `set -- `+got.Cmd+`; for a in "$@"; do printf '%s\0' "$a"; done`).Output()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"resume", "r1", "--approve", "review", "--accept-changes", "review", "--assumption-decisions", "decisions-api.yaml",
		"--reason", reason, "--expect-head", head}
	if gotWords := strings.Split(strings.TrimSuffix(string(words), "\x00"), "\x00"); !slices.Equal(gotWords, want) {
		t.Errorf("the command %s reads back as\n%q\nwant\n%q", got.Cmd, gotWords, want)
	}
	f, err := engine.ParseDecisionsFile("decisions-api.yaml", []byte(got.YAML))
	if err != nil || f.Task != "api" || f.Attempt != 2 || len(f.Decisions) != 2 || !f.Decisions[0].Accept || f.Decisions[1].Answer != strings.TrimSpace(answer) {
		t.Errorf("file:\n%s\n%+v %v", got.YAML, f, err)
	}
}

// A decision is posted from the console's own origin, whichever of the
// server's names the console was opened with; any other origin is refused.
func TestResumeOrigin(t *testing.T) {
	fr := newFakeResume(t, "accept")
	s := startCfg(t, Config{Source: newFake(), Executable: fr.exe})
	port := s.url[strings.LastIndex(s.url, ":")+1:]
	ip, local := "127.0.0.1:"+port, "localhost:"+port
	for i, c := range []struct {
		host, origin string
		status       int
	}{
		{ip, "http://" + ip, 202},
		{local, "http://" + local, 202},
		{ip, "", 202},
		{local, "http://" + ip, 403},
		{ip, "http://" + local, 403},
		{local, "null", 403},
		{local, "https://" + local, 403},
		{local, "http://evil.example", 403},
	} {
		req, _ := http.NewRequest("POST", s.url+"/api/v1/runs/r1/resume", strings.NewReader(approve(head)))
		req.Host = c.host
		req.Header.Set("Authorization", "Bearer "+s.token)
		req.Header.Set("Idempotency-Key", "k"+strconv.Itoa(i))
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if b := body(t, resp); resp.StatusCode != c.status || (c.status == 403 && !strings.Contains(b, "forbidden_origin")) {
			t.Errorf("Host %s, Origin %q: %d %s", c.host, c.origin, resp.StatusCode, b)
		}
	}
	if n := len(fr.starts()); n != 3 {
		t.Errorf("%d resumes started, want 3", n)
	}
}

// waitReaped waits until every goroutine recording a child's exit has
// returned: the server records it after the request, and after it stops,
// so removing the test's directories before that races with the write
// ("directory not empty"). A child still running after 10 seconds is left
// as it is.
func waitReaped(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		reaping.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Logf("a resume's exit was not recorded after 10s")
	}
}
