package runner

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
)

const liveRunner = `name: x
custom_program: true
command: [x, "{prompt}"]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
`

// The scenarios of "Live usage mapping" and "Live input excludes cached
// tokens".
func TestLiveUsageMapping(t *testing.T) {
	ok, err := decode(t, liveRunner+"  live_usage: {where: {type: assistant}, id: message.id, model: message.model, input: message.usage.input_tokens, output: message.usage.output_tokens}\n")
	if err != nil {
		t.Fatal(err)
	}
	if u := ok.Output.LiveUsage; u == nil || u.ID != "message.id" || u.Model != "message.model" || u.Where["type"] != "assistant" {
		t.Fatalf("live_usage = %+v", ok.Output.LiveUsage)
	}
	if _, err := decode(t, liveRunner+"  live_usage: {where: {type: a}, input: i, output: o}\n"); err != nil {
		t.Errorf("without id: %v", err)
	}
	cases := map[string]struct{ yaml, want string }{
		"missing where":  {"  live_usage: {input: i, output: o}\n", "output.live_usage.where is required"},
		"misspelled key": {"  live_usage: {where: {type: a}, input: i, output: o, cached_input: c}\n", `"cached_input" not found in output.live_usage`},
		"other format":   {"  live_usage: {where: {type: a}, input: i, output: o}\n", "live usage needs format jsonl"},
		"no input":       {"  live_usage: {where: {type: a}, output: o}\n", "output.live_usage.input is required"},
		"no output":      {"  live_usage: {where: {type: a}, input: i}\n", "output.live_usage.output is required"},
		"bad path":       {"  live_usage: {where: {type: a}, input: i..j, output: o}\n", `output.live_usage.input: invalid path "i..j"`},
		"bad id":         {"  live_usage: {where: {type: a}, id: .x, input: i, output: o}\n", `output.live_usage.id: invalid path`},
		"bad where":      {"  live_usage: {where: {a..b: c}, input: i, output: o}\n", "invalid where path"},
		"inclusive":      {"  live_usage: {where: {type: a}, input: i, output: o, input_includes_cache: true}\n", "live usage needs an input count that excludes cached tokens"},
		"not a mapping":  {"  live_usage: [a]\n", "output.live_usage must be a mapping"},
	}
	for name, c := range cases {
		y := liveRunner + c.yaml
		if name == "other format" {
			y = strings.Replace(y, "format: jsonl", "format: json", 1)
			y = strings.Replace(y, "{path: result, where: {type: result}}", "result", 1)
		}
		_, err := decode(t, y)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// A definition without live_usage freezes to the same JSON as before the
// field existed.
func TestLiveUsageOmitted(t *testing.T) {
	s, err := decode(t, liveRunner)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s.Output)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("live_usage")) {
		t.Errorf("frozen output mentions live_usage: %s", b)
	}
	want := `{"format":"jsonl","text":{"path":"result","where":{"type":"result"}}}`
	if string(b) != want {
		t.Errorf("frozen output = %s, want %s", b, want)
	}
}

// liveOut is a mapping with id and model, as the built-in claude runner's.
func liveOut(withID, withModel bool) Output {
	o := Output{Format: FormatJSONL, Text: &Field{Path: "result", Where: map[string]string{"type": "result"}},
		LiveUsage: &LiveUsageMapping{Where: map[string]string{"type": "assistant"},
			Input: "u.in", CacheRead: "u.cr", CacheWrite: "u.cw", Output: "u.out"}}
	if withID {
		o.LiveUsage.ID = "id"
	}
	if withModel {
		o.LiveUsage.Model = "model"
	}
	return o
}

// lines joins JSON lines into a stream.
func lines(ls ...string) []byte { return []byte(strings.Join(ls, "\n") + "\n") }

// liveRun feeds data in chunks and returns the final live usage and the
// usage passed after every matching line.
func liveRun(t *testing.T, o Output, limit int, data []byte, chunk int) (executor.LiveUsage, []executor.LiveUsage) {
	t.Helper()
	r := NewStreamReader(o, limit)
	var seen []executor.LiveUsage
	r.OnLiveUsage(func(u executor.LiveUsage) { seen = append(seen, u) })
	if chunk <= 0 {
		chunk = len(data) + 1
	}
	for d := data; len(d) > 0; {
		n := min(chunk, len(d))
		r.Write(d[:n])
		d = d[n:]
	}
	_, _ = r.Response()
	u, ok := r.LiveUsage()
	if !ok {
		t.Fatal("no live usage for a mapping that declares it")
	}
	return u, seen
}

func counts(in, cr, cw, out int64) executor.LiveCounts {
	return executor.LiveCounts{Input: in, CacheRead: cr, CacheWrite: cw, Output: out}
}

// "Live usage of a running agent run".
func TestLiveUsageSums(t *testing.T) {
	data := lines(
		`{"type":"assistant","id":"m1","model":"m","u":{"in":2,"cr":3761,"out":1}}`,
		`{"type":"user","u":{"in":1000}}`,
		`{"type":"assistant","id":"m2","model":"m","u":{"in":2,"cr":6363,"out":1}}`,
	)
	u, _ := liveRun(t, liveOut(true, true), 0, data, 0)
	if got := u.Models["m"]; got != counts(4, 10124, 0, 2) || u.Lines != 2 || u.Discarded != 0 {
		t.Errorf("two messages: %+v", u)
	}
	// One message printed twice counts once, with the largest value.
	u, _ = liveRun(t, liveOut(true, true), 0, lines(
		`{"type":"assistant","id":"m1","model":"m","u":{"in":2,"out":4}}`,
		`{"type":"assistant","id":"m1","model":"m","u":{"in":2,"out":16}}`,
	), 0)
	if got := u.Models["m"]; got != counts(2, 0, 0, 16) {
		t.Errorf("one message twice: %+v", u)
	}
	// Without an id every line counts.
	u, _ = liveRun(t, liveOut(false, true), 0, lines(
		`{"type":"assistant","model":"m","u":{"in":2,"out":4}}`,
		`{"type":"assistant","model":"m","u":{"in":2,"out":4}}`,
	), 0)
	if got := u.Models["m"]; got != counts(4, 0, 0, 8) || u.Lines != 2 {
		t.Errorf("without id: %+v", u)
	}
}

// "Doubtful usage lines count as less".
func TestLiveUsageDoubtfulLines(t *testing.T) {
	good := `{"type":"assistant","id":"m1","model":"m","u":{"in":10,"out":5}}`
	cases := map[string]string{
		"no id":    `{"type":"assistant","model":"m","u":{"in":99,"out":99}}`,
		"negative": `{"type":"assistant","id":"m2","model":"m","u":{"in":-5,"out":99}}`,
		"fraction": `{"type":"assistant","id":"m2","model":"m","u":{"in":1.5,"out":99}}`,
		"string":   `{"type":"assistant","id":"m2","model":"m","u":{"in":"7","out":99}}`,
		"too big":  `{"type":"assistant","id":"m2","model":"m","u":{"in":1e16,"out":99}}`,
		"no count": `{"type":"assistant","id":"m2","model":"m","u":{}}`,
	}
	for name, bad := range cases {
		after := `{"type":"assistant","id":"m3","model":"m","u":{"in":1,"out":1}}`
		u, seen := liveRun(t, liveOut(true, true), 0, lines(good, bad, after), 0)
		if got := u.Models["m"]; got != counts(11, 0, 0, 6) || u.Discarded != 1 || u.Lines != 2 {
			t.Errorf("%s: %+v", name, u)
		}
		if len(seen) != 3 {
			t.Errorf("%s: callback called %d times, want 3", name, len(seen))
		}
	}
	// A line over the limit counts as nothing and is unreadable; one that is
	// not JSON too.
	long := `{"type":"assistant","id":"m9","model":"m","u":{"in":1000000,"out":1},"pad":"` + strings.Repeat("x", 200) + `"}`
	u, _ := liveRun(t, liveOut(true, true), 120, lines(good, long, "not json", good), 7)
	if got := u.Models["m"]; got != counts(10, 0, 0, 5) || u.Unreadable != 2 || u.Discarded != 0 {
		t.Errorf("over the limit: %+v", u)
	}
}

// Totals saturate instead of wrapping.
func TestLiveUsageSaturates(t *testing.T) {
	var ls []string
	for i := range 2000 {
		ls = append(ls, `{"type":"assistant","model":"m","u":{"in":9007199254740992,"out":0},"n":`+string(rune('0'+i%10))+`}`)
	}
	u, _ := liveRun(t, liveOut(false, true), 0, lines(ls...), 0)
	if got := u.Models["m"].Input; got != 1<<63-1 {
		t.Errorf("input = %d, want the largest int64", got)
	}
}

// "Model of a usage line" and "A message's model does not change", checked
// on the value passed after each line.
func TestLiveUsageModel(t *testing.T) {
	// Mapping without a model: every message has no model of its own.
	u, _ := liveRun(t, liveOut(true, false), 0, lines(`{"type":"assistant","id":"m1","model":"big","u":{"in":5,"out":1}}`), 0)
	if got := u.Models[""]; got != counts(5, 0, 0, 1) || len(u.Models) != 1 {
		t.Errorf("without a model: %+v", u)
	}
	// Named on a later line: zero first, then priced as the named model.
	_, seen := liveRun(t, liveOut(true, true), 0, lines(
		`{"type":"assistant","id":"m1","u":{"in":5,"out":1}}`,
		`{"type":"assistant","id":"m1","model":"big","u":{"in":5,"out":3}}`,
	), 0)
	if len(seen) != 2 || seen[0].Models[""] != counts(5, 0, 0, 1) || seen[0].Models["big"] != (executor.LiveCounts{}) {
		t.Fatalf("after the first line: %+v", seen)
	}
	if seen[1].Models["big"] != counts(5, 0, 0, 3) || seen[1].Models[""] != (executor.LiveCounts{}) {
		t.Errorf("after the second line: %+v", seen[1])
	}
	// Two models for one message: the first is kept, and noted.
	_, seen = liveRun(t, liveOut(true, true), 0, lines(
		`{"type":"assistant","id":"m1","model":"big","u":{"in":5,"out":1}}`,
		`{"type":"assistant","id":"m1","model":"small","u":{"in":5,"out":4}}`,
	), 0)
	if seen[0].ModelConflict || !seen[1].ModelConflict {
		t.Errorf("conflict = %v, %v", seen[0].ModelConflict, seen[1].ModelConflict)
	}
	if seen[1].Models["big"] != counts(5, 0, 0, 4) || seen[1].Models["small"] != (executor.LiveCounts{}) {
		t.Errorf("after the conflict: %+v", seen[1])
	}
}

// No count of any model ever decreases from one line to the next, over any
// sequence, including one that names two models for an id; and the
// sequence is the same byte by byte and in one write.
func TestLiveUsageNeverDecreases(t *testing.T) {
	data := lines(
		`{"type":"assistant","id":"a","u":{"in":3,"out":1}}`,
		`{"type":"assistant","id":"a","model":"big","u":{"in":2,"out":7,"cr":100}}`,
		`{"type":"assistant","id":"b","model":"small","u":{"in":1,"out":1}}`,
		`{"type":"assistant","id":"a","model":"small","u":{"in":9,"out":2,"cw":4}}`,
		`{"type":"assistant","id":"b","u":{"in":0,"out":0}}`,
		`{"type":"assistant","id":"c","u":{"in":-1,"out":1}}`,
		`{"type":"assistant","id":"b","model":"big","u":{"in":8,"out":8}}`,
	)
	_, whole := liveRun(t, liveOut(true, true), 0, data, 0)
	_, bytewise := liveRun(t, liveOut(true, true), 0, data, 1)
	if !reflect.DeepEqual(whole, bytewise) {
		t.Fatalf("byte by byte differs:\n%+v\n%+v", whole, bytewise)
	}
	named := func(u executor.LiveUsage, model string) executor.LiveCounts { return u.Models[model] }
	for i := 1; i < len(whole); i++ {
		for _, m := range []string{"big", "small"} {
			a, b := named(whole[i-1], m), named(whole[i], m)
			if b.Input < a.Input || b.Output < a.Output || b.CacheRead < a.CacheRead || b.CacheWrite < a.CacheWrite {
				t.Errorf("line %d: %s fell from %+v to %+v", i+1, m, a, b)
			}
		}
	}
	last := whole[len(whole)-1]
	if last.Models["big"] != counts(9, 100, 4, 7) || last.Models["small"] != counts(8, 0, 0, 8) || !last.ModelConflict || last.Discarded != 1 {
		t.Errorf("final: %+v", last)
	}
}

// Live usage does not change the reply, for every recorded stream.
func TestLiveUsageSameReply(t *testing.T) {
	with := builtin(t, "claude").Output
	without := with
	without.LiveUsage = nil
	files, _ := filepath.Glob(filepath.Join("testdata", "*.jsonl"))
	if len(files) == 0 {
		t.Fatal("no recorded streams")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range []Output{builtin(t, "codex").Output} {
			_, a, ea := feed(o, 0, data, 0)
			o2 := o
			o2.LiveUsage = with.LiveUsage
			_, b, eb := feed(o2, 0, data, 0)
			if !reflect.DeepEqual(a, b) || errText(ea) != errText(eb) {
				t.Errorf("%s (codex mapping): reply differs with live_usage", f)
			}
		}
		_, a, ea := feed(without, 0, data, 0)
		_, b, eb := feed(with, 0, data, 0)
		if !reflect.DeepEqual(a, b) || errText(ea) != errText(eb) {
			t.Errorf("%s: reply differs with live_usage:\n%+v\n%+v", f, a, b)
		}
	}
}

// "Live usage mapping of the built-in runners".
func TestBuiltinLiveUsage(t *testing.T) {
	claude := builtin(t, "claude")
	u, _ := liveRun(t, claude.Output, 0, fixture(t, "claude-stream-resume.jsonl"), 0)
	if got := u.Models["claude-haiku-5-5"]; got != counts(4, 10124, 2738, 17) || len(u.Models) != 1 || u.Discarded != 0 {
		t.Errorf("resumed claude stream: %+v", u)
	}
	resp, err := ParseResponse(claude.Output, fixture(t, "claude-stream-resume.jsonl"))
	if err != nil || resp.Usage == nil || *resp.Usage.Input != 4 || *resp.Usage.CacheRead != 10124 || *resp.Usage.CacheWrite != 2738 || *resp.Usage.Output != 78 {
		t.Errorf("reply usage = %+v, %v", resp.Usage, err)
	}
	codex := builtin(t, "codex")
	if codex.Output.LiveUsage != nil {
		t.Fatal("codex declares live usage")
	}
	r := NewStreamReader(codex.Output, 0)
	r.Write(fixture(t, "codex-events.jsonl"))
	if _, ok := r.LiveUsage(); ok {
		t.Error("codex stream has live usage")
	}
}

// The example of output.live_usage in docs/runners.md is a valid runner
// definition with live usage.
func TestLiveUsageDocExample(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "runners.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	i := strings.Index(doc, "## Live usage")
	if i < 0 {
		t.Fatal("docs/runners.md has no Live usage section")
	}
	start := strings.Index(doc[i:], "```yaml\n")
	end := strings.Index(doc[i+start+8:], "```")
	if start < 0 || end < 0 {
		t.Fatal("no YAML example in the Live usage section")
	}
	s, err := Decode(strings.NewReader(doc[i+start+8 : i+start+8+end]))
	if err != nil {
		t.Fatalf("the example does not decode: %v", err)
	}
	if u := s.Output.LiveUsage; u == nil || u.ID != "message.id" || u.Input == "" || u.Output == "" {
		t.Fatalf("live usage = %+v", u)
	}
}

// A reader accumulates live usage only once OnLiveUsage turned it on: a
// run that is not metered reads its stream as before the field existed.
func TestLiveUsageOnlyWhenMetered(t *testing.T) {
	data := lines(`{"type":"assistant","id":"a","model":"m","u":{"in":1,"out":2}}`, `{"type":"result","result":"ok"}`)
	r := NewStreamReader(liveOut(true, true), 0)
	r.Write(data)
	if r.live != nil {
		t.Fatal("an unmetered reader accumulates live usage")
	}
	if _, ok := r.LiveUsage(); ok {
		t.Error("live usage without OnLiveUsage")
	}
	if resp, err := r.Response(); err != nil || resp.Text != "ok" {
		t.Errorf("reply = %+v, %v", resp, err)
	}
}

// A last line without a newline counts in the live usage whatever ended
// the program (a timeout, a cancellation, a stop), and calls no OnLiveUsage
// function: the program has ended.
func TestLiveUsageLastLineWithoutNewline(t *testing.T) {
	r := NewStreamReader(liveOut(true, true), 0)
	calls := 0
	r.OnLiveUsage(func(executor.LiveUsage) { calls++ })
	r.Write([]byte(`{"type":"assistant","id":"a","model":"m","u":{"in":1,"out":2}}` + "\n" +
		`{"type":"assistant","id":"b","model":"m","u":{"in":3,"out":40}}`))
	if calls != 1 {
		t.Fatalf("%d calls before the end, want 1", calls)
	}
	u, ok := r.LiveUsage()
	if !ok || u.Lines != 2 || u.Models["m"] != counts(4, 0, 0, 42) || u.Unreadable != 0 {
		t.Errorf("live usage = %+v, %v", u, ok)
	}
	if calls != 1 {
		t.Errorf("the last line called OnLiveUsage after the end")
	}
}
