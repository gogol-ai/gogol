package runner

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

const rlHead = "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\n"

// Validation of output.reset_at.
func TestResetAtValidation(t *testing.T) {
	ok := []string{
		"output: {format: json, text: r, classes: [{path: s, equals: \"429\", class: rate_limited}], reset_at: {path: limit.resets_at, format: unix}}\n",
		"output: {format: jsonl, text: r, classes: [{path: s, equals: \"429\", class: rate_limited}], reset_at: {path: a.b, where: {type: ev, info.status: rejected}, format: rfc3339}}\n",
		// A rule may name rate_limited without a reset.
		"output: {format: json, text: r, classes: [{path: s, equals: \"429\", class: rate_limited}]}\n",
	}
	for _, y := range ok {
		if _, err := decode(t, rlHead+y); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	bad := map[string]string{
		"output: {format: json, text: r, classes: [{path: s, equals: \"429\", class: transient}], reset_at: {path: a, format: unix}}\n":                         "requires a classes rule naming \"rate_limited\"",
		"output: {format: json, text: r, reset_at: {path: a, format: unix}}\n":                                                                                  "requires a classes rule",
		"output: {format: text, reset_at: {path: a, format: unix}}\n":                                                                                           "reset_at: not allowed with format text",
		"output: {format: json, text: r, classes: [{path: s, equals: \"1\", class: rate_limited}], reset_at: {path: a, where: {t: x}, format: unix}}\n":         "where is only allowed with format jsonl",
		"output: {format: json, text: r, classes: [{path: s, equals: \"1\", class: rate_limited}], reset_at: {path: a, format: epoch}}\n":                       "format must be",
		"output: {format: json, text: r, classes: [{path: s, equals: \"1\", class: rate_limited}], reset_at: {path: a, format: unix, colour: red}}\n":           "not found in output.reset_at",
		"output: {format: json, text: r, classes: [{path: s, equals: \"1\", class: rate_limited}], reset_at: {path: \"a..b\", format: unix}}\n":                 "invalid path",
		"output: {format: jsonl, text: r, classes: [{path: s, equals: \"1\", class: rate_limited}], reset_at: {path: a, where: {\"x..y\": z}, format: unix}}\n": "invalid where path",
	}
	for y, want := range bad {
		_, err := decode(t, rlHead+y)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", y, err, want)
		}
	}
}

func rlOutput(t *testing.T, format string) Output {
	t.Helper()
	s, err := decode(t, rlHead+`output:
  format: jsonl
  text: {path: result, where: {type: result}}
  classes:
    - {path: status, where: {type: result}, equals: "429", class: rate_limited}
    - {path: status, where: {type: result}, equals: "529", class: transient}
  reset_at: {path: info.reset, where: {type: limit, info.status: rejected}, format: `+format+`}
`)
	if err != nil {
		t.Fatal(err)
	}
	return s.Output
}

func TestResetTimeFormats(t *testing.T) {
	end := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		format, value, want string
	}{
		{"unix", "1797008400", "2026-12-11T17:00:00Z"},
		{"unix", "1797008400.5", "2026-12-11T17:00:00.5Z"},
		{"unix_ms", "1797008400000", "2026-12-11T17:00:00Z"},
		{"rfc3339", `"2026-12-11T18:00:00+01:00"`, "2026-12-11T17:00:00Z"},
		{"seconds", "600", "2026-12-11T14:10:00Z"},
	} {
		o := rlOutput(t, c.format)
		body := `{"type":"limit","info":{"status":"rejected","reset":` + c.value + `}}` + "\n" +
			`{"type":"result","status":429,"result":"x"}` + "\n"
		r, err := ParseResponse(o, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		at, note := r.ResetTime(end)
		if at == nil || at.Format(time.RFC3339Nano) != c.want || note != "" {
			t.Errorf("%s %s: at %v note %q, want %s", c.format, c.value, at, note, c.want)
		}
	}
}

func TestResetTimeUnreadable(t *testing.T) {
	end := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct{ format, value string }{
		{"unix", `"1797008400"`},
		{"unix", "-5"},
		{"unix", "1900000000"}, // 2030: more than 365 days ahead
		{"unix", "1e300"},
		{"seconds", "1e30"},
		{"unix_ms", "true"},
		{"rfc3339", "1797008400"},
		{"rfc3339", `"tomorrow"`},
	} {
		o := rlOutput(t, c.format)
		body := `{"type":"limit","info":{"status":"rejected","reset":` + c.value + `}}` + "\n" +
			`{"type":"result","status":429,"result":"x"}` + "\n"
		r, err := ParseResponse(o, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		at, note := r.ResetTime(end)
		if at != nil || r.Class != "rate_limited" || !strings.Contains(note, "unreadable") {
			t.Errorf("%s %s: at %v class %q note %q", c.format, c.value, at, r.Class, note)
		}
	}
}

// The reset is read only for class rate_limited, only from lines matching
// its where (a nested field), and the last such line wins.
func TestResetTimeSelection(t *testing.T) {
	end := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	o := rlOutput(t, "unix")
	limit := func(status string, v int) string {
		return `{"type":"limit","info":{"status":"` + status + `","reset":` + strconv.Itoa(v) + `}}` + "\n"
	}
	cases := []struct {
		name, body, want string
	}{
		{"transient match", limit("rejected", 1797008400) + `{"type":"result","status":529,"result":"x"}` + "\n", ""},
		{"no class", limit("rejected", 1797008400) + `{"type":"result","status":200,"result":"x"}` + "\n", ""},
		{"warning only", limit("allowed_warning", 1797008400) + `{"type":"result","status":429,"result":"x"}` + "\n", ""},
		{"last rejected wins", limit("rejected", 1797001200) + limit("allowed", 1797090000) + limit("rejected", 1797008400) +
			`{"type":"result","status":429,"result":"x"}` + "\n", "2026-12-11T17:00:00Z"},
		{"no value", `{"type":"result","status":429,"result":"x"}` + "\n", ""},
	}
	for _, c := range cases {
		r, err := ParseResponse(o, []byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		at, note := r.ResetTime(end)
		got := ""
		if at != nil {
			got = at.Format(time.RFC3339)
		}
		if got != c.want || note != "" {
			t.Errorf("%s: reset %q note %q, want %q", c.name, got, note, c.want)
		}
	}
}
