//go:build unix

package telemetry

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseEndpoint(t *testing.T) {
	for raw, want := range map[string][2]string{
		"http://localhost:4318":                         {"http://localhost:4318/v1/traces", "http://localhost:4318"},
		"http://localhost:4318/":                        {"http://localhost:4318/v1/traces", "http://localhost:4318"},
		"http://localhost:4318/custom":                  {"http://localhost:4318/custom/v1/traces", "http://localhost:4318"},
		"https://collector.example":                     {"https://collector.example/v1/traces", "https://collector.example:443"},
		"http://collector.example/a/b/":                 {"http://collector.example/a/b/v1/traces", "http://collector.example:80"},
		"https://collector.example/ingest/SECRET_TOKEN": {"https://collector.example/ingest/SECRET_TOKEN/v1/traces", "https://collector.example:443"},
		"http://[::1]:4318":                             {"http://[::1]:4318/v1/traces", "http://[::1]:4318"},
	} {
		ep, err := ParseEndpoint(raw)
		if err != nil || ep.URL != want[0] || ep.Shown != want[1] || ep.Plain != strings.HasPrefix(raw, "http:") {
			t.Errorf("%s: %+v %v", raw, ep, err)
		}
	}
	for _, raw := range []string{"http://localhost:4318/v1/traces", "http://localhost:4318/x/v1/traces/", "https://user:pw@collector.example",
		"https://collector.example/?key=abc", "https://collector.example/?", "https://collector.example/#x", "file:///tmp/x", "::nope",
		"collector.example:4318", "http://", "localhost", "ftp://collector.example"} {
		_, err := ParseEndpoint(raw)
		if err == nil || strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "abc") || strings.Contains(err.Error(), "collector.example") {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if _, err := ParseEndpoint("http://localhost:4318/v1/traces"); err == nil || !strings.Contains(err.Error(), "base endpoint") {
		t.Errorf("signal path: %v", err)
	}
}

func env(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
}

func TestHeaders(t *testing.T) {
	h, err := Headers(env(map[string]string{EnvHeaders: " x-api-key = abc , other=a%20b,x-api-key=def"}))
	if err != nil || len(h) != 3 || h[0] != (Header{"x-api-key", "abc"}) || h[1] != (Header{"other", "a b"}) || h[2].Value != "def" {
		t.Errorf("headers: %+v %v", h, err)
	}
	if h, err := Headers(env(map[string]string{EnvTracesHeaders: "a=1", EnvHeaders: "b=2"})); err != nil || len(h) != 1 || h[0].Name != "a" {
		t.Errorf("traces variable first: %+v %v", h, err)
	}
	if h, err := Headers(env(map[string]string{EnvTracesHeaders: "", EnvHeaders: "b=2"})); err != nil || len(h) != 0 {
		t.Errorf("a set, empty traces variable: %+v %v", h, err)
	}
	if h, err := Headers(env(nil)); err != nil || h != nil {
		t.Errorf("none: %+v %v", h, err)
	}
	cases := map[string]string{
		"a=1,novalue":   "OTEL_EXPORTER_OTLP_HEADERS: entry 2: malformed",
		"k=%zz":         "OTEL_EXPORTER_OTLP_HEADERS: entry 1: malformed",
		"x api key=abc": "OTEL_EXPORTER_OTLP_HEADERS: entry 1: invalid name",
		"=abc":          "OTEL_EXPORTER_OTLP_HEADERS: entry 1: invalid name",
		"a=1,x-api-key=abc%0D%0AX-Injected%3A%201": "OTEL_EXPORTER_OTLP_HEADERS: entry 2: invalid value",
		"x=a%7Fb": "OTEL_EXPORTER_OTLP_HEADERS: entry 1: invalid value",
	}
	for _, name := range []string{"Content-Type", "content-length", "CONTENT-ENCODING", "hOsT", "Transfer-Encoding", "connection",
		"Keep-Alive", "proxy-connection", "te", "Trailer", "UPGRADE", "expect", "user-agent"} {
		cases[name+"=secretvalue"] = "OTEL_EXPORTER_OTLP_HEADERS: entry 1: reserved name"
	}
	for v, want := range cases {
		_, err := Headers(env(map[string]string{EnvHeaders: v}))
		var he *HeaderError
		if !errors.As(err, &he) || err.Error() != want {
			t.Errorf("%q: %v, want %s", v, err, want)
		}
	}
	if h, err := Headers(env(map[string]string{EnvHeaders: "x=tab%09ok"})); err != nil || h[0].Value != "tab\tok" {
		t.Errorf("tab: %+v %v", h, err)
	}
}

// collector is a test collector that answers with status and body and
// records what it received.
type collector struct {
	*httptest.Server
	requests atomic.Int32
	got      chan *http.Request
	body     chan []byte
}

func newCollector(t *testing.T, status int, body string) *collector {
	c := &collector{got: make(chan *http.Request, 4), body: make(chan []byte, 4)}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.requests.Add(1)
		b, _ := io.ReadAll(r.Body)
		c.got <- r
		c.body <- b
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(c.Close)
	return c
}

func endpoint(t *testing.T, base string) Endpoint {
	t.Helper()
	ep, err := ParseEndpoint(base)
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

func send(t *testing.T, base string, headers []Header, timeout time.Duration) (string, error) {
	t.Helper()
	return Send(context.Background(), endpoint(t, base), headers, []byte(`{"resourceSpans":[]}`), 4, timeout, "test")
}

func TestSendRequest(t *testing.T) {
	c := newCollector(t, 200, "{}")
	line, err := send(t, c.URL+"/custom", []Header{{"x-api-key", "abc"}, {"x-api-key", "def"}}, time.Second)
	shown := endpoint(t, c.URL).Shown
	if err != nil || line != "sent 4 spans to "+shown {
		t.Fatalf("send: %q %v", line, err)
	}
	r, body := <-c.got, <-c.body
	if r.Method != "POST" || r.URL.Path != "/custom/v1/traces" || r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("User-Agent") != "gogol/test" || strings.Join(r.Header.Values("X-Api-Key"), ",") != "abc,def" ||
		string(body) != `{"resourceSpans":[]}` {
		t.Errorf("request: %s %s %v %s", r.Method, r.URL.Path, r.Header, body)
	}
}

func TestResponses(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string // "" accepted
	}{
		{200, "{}", ""},
		{200, "", ""},
		{202, " \n\t ", ""},
		{200, `{"partialSuccess":null}`, ""},
		{200, `{"partialSuccess":{}}`, ""},
		{200, `{"partialSuccess":{"rejectedSpans":null,"errorMessage":null}}`, ""},
		{200, `{"partialSuccess":{"rejectedSpans":"0","extra":1},"other":{}}`, ""},
		{200, `{"partialSuccess":{"rejectedSpans":4}}`, "the collector rejected 4 of 4 spans"},
		{200, `{"partialSuccess":{"rejectedSpans":0,"errorMessage":"MARKER"}}`, "warning"},
		{200, `{"partialSuccess":{"rejectedSpans":3,"errorMessage":"MARKER"}}`, "the collector rejected 3 of 4 spans"},
		{200, `{"partialSuccess":{"rejectedSpans":"3"}}`, "the collector rejected 3 of 4 spans"},
		{200, `{"partialSuccess":`, "the response is not an OTLP/JSON response"},
		{200, `<html>MARKER</html>`, "the response is not an OTLP/JSON response"},
		{200, `[]`, "the response is not an OTLP/JSON response"},
		{200, `{} {}`, "the response is not an OTLP/JSON response"},
		{200, `{"partialSuccess":"invalid"}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":[]}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"errorMessage":5}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":-1}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":"-1"}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":1.5}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":1e2}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":"abc"}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":" 3"}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":"+3"}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":true}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":99999999999999999999}}`, "the response is not a valid OTLP/JSON response"},
		{200, `{"partialSuccess":{"rejectedSpans":5}}`, "the response is not a valid OTLP/JSON response"},
		{200, "{}" + strings.Repeat(" ", maxResponse-2), ""},
		{200, "{}" + strings.Repeat(" ", maxResponse-1), "the response is larger than 64 KiB"},
		{401, `{"echo":"abc"}`, "the collector answered HTTP 401"},
		{503, "MARKER", "the collector answered HTTP 503"},
	} {
		c := newCollector(t, tc.status, tc.body)
		line, err := send(t, c.URL, []Header{{"x-api-key", "abc"}}, time.Second)
		out := line
		if err != nil {
			out = err.Error()
		}
		switch {
		case tc.want == "" && (err != nil || !strings.HasPrefix(line, "sent 4 spans to ")):
			t.Errorf("%d %.40q: %s", tc.status, tc.body, out)
		case tc.want == "warning" && (err != nil || !strings.HasSuffix(line, "; the collector returned a warning")):
			t.Errorf("%d %.40q: %s", tc.status, tc.body, out)
		case tc.want != "" && tc.want != "warning" && (err == nil || out != tc.want):
			t.Errorf("%d %.40q: %s, want %s", tc.status, tc.body, out, tc.want)
		}
		if strings.Contains(out, "MARKER") || strings.Contains(out, "abc") {
			t.Errorf("collector text printed: %s", out)
		}
		if n := c.requests.Load(); n != 1 {
			t.Errorf("%d requests", n)
		}
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	other := newCollector(t, 200, "{}")
	c := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/traces", http.StatusFound)
	}))
	defer c.Close()
	_, err := send(t, c.URL, []Header{{"x-api-key", "abc"}}, time.Second)
	if err == nil || err.Error() != "the collector answered HTTP 302; redirects are not followed" || other.requests.Load() != 0 {
		t.Errorf("redirect: %v, %d requests to the other host", err, other.requests.Load())
	}
}

func TestBodyCutShort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 4096)
		conn.Read(buf)
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: application/json\r\n\r\n{\"partial\"")
		conn.Close()
	}()
	_, err = send(t, "http://"+ln.Addr().String()+"/ingest/SECRET_TOKEN", nil, time.Second)
	want := "could not read the response from http://" + ln.Addr().String()
	if err == nil || err.Error() != want {
		t.Errorf("cut body: %v, want %s", err, want)
	}
}

// Failures name the endpoint by scheme, host and port only.
func TestDiagnosticsWithoutPath(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	_, err := send(t, slow.URL+"/ingest/SECRET_TOKEN", nil, 200*time.Millisecond)
	if err == nil || err.Error() != "no answer within 200ms" {
		t.Errorf("timeout: %v", err)
	}

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, err = send(t, "http://"+addr+"/ingest/SECRET_TOKEN", nil, time.Second)
	if err == nil || err.Error() != "could not connect to http://"+addr {
		t.Errorf("refused: %v", err)
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	_, err = send(t, tlsSrv.URL+"/ingest/SECRET_TOKEN", nil, time.Second)
	if err == nil || err.Error() != "TLS handshake with "+endpoint(t, tlsSrv.URL).Shown+" failed" {
		t.Errorf("TLS: %v", err)
	}

	c := newCollector(t, 503, "")
	_, err = send(t, c.URL+"/ingest/SECRET_TOKEN", nil, time.Second)
	if err == nil || err.Error() != "the collector answered HTTP 503" {
		t.Errorf("503: %v", err)
	}
	ok := newCollector(t, 200, "")
	line, err := send(t, ok.URL+"/ingest/SECRET_TOKEN", nil, time.Second)
	for _, s := range []string{line, errString(err)} {
		if strings.Contains(s, "SECRET_TOKEN") || strings.Contains(s, "ingest") {
			t.Errorf("path printed: %s", s)
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// A request is sent once even when Go's transport would resend it: a
// reused connection that the collector closes after reading the request,
// with an Idempotency-Key header that makes Go treat a POST as safe to
// repeat, fails the send instead of reaching the collector twice.
func TestNoTransportRetry(t *testing.T) {
	for _, key := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var requests atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					br := bufio.NewReader(c)
					for {
						req, err := http.ReadRequest(br)
						if err != nil {
							return
						}
						io.Copy(io.Discard, req.Body)
						if requests.Add(1) == 2 {
							return // read the request, close without an answer
						}
						io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
					}
				}(conn)
			}
		}()
		h := []Header{{key, "k1"}}
		if _, err := send(t, "http://"+ln.Addr().String(), h, 2*time.Second); err != nil {
			t.Fatalf("%s: first send: %v", key, err)
		}
		_, err = send(t, "http://"+ln.Addr().String(), h, 2*time.Second)
		time.Sleep(100 * time.Millisecond)
		if n := requests.Load(); n != 2 || err == nil {
			t.Errorf("%s: %d requests reached the collector, second send: %v", key, n, err)
		}
		ln.Close()
	}
}
