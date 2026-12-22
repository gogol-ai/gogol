//go:build unix

package telemetry

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxResponse is the largest response body accepted (D13); one byte more is
// read to tell a body of exactly this size from a longer one.
const maxResponse = 64 << 10

// The header variables, in the order they are looked up (D13).
const (
	EnvTracesHeaders = "OTEL_EXPORTER_OTLP_TRACES_HEADERS"
	EnvHeaders       = "OTEL_EXPORTER_OTLP_HEADERS"
)

// Endpoint is a checked --endpoint: URL is where the trace is posted, Shown
// what diagnostics print of it (scheme, host and port, never the path).
type Endpoint struct {
	URL   string
	Shown string
	Plain bool // scheme http
}

// ParseEndpoint checks an OTLP/HTTP base endpoint and appends /v1/traces
// (D13). Its errors never quote the URL, which can hold credentials.
func ParseEndpoint(raw string) (Endpoint, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return Endpoint{}, errors.New("--endpoint must be an http or https URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return Endpoint{}, errors.New("--endpoint must not contain user info, a query or a fragment; give credentials in " + EnvHeaders)
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	if path == "/v1/traces" || strings.HasSuffix(path, "/v1/traces") {
		return Endpoint{}, errors.New("--endpoint is the base endpoint: give it without /v1/traces, which gogol appends")
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return Endpoint{
		URL:   u.Scheme + "://" + u.Host + path + "/v1/traces",
		Shown: u.Scheme + "://" + net.JoinHostPort(u.Hostname(), port),
		Plain: u.Scheme == "http",
	}, nil
}

// Header is one request header from the environment.
type Header struct{ Name, Value string }

// reserved are the header names gogol or Go set, compared in canonical
// form (D13).
var reserved = map[string]bool{}

func init() {
	for _, n := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Host", "Transfer-Encoding",
		"Connection", "Keep-Alive", "Proxy-Connection", "TE", "Trailer", "Upgrade", "Expect", "User-Agent"} {
		reserved[strings.ToLower(n)] = true
	}
}

// token matches an HTTP token (RFC 9110).
var token = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+\\-.^_`|~]+$")

// HeaderError is a header entry that failed a check: the variable, the
// entry's 1-based position and the category, never its text.
type HeaderError struct {
	Var      string
	Entry    int
	Category string
}

func (e *HeaderError) Error() string {
	return fmt.Sprintf("%s: entry %d: %s", e.Var, e.Entry, e.Category)
}

// Headers reads the request headers from OTEL_EXPORTER_OTLP_TRACES_HEADERS,
// or when it is unset from OTEL_EXPORTER_OTLP_HEADERS, and checks every
// entry (D13). lookup is os.LookupEnv in production.
func Headers(lookup func(string) (string, bool)) ([]Header, error) {
	name := EnvTracesHeaders
	v, ok := lookup(name)
	if !ok {
		name = EnvHeaders
		v, _ = lookup(name)
	}
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	var out []Header
	for i, entry := range strings.Split(v, ",") {
		fail := func(cat string) ([]Header, error) { return nil, &HeaderError{Var: name, Entry: i + 1, Category: cat} }
		k, val, found := strings.Cut(entry, "=")
		if !found {
			return fail("malformed")
		}
		dec, err := url.PathUnescape(strings.TrimSpace(val))
		if err != nil {
			return fail("malformed")
		}
		k = strings.TrimSpace(k)
		if !token.MatchString(k) {
			return fail("invalid name")
		}
		for _, c := range []byte(dec) {
			if (c < 0x20 && c != '\t') || c == 0x7f {
				return fail("invalid value")
			}
		}
		if reserved[strings.ToLower(k)] {
			return fail("reserved name")
		}
		out = append(out, Header{Name: k, Value: dec})
	}
	return out, nil
}

// SendError is a failed send; its message is gogol's own fixed text.
type SendError struct{ msg string }

func (e *SendError) Error() string { return e.msg }

func sendErr(format string, a ...any) error { return &SendError{msg: fmt.Sprintf(format, a...)} }

// Send posts body, a trace of n spans, to ep in one request (D13): no
// retry, no redirect followed. It returns the line to print on success;
// every error is a *SendError whose text holds no response body, collector
// message, header value or Go error.
func Send(ctx context.Context, ep Endpoint, headers []Header, body []byte, n int, timeout time.Duration, version string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(body))
	if err != nil {
		return "", sendErr("could not connect to %s", ep.Shown)
	}
	// Without GetBody Go's transport cannot resend the request: it would
	// otherwise repeat a POST after a reused connection fails when an
	// Idempotency-Key or X-Idempotency-Key header marks it as safe to
	// repeat (D13: one request, no retry).
	req.GetBody = nil
	for _, h := range headers {
		req.Header.Add(h.Name, h.Value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gogol/"+version)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case timedOut(ctx, err):
			return "", sendErr("no answer within %s", timeout)
		case tlsFailure(err):
			return "", sendErr("TLS handshake with %s failed", ep.Shown)
		}
		return "", sendErr("could not connect to %s", ep.Shown)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", sendErr("the collector answered HTTP %d; redirects are not followed", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", sendErr("the collector answered HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		if timedOut(ctx, err) {
			return "", sendErr("no answer within %s", timeout)
		}
		return "", sendErr("could not read the response from %s", ep.Shown)
	}
	if len(data) > maxResponse {
		return "", sendErr("the response is larger than 64 KiB")
	}
	rejected, warning, err := judge(data, n)
	if err != nil {
		return "", err
	}
	if rejected > 0 {
		return "", sendErr("the collector rejected %d of %d spans", rejected, n)
	}
	line := fmt.Sprintf("sent %d spans to %s", n, ep.Shown)
	if warning {
		line += "; the collector returned a warning"
	}
	return line, nil
}

// timedOut reports whether err ended the request because its deadline
// passed.
func timedOut(ctx context.Context, err error) bool {
	var ne net.Error
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}

// tlsFailure reports whether err is a failed TLS handshake.
func tlsFailure(err error) bool {
	var (
		verify *tls.CertificateVerificationError
		record tls.RecordHeaderError
		alert  tls.AlertError
		ua     x509.UnknownAuthorityError
		host   x509.HostnameError
		inv    x509.CertificateInvalidError
	)
	return errors.As(err, &verify) || errors.As(err, &record) || errors.As(err, &alert) ||
		errors.As(err, &ua) || errors.As(err, &host) || errors.As(err, &inv)
}

// decimal is an unsigned integer as the protobuf JSON mapping writes one:
// digits only.
var decimal = regexp.MustCompile(`^[0-9]+$`)

// judge applies the response rules (D13) to a 2xx body of a request of n
// spans: the rejected count and whether the collector returned a warning.
func judge(data []byte, n int) (rejected int64, warning bool, err error) {
	notOTLP := sendErr("the response is not an OTLP/JSON response")
	invalid := sendErr("the response is not a valid OTLP/JSON response")
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return 0, false, nil
	}
	var top map[string]json.RawMessage
	if trimmed[0] != '{' || json.Unmarshal(trimmed, &top) != nil {
		return 0, false, notOTLP
	}
	ps, ok := top["partialSuccess"]
	if !ok || isNull(ps) {
		return 0, false, nil
	}
	var fields map[string]json.RawMessage
	if b := bytes.TrimSpace(ps); len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &fields) != nil {
		return 0, false, invalid
	}
	if raw, ok := fields["rejectedSpans"]; ok && !isNull(raw) {
		digits := string(bytes.TrimSpace(raw))
		if strings.HasPrefix(digits, `"`) {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return 0, false, invalid
			}
			digits = s
		}
		if !decimal.MatchString(digits) {
			return 0, false, invalid
		}
		r, perr := strconv.ParseInt(digits, 10, 64)
		if perr != nil || r > int64(n) {
			return 0, false, invalid
		}
		rejected = r
	}
	if raw, ok := fields["errorMessage"]; ok && !isNull(raw) {
		var msg string
		if json.Unmarshal(raw, &msg) != nil {
			return 0, false, invalid
		}
		warning = msg != ""
	}
	return rejected, warning && rejected == 0, nil
}

// isNull reports whether raw is the JSON literal null.
func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }
