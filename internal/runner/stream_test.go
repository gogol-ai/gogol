package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// feed writes data to a fresh reader in chunks of the given size (0: one
// write) and returns its response.
func feed(o Output, limit int, data []byte, chunk int) (*StreamReader, Response, error) {
	r := NewStreamReader(o, limit)
	if chunk <= 0 {
		chunk = len(data) + 1
	}
	for len(data) > 0 {
		n := min(chunk, len(data))
		if w, err := r.Write(data[:n]); w != n || err != nil {
			panic(fmt.Sprintf("Write = %d, %v", w, err))
		}
		data = data[n:]
	}
	resp, err := r.Response()
	return r, resp, err
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// A reply reads the same whether it arrives in one write or one byte at a
// time, for every JSON-lines fixture and mapping.
func TestStreamSameAsWholeOutput(t *testing.T) {
	claude := builtin(t, "claude").Output
	codex := builtin(t, "codex").Output
	cases := []struct {
		o    Output
		file string
	}{
		{jsonlOut, "events.jsonl"},
		{codex, "codex-events.jsonl"},
		{claude, "claude-stream-success.jsonl"},
		{claude, "claude-stream-resume.jsonl"},
		{claude, "claude-stream-cut.jsonl"},
		{claude, "claude-stream-budget.jsonl"},
		{claude, "claude-stream-rejected.jsonl"},
		{claude, "claude-stream-auth-error.jsonl"},
		{claude, "claude-stream-after-result.jsonl"},
	}
	for _, c := range cases {
		data := fixture(t, c.file)
		whole, werr := ParseResponse(c.o, data)
		for _, chunk := range []int{1, 7, 4096} {
			_, got, err := feed(c.o, 0, data, chunk)
			if !reflect.DeepEqual(got, whole) || errText(err) != errText(werr) {
				t.Errorf("%s in chunks of %d: %+v, %v; whole output: %+v, %v", c.file, chunk, got, err, whole, werr)
			}
		}
	}
}

// Every split point of every line gives the same reply.
func TestStreamEverySplit(t *testing.T) {
	o := builtin(t, "claude").Output
	data := fixture(t, "claude-stream-after-result.jsonl")
	want, werr := ParseResponse(o, data)
	if werr != nil || want.Text != "ok" {
		t.Fatalf("whole: %+v %v", want, werr)
	}
	for i := 0; i <= len(data); i++ {
		r := NewStreamReader(o, 0)
		_, _ = r.Write(data[:i])
		_, _ = r.Write(data[i:])
		got, err := r.Response()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("split at %d: %+v, %v", i, got, err)
		}
	}
}

var textOut = Output{Format: FormatJSONL, Text: &Field{Path: "t"}}

func TestStreamLineLimit(t *testing.T) {
	line := func(n int) string { // a JSON line of exactly n bytes
		s := `{"t":"` + strings.Repeat("x", n-8) + `"}`
		if len(s) != n {
			panic(len(s))
		}
		return s
	}
	for _, chunk := range []int{0, 1, 5} {
		// Exactly at the limit: read.
		_, r, err := feed(textOut, 40, []byte(line(40)+"\n"), chunk)
		if err != nil || len(r.Text) != 32 || r.OverLimitLines != 0 {
			t.Errorf("at the limit (chunk %d): %+v %v", chunk, r, err)
		}
		// One byte over: skipped and counted, never partly read; the next
		// line is read.
		_, r, err = feed(textOut, 40, []byte(line(41)+"\n"+`{"t":"next"}`+"\n"), chunk)
		if err != nil || r.Text != "next" || r.OverLimitLines != 1 || r.SkippedLines != 0 {
			t.Errorf("over the limit (chunk %d): %+v %v", chunk, r, err)
		}
		// An unterminated last line over the limit.
		_, r, err = feed(textOut, 40, []byte(`{"t":"first"}`+"\n"+line(41)), chunk)
		if err != nil || r.Text != "first" || r.OverLimitLines != 1 {
			t.Errorf("unterminated over the limit (chunk %d): %+v %v", chunk, r, err)
		}
	}
	// The only result line over the limit: the stream has no result, and
	// the error says lines were skipped.
	o := builtin(t, "claude").Output
	big := `{"type":"result","result":"` + strings.Repeat("y", 100) + `"}`
	_, r, err := feed(o, 50, []byte(`{"type":"system"}`+"\n"+big+"\n"), 3)
	if err == nil || !strings.Contains(err.Error(), "the stream ended without a type=result line") ||
		!strings.Contains(err.Error(), "1 line(s) over the line limit") || r.OverLimitLines != 1 {
		t.Fatalf("result over the limit: %+v %v", r, err)
	}
}

func TestStreamLineEndings(t *testing.T) {
	for name, body := range map[string]string{
		"crlf":         "{\"t\":\"a\"}\r\n{\"t\":\"b\"}\r\n",
		"empty lines":  "\n\n{\"t\":\"a\"}\n\n   \n{\"t\":\"b\"}\n\n",
		"unterminated": "{\"t\":\"a\"}\n{\"t\":\"b\"}",
	} {
		for _, chunk := range []int{0, 1} {
			_, r, err := feed(textOut, 0, []byte(body), chunk)
			if err != nil || r.Text != "b" || r.SkippedLines != 0 {
				t.Errorf("%s (chunk %d): %+v %v", name, chunk, r, err)
			}
		}
	}
	// Non-JSON lines are counted, not read.
	_, r, err := feed(textOut, 0, []byte("warning\n{\"t\":\"a\"}\nnot json either\n"), 1)
	if err != nil || r.Text != "a" || r.SkippedLines != 2 {
		t.Errorf("non-JSON: %+v %v", r, err)
	}
	// Writes after the response are ignored.
	sr, _, _ := feed(textOut, 0, []byte(`{"t":"a"}`), 0)
	_, _ = sr.Write([]byte("\n{\"t\":\"late\"}\n"))
	if r, _ := sr.Response(); r.Text != "a" {
		t.Errorf("late write read: %+v", r)
	}
}

func TestStreamTailKeepsWholeLines(t *testing.T) {
	var b bytes.Buffer
	for i := 0; b.Len() < 3*TailBytes; i++ {
		fmt.Fprintf(&b, `{"type":"user","n":%d,"pad":"%s"}`+"\n", i, strings.Repeat("p", 1000))
	}
	b.WriteString(`{"type":"result","result":"done"}` + "\n")
	sr, r, err := feed(builtin(t, "claude").Output, 0, b.Bytes(), 4093)
	if err != nil || r.Text != "done" {
		t.Fatalf("%+v %v", r, err)
	}
	tail := sr.Tail()
	if len(tail) == 0 || len(tail) > TailBytes || !bytes.HasSuffix(tail, []byte(`{"type":"result","result":"done"}`+"\n")) {
		t.Fatalf("tail of %d bytes ends %q", len(tail), tail[max(0, len(tail)-60):])
	}
	if !bytes.HasSuffix(b.Bytes(), tail) {
		t.Fatal("tail is not the end of the stream")
	}
	for _, ln := range bytes.Split(bytes.TrimSuffix(tail, []byte("\n")), []byte("\n")) {
		if !json.Valid(ln) {
			t.Fatalf("tail holds a partial line: %.60q", ln)
		}
	}
	// A last line longer than the tail leaves no partial line in it.
	sr, _, _ = feed(textOut, 0, []byte(`{"t":"a"}`+"\n"+`{"t":"`+strings.Repeat("z", TailBytes)+`"}`+"\n"), 0)
	if len(sr.Tail()) != 0 {
		t.Fatalf("tail = %d bytes", len(sr.Tail()))
	}
	// An unterminated last line ends the tail as a whole line.
	sr, _, _ = feed(textOut, 0, []byte(`{"t":"a"}`+"\n"+`{"t":"b"}`), 0)
	if got := string(sr.Tail()); got != "{\"t\":\"a\"}\n{\"t\":\"b\"}\n" {
		t.Fatalf("tail = %q", got)
	}
}

// claudeShapedStream returns about size bytes of user events followed by
// the recorded result line.
func claudeShapedStream(tb testing.TB, size int) []byte {
	lines := bytes.Split(bytes.TrimSpace(fixture(tb, "claude-stream-resume.jsonl")), []byte("\n"))
	var b bytes.Buffer
	for b.Len() < size {
		b.Write(lines[4]) // a user event with a tool result
		b.WriteByte('\n')
		b.Write(lines[1]) // an assistant event with a tool call
		b.WriteByte('\n')
	}
	b.Write(lines[len(lines)-2]) // the result
	b.WriteByte('\n')
	return b.Bytes()
}

func TestStreamLargeClaudeStream(t *testing.T) {
	if testing.Short() {
		t.Skip("30 MiB stream")
	}
	data := claudeShapedStream(t, 30<<20)
	_, r, err := feed(builtin(t, "claude").Output, 10<<20, data, 32<<10)
	if err != nil || r.Text != "hi" || r.Session != recordedSession || r.Cost == nil || *r.Cost != 0.00125354 {
		t.Fatalf("%+v %v", r, err)
	}
}

// BenchmarkStreamReader reports the cost of reading a claude-shaped stream
// per MiB (ns/op is per MiB: the input is 1 MiB).
func BenchmarkStreamReader(b *testing.B) {
	data := claudeShapedStream(b, 1<<20)
	o := builtin(b, "claude").Output
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		r := NewStreamReader(o, 10<<20)
		for p := data; len(p) > 0; {
			n := min(32<<10, len(p))
			_, _ = r.Write(p[:n])
			p = p[n:]
		}
		if resp, err := r.Response(); err != nil || resp.Text != "hi" {
			b.Fatal(resp, err)
		}
	}
}
