package engine

import (
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestParseVerdict(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, reply string
		want        runmodel.Verdict
		reason      string
	}{
		{"pass", "Done.\n{\"verdict\":\"pass\",\"reason\":\"tests added\"}", runmodel.VerdictPass, "tests added"},
		{"fail", `{"verdict":"fail","reason":"cannot build"}`, runmodel.VerdictFail, "cannot build"},
		{"human", "hm\n\n{\"verdict\": \"human\", \"reason\": \"schema change\"}\n\n  \n", runmodel.VerdictHuman, "schema change"},
		{"no reason", `{"verdict":"pass"}`, runmodel.VerdictPass, ""},
		{"extra fields ignored", `{"verdict":"pass","reason":"ok","confidence":0.9}`, runmodel.VerdictPass, "ok"},
		{"crlf", "text\r\n{\"verdict\":\"pass\"}\r\n", runmodel.VerdictPass, ""},
		{"empty reply", "", runmodel.VerdictMissing, ""},
		{"only blank lines", "\n  \n", runmodel.VerdictMissing, ""},
		{"no verdict", "All done, tests pass.", runmodel.VerdictMissing, ""},
		{"verdict on an earlier line", "{\"verdict\":\"pass\"}\nI also cleaned up.", runmodel.VerdictMissing, ""},
		{"trailing commentary", "{\"verdict\":\"pass\"} — all good", runmodel.VerdictInvalid, ""},
		{"invalid json", `{"verdict":"pass"`, runmodel.VerdictInvalid, ""},
		{"two objects", `{"verdict":"pass"} {"verdict":"fail"}`, runmodel.VerdictInvalid, ""},
		{"unknown value", `{"verdict":"maybe"}`, runmodel.VerdictInvalid, ""},
		{"wrong case", `{"verdict":"PASS"}`, runmodel.VerdictInvalid, ""},
		{"no verdict field", `{"reason":"done"}`, runmodel.VerdictInvalid, ""},
		{"verdict not a string", `{"verdict":true}`, runmodel.VerdictInvalid, ""},
		{"reason not a string", `{"verdict":"pass","reason":3}`, runmodel.VerdictInvalid, ""},
		{"json array", `["pass"]`, runmodel.VerdictMissing, ""},
	}
	for _, tc := range tests {
		got, reason := runmodel.ParseVerdict(tc.reply)
		if got != tc.want || reason != tc.reason {
			t.Errorf("%s: ParseVerdict = %q, %q; want %q, %q", tc.name, got, reason, tc.want, tc.reason)
		}
	}
	long := strings.Repeat("x", runmodel.MaxVerdictReason+10)
	if _, r := runmodel.ParseVerdict(`{"verdict":"human","reason":"` + long + `"}`); len(r) != runmodel.MaxVerdictReason {
		t.Errorf("reason not capped: %d", len(r))
	}
}

// Found by review: a malformed or ambiguous last line must not earn a pass.
func TestVerdictLineMustBeOneUnambiguousObject(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		`{"verdict":"pass"}}`,
		`{"verdict":"pass"}]`,
		`{"verdict":"pass"} {"verdict":"fail"}`,
		`{"verdict":"pass"} trailing`,
		`{"verdict":"fail","verdict":"pass"}`,
		`{"verdict":"fail","Verdict":"pass"}`,
		`{"verdict":"pass","reason":"a","reason":"b"}`,
	} {
		if got, _ := runmodel.ParseVerdict("work\n" + line); got != runmodel.VerdictInvalid {
			t.Errorf("%s: %s, want invalid", line, got)
		}
	}
	for _, line := range []string{`{"verdict":"pass"}`, ` {"verdict":"pass", "reason":"ok", "extra":{"a":[1,2]}} `} {
		if got, _ := runmodel.ParseVerdict(line); got != runmodel.VerdictPass {
			t.Errorf("%s: %s, want pass", line, got)
		}
	}
}
