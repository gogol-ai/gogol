//go:build unix

package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// otlpServer is a collector that answers 200 {} and keeps the bodies and
// headers it received.
type otlpServer struct {
	*httptest.Server
	mu      sync.Mutex
	bodies  []string
	headers []http.Header
}

func newOTLPServer(t *testing.T) *otlpServer {
	s := &otlpServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(b))
		s.headers = append(s.headers, r.Header.Clone())
		s.mu.Unlock()
		io.WriteString(w, "{}")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *otlpServer) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

// shellRun records a succeeded run of two shell tasks.
func shellRun(t *testing.T) (dir, state, id string) {
	t.Helper()
	dir = t.TempDir()
	state = filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: t\ntasks:\n  - {id: a, executor: shell, command: \"true\"}\n  - {id: b, executor: shell, depends_on: [a], command: \"true\"}\n")
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	return dir, state, regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
}

// spanNames decodes an export and returns its span names and the run
// span's attributes as text.
func spanNames(t *testing.T, doc string) (names []string, run map[string]string) {
	t.Helper()
	var req struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Name       string `json:"name"`
					Attributes []struct {
						Key   string                     `json:"key"`
						Value map[string]json.RawMessage `json:"value"`
					} `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal([]byte(doc), &req); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, doc)
	}
	run = map[string]string{}
	for i, s := range req.ResourceSpans[0].ScopeSpans[0].Spans {
		names = append(names, s.Name)
		if i == 0 {
			for _, a := range s.Attributes {
				for _, v := range a.Value {
					run[a.Key] = strings.Trim(string(v), `"`)
				}
			}
		}
	}
	return names, run
}

func TestTelemetryUsage(t *testing.T) {
	out, _, _ := inproc(t, "--help")
	for _, want := range []string{"gogol telemetry export <run-id> [--state-dir DIR] [--endpoint URL [--allow-incomplete]] [--timeout DUR]",
		"OpenTelemetry", "OTLP/JSON", "--allow-incomplete", "OTEL_EXPORTER_OTLP_HEADERS", "earlier copy", "For telemetry export: 0 printed or sent"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
	for _, args := range [][]string{{"telemetry"}, {"telemetry", "import"}} {
		out, errOut, code := inproc(t, args...)
		if code != 2 || out != "" || !strings.Contains(errOut, "usage: gogol telemetry export <run-id>") {
			t.Errorf("%v: %d %q %q", args, code, out, errOut)
		}
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"telemetry", "export"},
		{"telemetry", "export", "r", "--timeout", "0s"},
		{"telemetry", "export", "r", "--allow-incomplete"},
	} {
		if out, _, code := gogol(t, dir, append(args, "--state-dir", filepath.Join(dir, "none"))...); code != 2 || out != "" {
			t.Errorf("%v: %d %q", args, code, out)
		}
	}
}

func TestTelemetryExportAndSend(t *testing.T) {
	t.Parallel()
	dir, state, id := shellRun(t)
	if out, errOut, code := gogol(t, dir, "telemetry", "export", "nope", "--state-dir", state); code != 2 || out != "" || !strings.Contains(errOut, `run "nope" is not recorded`) {
		t.Errorf("unknown run: %d %q %q", code, out, errOut)
	}
	doc, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state)
	if code != 0 || errOut != "" {
		t.Fatalf("export: %d %s", code, errOut)
	}
	names, run := spanNames(t, doc)
	if strings.Join(names, " ") != "gogol.run gogol.task gogol.attempt gogol.task gogol.attempt" || run["gogol.run.complete"] != "true" ||
		run["gogol.journal.verified"] != "true" || len(run["gogol.journal.head"]) != 64 || !strings.Contains(doc, `"stringValue": "gogol"`) {
		t.Errorf("export: %v %v", names, run)
	}
	if strings.Contains(doc, dir) {
		t.Errorf("a path is in the export")
	}

	// The same document whatever the flags and the environment say; the
	// endpoint variable alone sends nothing; the body sent is the document.
	srv := newOTLPServer(t)
	setenv(t, "OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	setenv(t, "OTEL_EXPORTER_OTLP_HEADERS", "x-api-key=abc")
	setenv(t, "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-api-key=abc,x-api-key=def")
	if again, _, _ := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--timeout", "1m"); again != doc {
		t.Errorf("the document depends on flags or the environment")
	}
	if n := len(srv.received()); n != 0 {
		t.Errorf("%d requests without --endpoint", n)
	}
	out, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", srv.URL, "--timeout", "5s")
	shown := strings.TrimPrefix(srv.URL, "http://")
	if code != 0 || out != "" || !strings.Contains(errOut, "sent 5 spans to http://"+shown) ||
		!strings.Contains(errOut, "the collector headers are sent unencrypted to http://"+shown) || strings.Contains(errOut, "abc") || strings.Contains(errOut, "x-api-key") {
		t.Fatalf("send: %d %q %q", code, out, errOut)
	}
	if got := srv.received(); len(got) != 1 || got[0] != doc {
		t.Errorf("the body sent differs from the document")
	}
	srv.mu.Lock()
	h := srv.headers[0]
	srv.mu.Unlock()
	if strings.Join(h.Values("X-Api-Key"), ",") != "abc,def" {
		t.Errorf("headers sent: %v", h)
	}

	// No warning without headers.
	setenv(t, "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	if _, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", srv.URL); code != 0 || strings.Contains(errOut, "unencrypted") {
		t.Errorf("without headers: %d %s", code, errOut)
	}
	// No warning over https (the test server's certificate is not trusted,
	// so the send itself fails).
	setenv(t, "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-api-key=abc")
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsSrv.Close()
	if _, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", tlsSrv.URL); code != 1 ||
		strings.Contains(errOut, "unencrypted") || !strings.Contains(errOut, "TLS handshake with https://") {
		t.Errorf("https: %d %s", code, errOut)
	}
}

func TestTelemetryRefusals(t *testing.T) {
	t.Parallel()
	dir, state, id := shellRun(t)
	srv := newOTLPServer(t)
	for _, ep := range []string{srv.URL + "/v1/traces", "https://user:pw@collector.example", "https://collector.example/?key=abc",
		"https://collector.example/#x", "file:///tmp/x", "::nope"} {
		out, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", ep)
		if code != 2 || out != "" || strings.Contains(errOut, "pw") || strings.Contains(errOut, "abc") {
			t.Errorf("%s: %d %q %q", ep, code, out, errOut)
		}
	}
	// Refused before the state is read.
	if _, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", filepath.Join(dir, "none"), "--endpoint", "file:///x"); code != 2 || strings.Contains(errOut, "state") {
		t.Errorf("endpoint refused after reading: %d %s", code, errOut)
	}
	for v, want := range map[string]string{
		"a=1,novalue":                          "OTEL_EXPORTER_OTLP_HEADERS: entry 2: malformed",
		"x api key=abc":                        "OTEL_EXPORTER_OTLP_HEADERS: entry 1: invalid name",
		"x-api-key=abc%0D%0AX-Injected%3A%201": "OTEL_EXPORTER_OTLP_HEADERS: entry 1: invalid value",
		"Content-Type=text/plain":              "OTEL_EXPORTER_OTLP_HEADERS: entry 1: reserved name",
		"a=1,HoSt=evil.example":                "OTEL_EXPORTER_OTLP_HEADERS: entry 2: reserved name",
	} {
		setenv(t, "OTEL_EXPORTER_OTLP_HEADERS", v)
		out, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", srv.URL)
		if code != 2 || out != "" || !strings.Contains(errOut, want) {
			t.Errorf("%q: %d %q %q", v, code, out, errOut)
		}
		for _, secret := range []string{"abc", "x api key", "x-api-key", "X-Injected", "Content-Type", "HoSt", "evil", "text/plain", "novalue"} {
			if strings.Contains(errOut, secret) {
				t.Errorf("%q: stderr holds %q: %s", v, secret, errOut)
			}
		}
	}
	if n := len(srv.received()); n != 0 {
		t.Errorf("%d requests reached the collector", n)
	}
}

// A run waiting for a person is printed, refused for sending without
// --allow-incomplete (before the headers are read) and sent with it.
func TestTelemetryIncompleteRun(t *testing.T) {
	t.Parallel()
	dir, _ := agentProject(t)
	state := filepath.Join(dir, "state")
	wf := writeWF(t, dir, "version: v1\nname: h\ntasks:\n  - {id: a, executor: agent, runner: fake, prompt: prompts/do.md}\n")
	setenv(t, "FAKE_REPLY", `done\n{\"verdict\":\"human\",\"reason\":\"look\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	doc, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state)
	if _, run := spanNames(t, doc); code != 0 || run["gogol.run.complete"] != "false" || run["gogol.run.status"] != "needs_human" {
		t.Fatalf("print: %d %s %v", code, errOut, run)
	}
	srv := newOTLPServer(t)
	setenv(t, "OTEL_EXPORTER_OTLP_HEADERS", "malformed")
	out, errOut, code = gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", srv.URL)
	if code != 2 || out != "" || !strings.Contains(errOut, "--allow-incomplete") || strings.Contains(errOut, "entry 1") || len(srv.received()) != 0 {
		t.Errorf("send without --allow-incomplete: %d %q %q", code, out, errOut)
	}
	setenv(t, "OTEL_EXPORTER_OTLP_HEADERS", "")
	if _, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state, "--endpoint", srv.URL, "--allow-incomplete"); code != 0 || len(srv.received()) != 1 {
		t.Errorf("send with --allow-incomplete: %d %s", code, errOut)
	}
}

func TestTelemetryBrokenJournal(t *testing.T) {
	t.Parallel()
	dir, state, id := shellRun(t)
	exec1(t, stateDB(t, state), `UPDATE execution_events SET payload = '{"forged":true}' WHERE seq = (SELECT MIN(seq) FROM execution_events WHERE run_id = ?)`, id)
	doc, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state)
	_, run := spanNames(t, doc)
	if code != 1 || run["gogol.journal.verified"] != "false" || run["gogol.journal.head"] != "" || !strings.Contains(errOut, "journal of run "+id+" is broken") {
		t.Errorf("broken journal: %d %s %v", code, errOut, run)
	}
}

// Text the run's agents, checks, reviewer and operator wrote, and the
// paths of the state and the project, are nowhere in the export.
func TestTelemetryNoGeneratedText(t *testing.T) {
	t.Parallel()
	const m = "SECRET-123"
	dir, _ := agentProject(t)
	state := filepath.Join(dir, m+"-state")
	os.WriteFile(filepath.Join(dir, "prompts", "do.md"), []byte("prompt "+m), 0o644)
	wf := writeWF(t, dir, `version: v1
name: secrets
tasks:
  - id: a
    executor: agent
    runner: fake
    prompt: prompts/do.md
    checks:
      - {name: c, command: "echo `+m+`; false"}
  - {id: b, executor: shell, command: "echo `+m+`; echo `+m+` >&2; exit 4"}
`)
	setenv(t, "FAKE_REPLY", `reply `+m+`\n{\"verdict\":\"human\",\"reason\":\"`+m+`\"}`)
	out, _, _ := gogol(t, dir, "run", wf, "--state-dir", state)
	id := regexp.MustCompile(`Run (\S+) started`).FindStringSubmatch(out)[1]
	gogol(t, dir, "resume", id, "--approve", "a", "--reason", "because "+m, "--state-dir", state)
	doc, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state)
	if code != 0 || !strings.Contains(doc, `"gogol.attempt"`) {
		t.Fatalf("export: %d %s\n%s", code, errOut, doc)
	}
	if strings.Contains(doc, m) || strings.Contains(doc, dir) {
		t.Errorf("generated text or a path exported:\n%s", doc)
	}
}

// An attempt whose stored start does not parse makes the state unreadable.
func TestTelemetryUnreadableRecordTime(t *testing.T) {
	t.Parallel()
	dir, state, id := shellRun(t)
	exec1(t, stateDB(t, state), `UPDATE task_attempts SET started_at = 'not a time' WHERE run_id = ?`, id)
	if out, errOut, code := gogol(t, dir, "telemetry", "export", id, "--state-dir", state); code != 2 || out != "" {
		t.Errorf("unreadable record: %d %q %q", code, out, errOut)
	}
}

// A run none of whose times can be exported gives no document: nothing is
// printed or sent and the exit code is 2.
func TestTelemetryNothingExportable(t *testing.T) {
	t.Parallel()
	dir, state, id := shellRun(t)
	db := stateDB(t, state)
	old := "1960-01-01T00:00:00.000000000Z"
	exec1(t, db, `UPDATE workflow_runs SET created_at = ? WHERE id = ?`, old, id)
	exec1(t, db, `UPDATE task_attempts SET started_at = ?, finished_at = ? WHERE run_id = ?`, old, old, id)
	exec1(t, db, `UPDATE execution_events SET at = 'not a time' WHERE run_id = ?`, id)
	srv := newOTLPServer(t)
	for _, extra := range [][]string{nil, {"--endpoint", srv.URL}} {
		out, errOut, code := gogol(t, dir, append([]string{"telemetry", "export", id, "--state-dir", state}, extra...)...)
		if code != 2 || out != "" || !strings.Contains(errOut, "no time that can be exported") {
			t.Errorf("%v: %d %q %q", extra, code, out, errOut)
		}
	}
	if n := len(srv.received()); n != 0 {
		t.Errorf("%d requests", n)
	}
}
