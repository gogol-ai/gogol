//go:build unix

package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/web"
)

// fakeSource is an in-memory Source.
type fakeSource struct {
	mu      sync.Mutex
	status  map[string][]byte
	events  map[string][]Event
	logs    map[string]LogRef // run/task/n/stream
	seq     int64
	version int
	seen    int
	// eventsHook, if set, runs at the start of EventsAfter.
	eventsHook func(after int64)
	// runHook, if set, runs in Run after the status was read.
	runHook func(body []byte)
}

func newFake() *fakeSource {
	return &fakeSource{status: map[string][]byte{}, events: map[string][]Event{}, logs: map[string]LogRef{}}
}

func (f *fakeSource) setStatus(run, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[run] = []byte(`{"schema_version":1,"run_id":"` + run + `","status":"` + state + `"}` + "\n")
	f.version++
}

func (f *fakeSource) addEvent(run, typ string, payload string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.events[run] = append(f.events[run], Event{Seq: f.seq, Type: typ, At: time.Unix(0, 0).UTC(), Payload: json.RawMessage(payload)})
	f.version++
	return f.seq
}

func (f *fakeSource) Runs(ctx context.Context, status string) ([]byte, error) {
	if status == "bogus" {
		return nil, fmt.Errorf("%w: unknown status", ErrBadRequest)
	}
	return []byte(`{"schema_version":1,"runs":[]}` + "\n"), nil
}

func (f *fakeSource) Run(ctx context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	b, ok := f.status[id]
	hook := f.runHook
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: run %q", ErrNotFound, id)
	}
	if hook != nil {
		hook(b) // after the read: holds a reader with what it read
	}
	return b, nil
}

func (f *fakeSource) setRunHook(h func([]byte)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runHook = h
}

func (f *fakeSource) Report(ctx context.Context, id string) (string, error) {
	if _, err := f.Run(ctx, id); err != nil {
		return "", err
	}
	return "# Run " + id + "\n", nil
}

func (f *fakeSource) Journal(ctx context.Context, id string, verify bool) ([]byte, error) {
	if _, err := f.Run(ctx, id); err != nil {
		return nil, err
	}
	return []byte(`{"schema_version":1,"head":"x"}` + "\n"), nil
}

func (f *fakeSource) Groups(ctx context.Context) ([]byte, error) {
	return []byte(`{"schema_version":1,"groups":[]}` + "\n"), nil
}

func (f *fakeSource) Group(ctx context.Context, id string) ([]byte, error) {
	return nil, fmt.Errorf("%w: group %q", ErrNotFound, id)
}

func (f *fakeSource) Graph(ctx context.Context, id string) ([]byte, error) {
	if _, err := f.Run(ctx, id); err != nil {
		return nil, err
	}
	return []byte(`{"schema_version":1,"tasks":[]}` + "\n"), nil
}

func (f *fakeSource) Log(ctx context.Context, run, task string, n int, stream string) (LogRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, ok := f.logs[run+"/"+task+"/"+strconv.Itoa(n)+"/"+stream]
	if !ok {
		return ref, fmt.Errorf("%w: no log", ErrNotFound)
	}
	return ref, nil
}

func (f *fakeSource) EventsAfter(ctx context.Context, run string, after int64, limit int) ([]Event, error) {
	if f.eventsHook != nil {
		f.eventsHook(after)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Event
	for _, e := range f.events[run] {
		if e.Seq > after && len(out) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeSource) Changed(ctx context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := f.version != f.seen
	f.seen = f.version
	return ch, nil
}

type testServer struct {
	url, token, stateDir string
	stop                 func()
}

func start(t *testing.T, src Source, stateDir string) testServer {
	t.Helper()
	return startCfg(t, Config{StateDir: stateDir, Source: src})
}

// startCfg starts a server with cfg (a temporary state directory if it
// names none).
func startCfg(t *testing.T, cfg Config) testServer {
	t.Helper()
	if cfg.StateDir == "" {
		cfg.StateDir = filepath.Join(t.TempDir(), "state")
	}
	stateDir := cfg.StateDir
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	cfg.Ready = func(u string) { ready <- u }
	go func() {
		done <- Run(ctx, cfg)
	}()
	var u string
	select {
	case u = <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("server did not start: %v", err)
	}
	base, token, _ := strings.Cut(u, "/#token=")
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	}
	t.Cleanup(func() {
		stop()
		// The resumes it started record their exit after it stopped.
		waitReaped(t)
	})
	return testServer{url: base, token: token, stateDir: stateDir, stop: stop}
}

func (s testServer) get(t *testing.T, path string, hdr ...string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("GET", s.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "Host" {
			req.Host = hdr[i+1]
			continue
		}
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func body(t *testing.T, r *http.Response) string {
	t.Helper()
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func errorCode(t *testing.T, r *http.Response) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body(t, r)), &e); err != nil {
		t.Fatalf("not a JSON error: %v", err)
	}
	return e.Error
}

func TestParseAddr(t *testing.T) {
	for in, want := range map[string]string{
		"": "127.0.0.1:0", "127.0.0.1:8765": "127.0.0.1:8765", "localhost:0": "127.0.0.1:0", "[::1]:9": "[::1]:9", "127.0.0.2:80": "127.0.0.2:80",
	} {
		if got, err := ParseAddr(in); err != nil || got != want {
			t.Errorf("ParseAddr(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{":0", "0.0.0.0:8080", "192.168.1.2:80", "example.com:80", "127.0.0.1", "127.0.0.1:x", "[::]:80"} {
		var ue *UsageError
		if _, err := ParseAddr(in); !errors.As(err, &ue) {
			t.Errorf("ParseAddr(%q) = %v; want a usage error", in, err)
		}
	}
	if _, err := ParseAddr("0.0.0.0:8080"); err == nil || !strings.Contains(err.Error(), "ssh -L") {
		t.Errorf("no ssh hint: %v", err)
	}
}

func TestAccessRules(t *testing.T) {
	src := newFake()
	src.setStatus("r1", "failed")
	s := start(t, src, "")

	req, _ := http.NewRequest("GET", s.url+"/api/v1/runs", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 401 || strings.Contains(body(t, resp), "runs") {
		t.Errorf("no token: %d", resp.StatusCode)
	}
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64))
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("wrong token: %d", resp.StatusCode)
	}
	req.Header.Set("Cookie", "token="+s.token)
	req.Header.Del("Authorization")
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Errorf("token as cookie: %d", resp.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs", "Host", "attacker.example:"+strings.Split(s.url, ":")[2]); r.StatusCode != 403 || errorCode(t, r) != "forbidden_host" {
		t.Errorf("foreign Host: %d", r.StatusCode)
	}
	post, _ := http.NewRequest("POST", s.url+"/api/v1/runs", strings.NewReader("{}"))
	post.Header.Set("Authorization", "Bearer "+s.token)
	post.Header.Set("Origin", "http://evil.example")
	if r, _ := http.DefaultClient.Do(post); r.StatusCode != 403 || errorCode(t, r) != "forbidden_origin" {
		t.Errorf("foreign Origin: %d", r.StatusCode)
	}
	for _, path := range []string{"/", "/api/v1/runs", "/api/nope"} {
		r := s.get(t, path)
		body(t, r)
		h := r.Header
		if !strings.Contains(h.Get("Content-Security-Policy"), "script-src 'self'") || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Set-Cookie") != "" || h.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s headers: %v", path, h)
		}
		if strings.HasPrefix(path, "/api/") && h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: no Cache-Control", path)
		}
	}
	// localhost with the port is the same server.
	if r := s.get(t, "/api/v1/runs", "Host", "localhost:"+strings.Split(s.url, ":")[2]); r.StatusCode != 200 {
		t.Errorf("localhost Host: %d", r.StatusCode)
	}
}

func TestEndpointsAndIdentifiers(t *testing.T) {
	src := newFake()
	src.setStatus("r1", "failed")
	s := start(t, src, "")
	if r := s.get(t, "/api/v1/runs/r1"); r.StatusCode != 200 || body(t, r) != `{"schema_version":1,"run_id":"r1","status":"failed"}`+"\n" {
		t.Errorf("run: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/nope"); r.StatusCode != 404 || errorCode(t, r) != "run_not_found" {
		t.Errorf("unknown run: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs?status=bogus"); r.StatusCode != 400 || errorCode(t, r) != "bad_request" {
		t.Errorf("bad filter: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/r1/report"); r.Header.Get("Content-Type") != "text/markdown; charset=utf-8" || body(t, r) != "# Run r1\n" {
		t.Errorf("report: %v", r.Header)
	}
	for _, path := range []string{"/api/v1/runs/%2e%2e", "/api/v1/runs/a%2Fb", "/api/v1/runs/" + strings.Repeat("a", 65), "/api/v1/runs/-x",
		"/api/v1/runs/r1/tasks/%2e%2e/attempts/1/logs/stdout", "/api/v1/runs/r1/tasks/a/attempts/0/logs/stdout"} {
		if r := s.get(t, path); r.StatusCode != 400 {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
	}
	if r := s.get(t, "/api/v1/runs/r1/journal?verify=1"); r.StatusCode != 200 {
		t.Errorf("verify: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/r1/journal?verify=true"); r.StatusCode != 400 || errorCode(t, r) != "bad_request" {
		t.Errorf("verify=true: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/groups"); r.StatusCode != 200 {
		t.Errorf("groups: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/groups/g1"); r.StatusCode != 404 || errorCode(t, r) != "group_not_found" {
		t.Errorf("unknown group: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/groups/%2e%2e"); r.StatusCode != 400 {
		t.Errorf("group ..: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/r1/graph"); r.StatusCode != 200 {
		t.Errorf("graph: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/nope/graph"); r.StatusCode != 404 || errorCode(t, r) != "run_not_found" {
		t.Errorf("graph of an unknown run: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v2/runs"); r.StatusCode != 404 {
		t.Errorf("v2: %d", r.StatusCode)
	}
}

func TestOneServerPerStateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	os.MkdirAll(dir, 0o700)
	// A stale file of a server that died is replaced.
	os.WriteFile(filepath.Join(dir, infoName), []byte(`{"pid":1,"addr":"127.0.0.1:1","token":"old"}`), 0o600)
	s := start(t, newFake(), dir)
	info, err := ReadInfo(dir)
	if err != nil || info.Token != s.token || info.PID != os.Getpid() || !strings.HasSuffix(info.URL, "#token="+s.token) {
		t.Fatalf("server file: %+v, %v", info, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, infoName)); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	err = Run(context.Background(), Config{StateDir: dir, Source: newFake()})
	var ue *UsageError
	if !errors.As(err, &ue) || !strings.Contains(err.Error(), info.Addr) {
		t.Fatalf("second server: %v", err)
	}
	s.stop()
	if _, err := os.Stat(filepath.Join(dir, infoName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("server file left: %v", err)
	}
	// The address of a stopped server no longer answers its old token.
	s2 := start(t, newFake(), dir)
	if s2.token == s.token {
		t.Error("the token was reused")
	}
}

func TestPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	err = Run(context.Background(), Config{StateDir: t.TempDir(), Addr: ln.Addr().String(), Source: newFake()})
	var ue *UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v", err)
	}
}

func TestLogReads(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	run := filepath.Join(state, "runs", "r1")
	os.MkdirAll(filepath.Join(run, "logs"), 0o700)
	big := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB
	big += "tail"
	os.WriteFile(filepath.Join(run, "logs", "a.1.stdout"), []byte(big), 0o600)
	os.WriteFile(filepath.Join(run, "logs", "a.1.stderr"), []byte("err"), 0o600)
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("SECRET"), 0o600)
	os.Symlink(secret, filepath.Join(run, "logs", "out.link"))
	os.Symlink("a.1.stderr", filepath.Join(run, "logs", "in.link"))
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "x"), []byte("SECRET"), 0o600)
	os.Symlink(outside, filepath.Join(run, "dirlink"))
	if err := syscall.Mkfifo(filepath.Join(run, "logs", "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := newFake()
	src.setStatus("r1", "running")
	for stream, rel := range map[string]string{
		"stdout": "runs/r1/logs/a.1.stdout", "stderr": "runs/r1/logs/a.1.stderr", "outlink": "runs/r1/logs/out.link",
		"inlink": "runs/r1/logs/in.link", "dirlink": "runs/r1/dirlink/x", "abs": secret, "dotdot": "runs/r1/../r1/logs/a.1.stderr",
		"climb": "runs/r1/logs/../../../secret", "fifo": "runs/r1/logs/fifo", "dir": "runs/r1/logs", "other": "runs/r2/logs/x",
	} {
		src.logs["r1/a/1/"+stream] = LogRef{Rel: rel, Running: stream == "stdout"}
	}
	s := start(t, src, state)
	get := func(stream, query string) *http.Response {
		return s.get(t, "/api/v1/runs/r1/tasks/a/attempts/1/logs/"+stream+query)
	}
	r := get("stdout", "?offset="+strconv.Itoa(len(big)-4)+"&limit=100")
	if b := body(t, r); b != "tail" || r.Header.Get("X-Gogol-Size") != strconv.Itoa(len(big)) || r.Header.Get("X-Gogol-Attempt") != "running" {
		t.Errorf("tail: %q %v", b, r.Header)
	}
	r = get("stdout", "?offset=16&limit=16")
	if b := body(t, r); b != "0123456789abcdef" {
		t.Errorf("range past the start: %q", b)
	}
	r = get("stdout", "?offset="+strconv.Itoa(len(big)))
	if b := body(t, r); r.StatusCode != 200 || b != "" {
		t.Errorf("at the end: %d %q", r.StatusCode, b)
	}
	if b := body(t, get("stderr", "")); b != "err" {
		t.Errorf("stderr: %q", b)
	}
	if b := body(t, get("inlink", "")); b != "err" {
		t.Errorf("a link inside the run: %q", b)
	}
	for _, q := range []string{"?limit=1048577", "?limit=0", "?offset=-1", "?offset=99999999999999999999", "?offset=x"} {
		if r := get("stdout", q); r.StatusCode != 400 {
			t.Errorf("%s: %d", q, r.StatusCode)
		}
	}
	for _, stream := range []string{"outlink", "dirlink", "abs", "dotdot", "climb", "fifo", "dir", "other"} {
		start := time.Now()
		r := get(stream, "")
		b := body(t, r)
		if r.StatusCode != 500 || strings.Contains(b, "SECRET") || !strings.Contains(b, "log_unavailable") {
			t.Errorf("%s: %d %s", stream, r.StatusCode, b)
		}
		if time.Since(start) > 2*time.Second {
			t.Errorf("%s blocked", stream)
		}
	}
	if r := get("nope", ""); r.StatusCode != 404 {
		t.Errorf("unknown stream: %d", r.StatusCode)
	}
}

// sse reads server-sent events from a response.
type sse struct {
	r *bufio.Reader
}

type message struct{ id, event, data string }

func (s sse) next(t *testing.T) message {
	t.Helper()
	var m message
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v (after %+v)", err, m)
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			if m.event != "" {
				return m
			}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "id: "):
			m.id = line[4:]
		case strings.HasPrefix(line, "event: "):
			m.event = line[7:]
		case strings.HasPrefix(line, "data: "):
			m.data = line[6:]
		}
	}
}

func fastPolling(t *testing.T) {
	old := []time.Duration{pollInterval, statusRefresh, keepAlive, writeDeadline}
	pollInterval, statusRefresh, keepAlive, writeDeadline = 20*time.Millisecond, 100*time.Millisecond, 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { pollInterval, statusRefresh, keepAlive, writeDeadline = old[0], old[1], old[2], old[3] })
}

func TestStreamContract(t *testing.T) {
	fastPolling(t)
	src := newFake()
	src.setStatus("r1", "running")
	for i := 1; i <= 3; i++ {
		src.addEvent("r1", "task.running", `{"n":`+strconv.Itoa(i)+`}`)
	}
	src.addEvent("other", "task.running", `{}`)
	s := start(t, src, "")

	r := s.get(t, "/api/v1/runs/r1/events")
	defer r.Body.Close()
	if r.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", r.Header.Get("Content-Type"))
	}
	st := sse{bufio.NewReader(r.Body)}
	if m := st.next(t); m.event != "status" || m.id != "" || !strings.Contains(m.data, `"running"`) {
		t.Fatalf("first message: %+v", m)
	}
	var ids []string
	for range 3 {
		m := st.next(t)
		if m.event != "journal" {
			t.Fatalf("message %+v", m)
		}
		ids = append(ids, m.id)
	}
	if strings.Join(ids, ",") != "1,2,3" {
		t.Fatalf("ids %v", ids)
	}
	// A new event of another process, and a status change.
	seq := src.addEvent("r1", "task.needs_human", `{}`)
	src.setStatus("r1", "needs_human")
	gotEvent, gotStatus := false, false
	deadline := time.Now().Add(2 * time.Second)
	for !gotEvent || !gotStatus {
		if time.Now().After(deadline) {
			t.Fatalf("event %v, status %v", gotEvent, gotStatus)
		}
		m := st.next(t)
		switch m.event {
		case "journal":
			if m.id != strconv.FormatInt(seq, 10) {
				t.Fatalf("event %+v", m)
			}
			gotEvent = true
		case "status":
			if m.id != "" {
				t.Fatalf("status with an id: %+v", m)
			}
			gotStatus = gotStatus || strings.Contains(m.data, "needs_human")
		}
	}

	// Reconnect after 2: status first, then 3 and the new event, no other run's.
	r2 := s.get(t, "/api/v1/runs/r1/events?after=2")
	defer r2.Body.Close()
	st2 := sse{bufio.NewReader(r2.Body)}
	if m := st2.next(t); m.event != "status" {
		t.Fatalf("first: %+v", m)
	}
	if m := st2.next(t); m.id != "3" {
		t.Fatalf("after 2: %+v", m)
	}
	if m := st2.next(t); m.id != strconv.FormatInt(seq, 10) {
		t.Fatalf("then: %+v", m)
	}
	r3 := s.get(t, "/api/v1/runs/r1/events", "Last-Event-ID", strconv.FormatInt(seq, 10))
	defer r3.Body.Close()
	st3 := sse{bufio.NewReader(r3.Body)}
	st3.next(t) // status
	next := src.addEvent("r1", "task.approved", `{}`)
	if m := st3.next(t); m.event == "status" {
		m = st3.next(t)
		if m.id != strconv.FormatInt(next, 10) {
			t.Fatalf("Last-Event-ID: %+v", m)
		}
	} else if m.id != strconv.FormatInt(next, 10) {
		t.Fatalf("Last-Event-ID: %+v", m)
	}
	if r := s.get(t, "/api/v1/runs/nope/events"); r.StatusCode != 404 {
		t.Errorf("unknown run: %d", r.StatusCode)
	}
	if r := s.get(t, "/api/v1/runs/r1/events?after=-1"); r.StatusCode != 400 {
		t.Errorf("negative after: %d", r.StatusCode)
	}
}

func TestStreamEventDuringCatchUp(t *testing.T) {
	fastPolling(t)
	src := newFake()
	src.setStatus("r1", "running")
	for range eventBatch + 10 {
		src.addEvent("r1", "e", `{}`)
	}
	var once sync.Once
	var late atomic.Int64
	// While the stream reads its first batch, another process commits.
	src.eventsHook = func(after int64) {
		if after == 0 {
			once.Do(func() { late.Store(src.addEvent("r1", "late", `{}`)) })
		}
	}
	s := start(t, src, "")
	r := s.get(t, "/api/v1/runs/r1/events")
	defer r.Body.Close()
	st := sse{bufio.NewReader(r.Body)}
	st.next(t)
	var prev int64
	seen := map[int64]int{}
	for prev != late.Load() || late.Load() == 0 {
		m := st.next(t)
		if m.event != "journal" {
			continue
		}
		n, _ := strconv.ParseInt(m.id, 10, 64)
		if n <= prev {
			t.Fatalf("out of order: %d after %d", n, prev)
		}
		seen[n]++
		prev = n
	}
	if len(seen) != eventBatch+11 {
		t.Fatalf("saw %d events, want %d", len(seen), eventBatch+11)
	}
}

func TestSlowStreamIsDropped(t *testing.T) {
	fastPolling(t)
	// Long enough that a loaded machine does not drop the reading client too.
	writeDeadline = 3 * time.Second
	src := newFake()
	src.setStatus("r1", "running")
	s := start(t, src, "")
	host := strings.TrimPrefix(s.url, "http://")
	// A client that sends its request and never reads.
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(conn, "GET /api/v1/runs/r1/events HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n", host, s.token)
	// And one that reads.
	r := s.get(t, "/api/v1/runs/r1/events")
	defer r.Body.Close()
	st := sse{bufio.NewReader(r.Body)}
	st.next(t)
	big := `"` + strings.Repeat("x", 64<<10) + `"`
	var last int64
	for range 200 {
		last = src.addEvent("r1", "big", big)
	}
	// It gets every event although the other client is stalled: held up by
	// it, it would wait here for ever.
	for st.next(t).id != strconv.FormatInt(last, 10) {
	}
	// The stalled stream is closed by its write deadline: what the client
	// left unread ends, where a stream still served would go on.
	time.Sleep(2 * writeDeadline)
	conn.SetReadDeadline(time.Now().Add(2 * time.Minute))
	if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the stalled stream was not dropped")
	}
	s.stop()
}

func TestStreamLimit(t *testing.T) {
	src := newFake()
	src.setStatus("r1", "running")
	s := start(t, src, "")
	var open []*http.Response
	defer func() {
		for _, r := range open {
			r.Body.Close()
		}
	}()
	for range maxStreams {
		r := s.get(t, "/api/v1/runs/r1/events")
		bufio.NewReader(r.Body).ReadString('\n')
		open = append(open, r)
	}
	if r := s.get(t, "/api/v1/runs/r1/events"); r.StatusCode != 503 || errorCode(t, r) != "too_many_streams" {
		t.Fatalf("over the limit: %d", r.StatusCode)
	}
}

// TestConsoleRendersTextOnly keeps the console's assets free of the ways a
// page turns a string into markup or code.
func TestConsoleRendersTextOnly(t *testing.T) {
	forbidden := []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setTimeout(\"", "setInterval(\"", "javascript:", "onclick=", "onload=", "<script>", "<style>", "style="}
	entries, err := web.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := web.FS.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range forbidden {
			if strings.Contains(string(b), f) {
				t.Errorf("%s contains %q", e.Name(), f)
			}
		}
	}
}

func TestStaticAndServerInfo(t *testing.T) {
	s := start(t, newFake(), "")
	for path, ctype := range map[string]string{"/": "text/html", "/app.js": "javascript", "/app.css": "text/css"} {
		r := s.get(t, path)
		body(t, r)
		if r.StatusCode != 200 || !strings.Contains(r.Header.Get("Content-Type"), ctype) {
			t.Errorf("%s: %d %s", path, r.StatusCode, r.Header.Get("Content-Type"))
		}
	}
	// The page itself needs no token: the API does.
	req, _ := http.NewRequest("GET", s.url+"/", nil)
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != 200 {
		t.Errorf("page without a token: %d", r.StatusCode)
	}
	var info struct {
		StateDir string `json:"state_dir"`
		ReadOnly bool   `json:"read_only"`
	}
	// Started without ReadOnly: it offers decisions.
	if err := json.Unmarshal([]byte(body(t, s.get(t, "/api/v1/server"))), &info); err != nil || info.StateDir != s.stateDir || info.ReadOnly {
		t.Errorf("server: %+v %v", info, err)
	}
	post, _ := http.NewRequest("POST", s.url+"/", nil)
	if r, _ := http.DefaultClient.Do(post); r.StatusCode != 405 {
		t.Errorf("POST /: %d", r.StatusCode)
	}
}

// TestConsoleQuoting runs the console's shellQuote under node (skipped
// without it) and pastes each result into sh: the shell must read back the
// word it was given.
func TestConsoleQuoting(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	src, err := web.FS.ReadFile("quote.js")
	if err != nil {
		t.Fatal(err)
	}
	words := []string{"plain", "with space", "it's", "$HOME", "`id`", "a;b", "line\nbreak", "\"q\"", "", "--flag", "x'y'z", "back\\slash", "*", "~", "é"}
	in, _ := json.Marshal(words)
	script := string(src) + "\nprocess.stdout.write(JSON.stringify(" + string(in) + ".map(shellQuote)));"
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	var quoted []string
	if err := json.Unmarshal(out, &quoted); err != nil {
		t.Fatal(err)
	}
	for i, w := range words {
		got, err := exec.Command("sh", "-c", "printf %s "+quoted[i]).Output()
		if err != nil || string(got) != w {
			t.Errorf("%q quoted as %s reads back as %q (%v)", w, quoted[i], got, err)
		}
	}
}

// TestLogRootIsNotALink: a link at runs/<id> or at runs/ would make an
// os.Root opened at the run's directory confine reads to wherever it
// points. Both are refused, with the log the record names present there.
func TestLogRootIsNotALink(t *testing.T) {
	for _, linked := range []string{"run", "runs"} {
		t.Run(linked, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			outside := t.TempDir()
			os.MkdirAll(filepath.Join(outside, "r1", "logs"), 0o700)
			os.WriteFile(filepath.Join(outside, "r1", "logs", "a.1.stdout"), []byte("SECRET"), 0o600)
			switch linked {
			case "run":
				os.MkdirAll(filepath.Join(state, "runs"), 0o700)
				os.Symlink(filepath.Join(outside, "r1"), filepath.Join(state, "runs", "r1"))
			case "runs":
				os.MkdirAll(state, 0o700)
				os.Symlink(outside, filepath.Join(state, "runs"))
			}
			src := newFake()
			src.setStatus("r1", "failed")
			src.logs["r1/a/1/stdout"] = LogRef{Rel: "runs/r1/logs/a.1.stdout"}
			s := start(t, src, state)
			r := s.get(t, "/api/v1/runs/r1/tasks/a/attempts/1/logs/stdout")
			if b := body(t, r); r.StatusCode != 500 || strings.Contains(b, "SECRET") || !strings.Contains(b, "log_unavailable") {
				t.Errorf("%d %s", r.StatusCode, b)
			}
		})
	}
}

// TestStreamNeverGoesBack: the poller reads status A and is held before
// publishing it; the run moves to B; a new stream connects. The stream
// must never be sent A after B.
func TestStreamNeverGoesBack(t *testing.T) {
	fastPolling(t)
	src := newFake()
	src.setStatus("r1", "running")
	s := start(t, src, "")
	r1 := s.get(t, "/api/v1/runs/r1/events") // the run is followed
	defer r1.Body.Close()
	sse{bufio.NewReader(r1.Body)}.next(t)

	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	src.setRunHook(func(b []byte) {
		if strings.Contains(string(b), `"A"`) {
			once.Do(func() { close(held); <-release })
		}
	})
	src.setStatus("r1", "A") // the poller reads A and is held
	<-held
	src.setRunHook(nil)
	src.setStatus("r1", "B")
	go func() { time.Sleep(300 * time.Millisecond); close(release) }()

	r2 := s.get(t, "/api/v1/runs/r1/events")
	defer r2.Body.Close()
	// next skips comments, so it blocks once nothing more is sent: read in
	// a goroutine and look at what arrived within a second.
	msgs := make(chan message, 64)
	go func() {
		br := bufio.NewReader(r2.Body)
		var m message
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				close(msgs)
				return
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "" && m.event != "":
				msgs <- m
				m = message{}
			case strings.HasPrefix(line, "event: "):
				m.event = line[7:]
			case strings.HasPrefix(line, "data: "):
				m.data = line[6:]
			}
		}
	}()
	sawB := false
	timeout := time.After(time.Second)
	for done := false; !done; {
		var m message
		select {
		case m = <-msgs:
		case <-timeout:
			done = true
			continue
		}
		if m.event != "status" {
			continue
		}
		switch {
		case strings.Contains(m.data, `"B"`):
			sawB = true
		case strings.Contains(m.data, `"A"`) && sawB:
			t.Fatal("status A sent after B")
		}
	}
	if !sawB {
		t.Fatal("never sent B")
	}
}

// TestHubKeepsNoStatusOfAnUnfollowedRun: the last stream of a run leaves
// while the poller reads its status; nothing is stored for it.
func TestHubKeepsNoStatusOfAnUnfollowedRun(t *testing.T) {
	src := newFake()
	src.setStatus("r1", "running")
	h := newHub(src, slog.New(slog.DiscardHandler))
	sb, _ := h.add("r1")
	held := make(chan struct{})
	release := make(chan struct{})
	src.setRunHook(func([]byte) { close(held); <-release })
	done := make(chan struct{})
	go func() { h.publish(context.Background(), "r1"); close(done) }()
	<-held
	h.remove(sb)
	close(release)
	<-done
	if _, ok := h.latest("r1"); ok {
		t.Fatal("a status is kept for a run nobody follows")
	}
}

// TestConsoleRoutes runs the console's parseRoute under node (skipped
// without it): each part of a fragment is decoded on its own, and a
// malformed escape is a page that does not exist, not an exception.
func TestConsoleRoutes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	src, err := web.FS.ReadFile("route.js")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"":                                    `{"page":"runs","status":""}`,
		"#runs":                               `{"page":"runs","status":""}`,
		"#runs?status=needs_human":            `{"page":"runs","status":"needs_human"}`,
		"#runs?status=%E0%A4%A":               `{"page":"runs","status":"�%A"}`, // replaced, not thrown
		"#run/r1":                             `{"page":"run","run":"r1"}`,
		"#run/r1/report":                      `{"page":"report","run":"r1"}`,
		"#run/r1/logs/a/2/check/lint/stderr":  `{"page":"log","run":"r1","task":"a","attempt":"2","stream":["check","lint","stderr"]}`,
		"#run/r%2F1":                          `{"page":"run","run":"r/1"}`,
		"#run/r1%3Fx/report":                  `{"page":"report","run":"r1?x"}`,
		"#run/r1/logs/a/1/check/a%2Fb/stdout": `{"page":"log","run":"r1","task":"a","attempt":"1","stream":["check","a/b","stdout"]}`,
		"#run/%E0%A4%A":                       `{"page":"bad"}`,
		"#run/%":                              `{"page":"bad"}`,
		"#run/r1/report/x":                    `{"page":"bad"}`,
		"#nope":                               `{"page":"bad"}`,
		"#groups":                             `{"page":"groups"}`,
		"#group/group-1":                      `{"page":"group","group":"group-1"}`,
		"#group/g%2F1":                        `{"page":"group","group":"g/1"}`,
		"#group/g1/x":                         `{"page":"bad"}`,
		"#group":                              `{"page":"bad"}`,
	}
	var hashes []string
	for h := range cases {
		hashes = append(hashes, h)
	}
	in, _ := json.Marshal(hashes)
	script := string(src) + "\nprocess.stdout.write(JSON.stringify(" + string(in) + ".map(parseRoute)));"
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got []json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for i, h := range hashes {
		if string(got[i]) != cases[h] {
			t.Errorf("%q: got %s, want %s", h, got[i], cases[h])
		}
	}
}
