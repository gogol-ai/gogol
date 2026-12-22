package runner

import (
	"strconv"
	"strings"
	"testing"
)

const usageRunnerHead = "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\n"

func i64(v int64) *int64 { return &v }

func eqCount(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func eqUsage(a, b *Usage) bool {
	if a == nil || b == nil {
		return a == b
	}
	return eqCount(a.Input, b.Input) && eqCount(a.CacheRead, b.CacheRead) && eqCount(a.CacheWrite, b.CacheWrite) &&
		eqCount(a.Output, b.Output) && eqCount(a.Reasoning, b.Reasoning)
}

func usageString(u *Usage) string {
	if u == nil {
		return "<nil>"
	}
	f := func(p *int64) string {
		if p == nil {
			return "?"
		}
		return strconv.FormatInt(*p, 10)
	}
	return "in=" + f(u.Input) + " cr=" + f(u.CacheRead) + " cw=" + f(u.CacheWrite) + " out=" + f(u.Output) + " rs=" + f(u.Reasoning)
}

// Token usage mapping, validation scenarios.
func TestUsageMappingValidation(t *testing.T) {
	cases := []struct{ name, output, want string }{
		{"usage without output", "output: {format: json, text: r, usage: {input: in}}", "output.usage.output is required"},
		{"usage without input", "output: {format: json, text: r, usage: {output: out}}", "output.usage.input is required"},
		{"misspelled key", "output: {format: json, text: r, usage: {input: in, output: out, cached_input: c}}", `field "cached_input" not found in output.usage`},
		{"usage with text format", "output: {format: text, usage: {input: in, output: out}}", "output.usage: not allowed with format text"},
		{"where with json", "output: {format: json, text: r, usage: {input: {path: in, where: {type: t}}, output: out}}", "output.usage.input: where is only allowed with format jsonl"},
		{"bad path", "output: {format: json, text: r, usage: {input: a..b, output: out}}", `output.usage.input: invalid path "a..b"`},
		{"bad flag", "output: {format: json, text: r, usage: {input: in, output: out, input_includes_cache: maybe}}", "not true or false"},
	}
	for _, c := range cases {
		_, err := decode(t, usageRunnerHead+c.output+"\n")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := decode(t, usageRunnerHead+"output: {format: json, text: r, usage: {input: in, output: out, cache_read: cr, cache_write: cw, reasoning: rs, input_includes_cache: true}}\n"); err != nil {
		t.Fatal(err)
	}
}

const turnUsageRunner = usageRunnerHead + `output:
  format: jsonl
  text: {path: item.text, where: {type: item.completed}}
  usage:
    input: {path: usage.input_tokens, where: {type: turn.completed}}
    output: {path: usage.output_tokens, where: {type: turn.completed}}
`

// Usage from a JSON-lines event.
func TestUsageFromJSONLinesEvent(t *testing.T) {
	s, err := decode(t, turnUsageRunner)
	if err != nil {
		t.Fatal(err)
	}
	out := `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}
{"type":"item.completed","item":{"text":"done"}}
{"type":"turn.completed","usage":{"input_tokens":900,"output_tokens":40}}
`
	r, err := ParseResponse(s.Output, []byte(out))
	if err != nil {
		t.Fatal(err)
	}
	want := &Usage{Input: i64(900), Output: i64(40)}
	if !eqUsage(r.Usage, want) || r.UsageNote != "" {
		t.Fatalf("usage = %s note %q", usageString(r.Usage), r.UsageNote)
	}
}

func codexLike(t *testing.T) *Spec {
	t.Helper()
	s, err := decode(t, usageRunnerHead+`output:
  format: jsonl
  text: {path: item.text, where: {type: item.completed}}
  usage:
    input: {path: usage.input_tokens, where: {type: turn.completed}}
    cache_read: {path: usage.cached_input_tokens, where: {type: turn.completed}}
    cache_write: {path: usage.cache_write_input_tokens, where: {type: turn.completed}}
    output: {path: usage.output_tokens, where: {type: turn.completed}}
    reasoning: {path: usage.reasoning_output_tokens, where: {type: turn.completed}}
    input_includes_cache: true
`)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The usage line of a real codex review.
const realCodexReviewUsage = `{"type":"turn.completed","usage":{"input_tokens":78555,"cached_input_tokens":64128,"cache_write_input_tokens":0,"output_tokens":253,"reasoning_output_tokens":0}}`

// Input that includes the cache; Codex review usage.
func TestUsageInputIncludesCache(t *testing.T) {
	s := codexLike(t)
	r, err := ParseResponse(s.Output, []byte(`{"type":"item.completed","item":{"text":"VERDICT: pass"}}`+"\n"+realCodexReviewUsage+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := &Usage{Input: i64(14427), CacheRead: i64(64128), CacheWrite: i64(0), Output: i64(253), Reasoning: i64(0)}
	if !eqUsage(r.Usage, want) {
		t.Fatalf("usage = %s", usageString(r.Usage))
	}
}

// Same result as after exit.
func TestUsageStreamEqualsWhole(t *testing.T) {
	s := codexLike(t)
	out := []byte(`{"type":"thread.started","thread_id":"t"}` + "\n" + `{"type":"item.completed","item":{"text":"ok"}}` + "\n" + realCodexReviewUsage + "\n")
	whole, err := ParseResponse(s.Output, out)
	if err != nil {
		t.Fatal(err)
	}
	sr := NewStreamReader(s.Output, 0)
	for i := 0; i < len(out); i += 7 {
		end := min(i+7, len(out))
		_, _ = sr.Write(out[i:end])
	}
	chunked, err := sr.Response()
	if err != nil {
		t.Fatal(err)
	}
	if whole.Usage == nil || !eqUsage(whole.Usage, chunked.Usage) {
		t.Fatalf("whole %s, chunked %s", usageString(whole.Usage), usageString(chunked.Usage))
	}
}

// Fractional count, Cached above input, and other unreadable values.
func TestUsageUnreadable(t *testing.T) {
	s := codexLike(t)
	cases := []struct{ line, want string }{
		{`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":12.5}}`, "output.usage.output"},
		{`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":150,"output_tokens":1}}`, "the cached tokens (150 read + written) exceed the input (100)"},
		{`{"type":"turn.completed","usage":{"input_tokens":-1,"output_tokens":1}}`, "output.usage.input"},
		{`{"type":"turn.completed","usage":{"input_tokens":"7","output_tokens":1}}`, `output.usage.input (the last type=turn.completed line at "usage.input_tokens") is "7"`},
		{`{"type":"turn.completed","usage":{"input_tokens":1e17,"output_tokens":1}}`, "output.usage.input"},
		{`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":{"n":1}}}`, "an object or array"},
	}
	for _, c := range cases {
		r, err := ParseResponse(s.Output, []byte(`{"type":"item.completed","item":{"text":"ok"}}`+"\n"+c.line+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if r.Usage != nil || !strings.Contains(r.UsageNote, c.want) {
			t.Errorf("%s: usage %s note %q, want %q", c.line, usageString(r.Usage), r.UsageNote, c.want)
		}
	}
	// 2^53 itself is readable.
	r, _ := ParseResponse(s.Output, []byte(`{"type":"item.completed","item":{"text":"ok"}}`+"\n"+`{"type":"turn.completed","usage":{"input_tokens":9007199254740992,"output_tokens":0}}`+"\n"))
	if r.Usage == nil || *r.Usage.Input != 1<<53 {
		t.Fatalf("2^53: %s %q", usageString(r.Usage), r.UsageNote)
	}
}

// A reply without any usage value, and a mapping without usage, give nil.
func TestUsageAbsentIsUnknown(t *testing.T) {
	s := codexLike(t)
	r, err := ParseResponse(s.Output, []byte(`{"type":"item.completed","item":{"text":"ok"}}`+"\n"))
	if err != nil || r.Usage != nil || r.UsageNote != "" {
		t.Fatalf("r=%+v err=%v", r, err)
	}
	// Only output reported: input unknown, not zero.
	r, _ = ParseResponse(s.Output, []byte(`{"type":"item.completed","item":{"text":"ok"}}`+"\n"+`{"type":"turn.completed","usage":{"output_tokens":3}}`+"\n"))
	if r.Usage == nil || r.Usage.Input != nil || r.Usage.CacheRead != nil || *r.Usage.Output != 3 {
		t.Fatalf("partial: %s", usageString(r.Usage))
	}
	plain, err := decode(t, usageRunnerHead+"output: {format: json, text: r}\n")
	if err != nil {
		t.Fatal(err)
	}
	r, err = ParseResponse(plain.Output, []byte(`{"r":"ok","usage":{"input_tokens":5}}`))
	if err != nil || r.Usage != nil {
		t.Fatalf("no mapping: %+v %v", r, err)
	}
}

// A json-format runner reads usage from the single object.
func TestUsageJSONFormat(t *testing.T) {
	s, err := decode(t, usageRunnerHead+"output: {format: json, text: r, usage: {input: u.i, output: u.o, cache_read: u.c}}\n")
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseResponse(s.Output, []byte(`{"r":"ok","u":{"i":10,"o":2,"c":0}}`))
	if err != nil || !eqUsage(r.Usage, &Usage{Input: i64(10), Output: i64(2), CacheRead: i64(0)}) {
		t.Fatalf("%s %v", usageString(r.Usage), err)
	}
}

// Recorded claude stream, Continued claude session, Recorded codex stream.
func TestBuiltinUsageRecordedStreams(t *testing.T) {
	claude := builtin(t, "claude")
	r, err := ParseResponse(claude.Output, fixture(t, "claude-stream-success.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (&Usage{Input: i64(2), CacheRead: i64(1670), CacheWrite: i64(2732), Output: i64(4), Reasoning: i64(0)}); !eqUsage(r.Usage, want) || r.Cost == nil || *r.Cost != 0.0005653 {
		t.Fatalf("claude success: usage %s cost %v", usageString(r.Usage), r.Cost)
	}
	r, err = ParseResponse(claude.Output, fixture(t, "claude-stream-resume.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (&Usage{Input: i64(4), CacheRead: i64(10124), CacheWrite: i64(2738), Output: i64(78), Reasoning: i64(0)}); !eqUsage(r.Usage, want) {
		t.Fatalf("claude resume: usage %s (want 78 output tokens, not the cumulative 82)", usageString(r.Usage))
	}
	codex := builtin(t, "codex")
	if !codex.Output.Usage.InputIncludesCache || codex.Output.Cost != nil {
		t.Fatalf("codex mapping: %+v", codex.Output)
	}
	r, err = ParseResponse(codex.Output, fixture(t, "codex-events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if want := (&Usage{Input: i64(7935), CacheRead: i64(34816), CacheWrite: i64(0), Output: i64(92), Reasoning: i64(0)}); !eqUsage(r.Usage, want) || r.Cost != nil {
		t.Fatalf("codex: usage %s cost %v", usageString(r.Usage), r.Cost)
	}
	// The line of a real codex review.
	r, _ = ParseResponse(codex.Output, []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"VERDICT: pass"}}`+"\n"+realCodexReviewUsage+"\n"))
	if want := (&Usage{Input: i64(14427), CacheRead: i64(64128), CacheWrite: i64(0), Output: i64(253), Reasoning: i64(0)}); !eqUsage(r.Usage, want) {
		t.Fatalf("codex review: %s", usageString(r.Usage))
	}
}
