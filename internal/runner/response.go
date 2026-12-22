package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
)

// Response is what was read from a runner's reply.
type Response struct {
	Text    string
	Session string
	// Cost is the reported cost in USD; nil means it was not reported.
	Cost *float64
	// Error is the runner's own error report; empty means none.
	Error string
	// SkippedLines counts JSON-lines output lines that were not JSON.
	SkippedLines int
	// OverLimitLines counts JSON-lines output lines longer than the line
	// limit, which were skipped unread.
	OverLimitLines int
	// Class is the error class of the first matching output.classes rule;
	// empty if none matched. A match means the reply reports a failure.
	Class string
	// ClassReason says which value matched, e.g. "subtype=error_max_turns".
	ClassReason string
	// Denials are the actions the agent was refused, as text; at most
	// MaxDenials, the last one saying how many more there were.
	Denials []string
	// Usage is the reported token usage, normalized; nil when the
	// runner maps none, the reply reports none, or a value is unreadable.
	Usage *Usage
	// CostNote says why a reported cost was not taken; empty if none was
	// refused.
	CostNote string
	// UsageNote says why the reported usage was unreadable; empty if it was
	// not.
	UsageNote string
	// Forbidden is the first tool of output.forbidden_tools the reply
	// showed being called; empty if none.
	Forbidden string
	// Incomplete says why output.completed is not met; empty when it is
	// or the runner declares none.
	Incomplete string
	// TextNote says how a joined reply text was shortened; empty if not.
	TextNote string

	// The value at output.reset_at; ResetTime reads it, for a
	// rate-limited reply only.
	reset       any
	hasReset    bool
	resetFormat string
	// classRule is the place of the rule that gave Class among
	// output.classes, counted from 1; 0 when none matched.
	classRule int
}

// Exited returns the reply of a program that exited by itself with code,
// after the output.classes rules that read the exit code. The first
// matching rule of the list gives the class, whichever kind it is: a rule
// on the exit code wins over a rule on the reply only when it stands
// before it. The caller passes the code of a program nothing stopped; a
// program a signal ended has none a rule can name.
func (r Response) Exited(o Output, code int) Response {
	for i, rule := range o.Classes {
		if r.classRule != 0 && i+1 >= r.classRule {
			break
		}
		if rule.onExit() && rule.ExitCode == code {
			r.Class, r.ClassReason, r.classRule = rule.Class, fmt.Sprintf("exit_code=%d", code), i+1
			break
		}
	}
	return r
}

// Usage is the token usage of one agent run (see executor.Usage).
type Usage = executor.Usage

// MaxUsageCount bounds a token count: 2^53, the largest integer a JSON
// number read as float64 holds exactly.
const MaxUsageCount = 1 << 53

// MaxResetAhead bounds a reported reset time: a value further ahead than
// this after the attempt ended is taken as unreadable, not waited for.
const MaxResetAhead = 365 * 24 * time.Hour

// ResetTime returns when the rate limit of a rate-limited reply resets,
// from the value at output.reset_at; end is when the attempt ended, the base
// of format seconds. It returns nil when the reply is not rate-limited or
// carries no value there, and nil with a note when the value is unreadable:
// of the wrong type, negative or more than MaxResetAhead after end. The
// value is never looked for in message text.
func (r Response) ResetTime(end time.Time) (*time.Time, string) {
	if !r.hasReset || r.Class != string(executor.ClassRateLimited) {
		return nil, ""
	}
	bad := func(why string) (*time.Time, string) {
		return nil, fmt.Sprintf("the reported rate-limit reset time (%s, format %s) is unreadable: %s; no reset time was used", clip(scalarText(r.reset), 80), r.resetFormat, why)
	}
	var at time.Time
	switch r.resetFormat {
	case ResetUnix, ResetUnixMS, ResetSeconds:
		f, ok := r.reset.(float64)
		switch {
		case !ok:
			return bad("not a JSON number")
		case f < 0 || math.IsNaN(f) || math.IsInf(f, 0):
			return bad("negative")
		case f > 1e15, r.resetFormat == ResetSeconds && f > MaxResetAhead.Seconds():
			// Far beyond any usable reset in every format; checked before
			// converting, which would overflow.
			return bad("more than 365 days ahead")
		}
		switch r.resetFormat {
		case ResetUnix:
			at = time.UnixMilli(int64(math.Round(f * 1000)))
		case ResetUnixMS:
			at = time.UnixMilli(int64(math.Round(f)))
		default:
			at = end.Add(time.Duration(math.Round(f * float64(time.Second))))
		}
	case ResetRFC3339:
		s, ok := r.reset.(string)
		if !ok {
			return bad("not a JSON string")
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return bad("not an RFC 3339 time")
		}
		at = t
	default:
		return bad("unknown format")
	}
	if at.Sub(end) > MaxResetAhead {
		return bad("more than 365 days ahead")
	}
	at = at.UTC()
	return &at, ""
}

// MaxDenials caps the refused actions kept from one reply.
const MaxDenials = 20

// ParseResponse reads a reply under the runner's output mapping. An error
// means the reply is unusable: not the declared format, or no text where
// text is required and no error was reported.
func ParseResponse(o Output, stdout []byte) (Response, error) {
	switch o.Format {
	case FormatText:
		return Response{Text: string(stdout)}, nil
	case FormatJSON:
		var v any
		dec := json.NewDecoder(bytes.NewReader(stdout))
		if err := dec.Decode(&v); err != nil {
			return Response{}, fmt.Errorf("reply is not valid JSON: %v", err)
		}
		// Nothing may follow, not even "}" or "]" (which More does not
		// report): a second object could be one that reports an error.
		if _, err := dec.Token(); err != io.EOF {
			return Response{}, errors.New("reply has trailing data after the JSON object")
		}
		if _, ok := v.(map[string]any); !ok {
			return Response{}, errors.New("reply is not a JSON object")
		}
		sr := NewStreamReader(o, 0)
		sr.observe(v.(map[string]any))
		return extract(o, func(i int) (any, bool) { return sr.vals[i], sr.have[i] }, 0)
	case FormatJSONL:
		// The same reader the agent executor feeds while the program runs,
		// so a reply reads the same either way.
		sr := NewStreamReader(o, 0)
		_, _ = sr.Write(stdout)
		return sr.Response()
	}
	return Response{}, fmt.Errorf("unknown output format %q", o.Format)
}

// extract reads a reply from the values found for the fields of
// streamFields(o): get(i) is the value of field i, from the last line that
// matches it.
func extract(o Output, get func(int) (any, bool), skipped int) (Response, error) {
	r := Response{SkippedLines: skipped}
	n := len(o.Classes)
	for i, rule := range o.Classes {
		if rule.onExit() {
			continue // Exited decides it
		}
		v, ok := get(i)
		if ok && scalarEquals(v, rule.Equals) {
			r.Class, r.ClassReason, r.classRule = rule.Class, rule.Path+"="+rule.Equals, i+1
			break
		}
	}
	if v, ok := get(n); ok {
		r.Error = errorText(v)
	}
	if v, ok := get(n + 1); ok {
		if s, ok := v.(string); ok {
			r.Session = s
		}
	}
	if d := o.Denials; d != nil {
		if v, ok := get(n + 2); ok {
			r.Denials = denials(d, v)
		}
	}
	if v, ok := get(n + 3); ok {
		if f, ok := v.(float64); ok {
			if f < 0 {
				// A cost below zero would lower what the run has spent.
				r.CostNote = fmt.Sprintf("the reported cost %v is negative; the attempt counts as reporting none", f)
			} else {
				r.Cost = &f
			}
		}
	}
	if o.ResetAt != nil {
		// Kept whatever the class is so far: a rule on the exit code may
		// still make the reply rate-limited.
		if v, ok := get(n + 4); ok {
			r.reset, r.hasReset, r.resetFormat = v, true, o.ResetAt.Format
		}
	}
	if u := o.Usage; u != nil {
		r.Usage, r.UsageNote = readUsage(u, func(k int) (any, bool) { return get(n + 5 + k) })
	}
	v, ok := get(n + 10)
	s, isString := v.(string)
	switch {
	case ok && isString:
		r.Text = s
		if r.Error == boolError && strings.TrimSpace(s) != "" {
			r.Error = boolError + ": " + clip(strings.TrimSpace(s), 500)
		}
	case r.Error != "" || r.Class != "":
		// A reported error explains the missing text.
	case ok:
		return r, fmt.Errorf("reply field %q is not a string", o.Text.Path)
	default:
		return r, fmt.Errorf("reply has no text at %q%s", o.Text.Path, whereSuffix(o.Text))
	}
	return r, nil
}

// readUsage reads the counts of a usage mapping: get(k) is the value of
// usageKinds[k]. A kind the reply does not report is unknown; no kind at all
// gives nil. A value that is not a whole JSON number from 0 to 2^53, or, with
// InputIncludesCache, cache counts above the input, makes the whole usage
// unreadable: nil and a note naming the field, never a partial record.
func readUsage(u *UsageMapping, get func(int) (any, bool)) (*Usage, string) {
	var counts [5]*int64
	found := false
	for k := range usageKinds {
		v, ok := get(k)
		if !ok {
			continue
		}
		c, valid := usageCount(v)
		if !valid {
			return nil, fmt.Sprintf("the reported token usage is unreadable: output.usage.%s (%s at %q) is %s, not a whole number of tokens from 0 to 2^53; no usage was recorded",
				usageKinds[k], kindAt(u.fields()[k]), u.fields()[k].Path, clip(usageText(v), 40))
		}
		counts[k], found = &c, true
	}
	if !found {
		return nil, ""
	}
	us := &Usage{Input: counts[0], CacheRead: counts[1], CacheWrite: counts[2], Output: counts[3], Reasoning: counts[4]}
	if u.InputIncludesCache && us.Input != nil {
		var cached int64
		for _, c := range []*int64{us.CacheRead, us.CacheWrite} {
			if c != nil {
				cached += *c
			}
		}
		if cached > *us.Input {
			return nil, fmt.Sprintf("the reported token usage is unreadable: the cached tokens (%d read + written) exceed the input (%d), which output.usage.input_includes_cache says includes them; no usage was recorded",
				cached, *us.Input)
		}
		in := *us.Input - cached
		us.Input = &in
	}
	return us, ""
}

// usageCount reads a token count: a whole JSON number from 0 to 2^53. The
// reply's usage and the live usage share the rule.
func usageCount(v any) (int64, bool) {
	f, isNum := v.(float64)
	if !isNum || f < 0 || f > MaxUsageCount || f != math.Trunc(f) {
		return 0, false
	}
	return int64(f), true
}

// kindAt names where a usage field is read from, for a note.
func kindAt(f *Field) string {
	if len(f.Where) == 0 {
		return "the reply"
	}
	return "the last " + whereText(f.Where) + " line"
}

// usageText renders a bad usage value for a note.
func usageText(v any) string {
	if _, ok := v.(string); ok {
		b, _ := json.Marshal(v)
		return string(b)
	}
	if s := scalarText(v); s != "\x00composite" {
		return s
	}
	return "an object or array"
}

// matches reports whether every where key (a dotted path) holds a string
// equal to its value.
func matches(m map[string]any, where map[string]string) bool {
	for k, want := range where {
		v, ok := walk(m, k)
		if !ok || !scalarEquals(v, want) {
			return false
		}
	}
	return true
}

func walk(m map[string]any, path string) (any, bool) {
	var cur any = m
	for _, seg := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = obj[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// errorText turns a reported error value into a message; falsy values
// (null, false, "", 0) mean no error.
func errorText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return boolError
		}
		return ""
	case string:
		return x
	case float64:
		if x == 0 {
			return ""
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

const boolError = "runner reported an error"

// scalarText renders a JSON value for comparison with ClassRule.Equals.
// Objects and arrays never match.
// scalarEquals compares a reply value with a rule's text: numbers by value
// (equals: 1.0 matches 1), everything else as scalarText.
func scalarEquals(v any, want string) bool {
	if f, ok := v.(float64); ok {
		if w, err := strconv.ParseFloat(want, 64); err == nil {
			return f == w
		}
	}
	return scalarText(v) == want
}

func scalarText(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return "\x00composite"
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func whereSuffix(f *Field) string {
	if len(f.Where) == 0 {
		return ""
	}
	return " where " + whereText(f.Where)
}

// whereText renders a where condition as "k=v,k2=v2", keys sorted.
func whereText(where map[string]string) string {
	var parts []string
	for _, k := range sortedKeys(where) {
		parts = append(parts, k+"="+where[k])
	}
	return strings.Join(parts, ",")
}

// denials renders a list of refused actions as text.
func denials(d *DenialsField, v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for i, item := range list {
		if i == MaxDenials-1 && len(list) > MaxDenials {
			out = append(out, fmt.Sprintf("... and %d more", len(list)-i))
			break
		}
		out = append(out, clip(denialText(d, item), 200))
	}
	return out
}

func denialText(d *DenialsField, item any) string {
	switch it := item.(type) {
	case string:
		return it
	case map[string]any:
		var name, detail string
		if d.Name != "" {
			if v, ok := walk(it, d.Name); ok {
				name = scalarText(v)
			}
		}
		for _, p := range d.Detail {
			if v, ok := walk(it, p); ok {
				if s, ok := v.(string); ok && s != "" {
					detail = s
					break
				}
			}
		}
		switch {
		case name != "" && detail != "":
			return name + ": " + strings.Join(strings.Fields(detail), " ")
		case name != "":
			return name
		}
	}
	b, _ := json.Marshal(item)
	return string(b)
}
