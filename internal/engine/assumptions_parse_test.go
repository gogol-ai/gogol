package engine

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestParseVerdictLineAssumptions(t *testing.T) {
	t.Parallel()
	// The example line of docs/agent-tasks.md.
	const documented = `{"verdict":"pass","reason":"implemented","assumptions":[{"decision":"Store timestamps in UTC","reason":"The specification names no timezone","impact":"API and persistence"}]}`
	v, reason, result, raw := runmodel.ParseVerdictLine("work done\n" + documented + "\n")
	if v != runmodel.VerdictPass || reason != "implemented" || result != nil {
		t.Fatalf("%q %q %s", v, reason, result)
	}
	rep, check := runmodel.ReadAssumptions(raw)
	want := []runmodel.AssumptionEntry{{Decision: "Store timestamps in UTC", Reason: "The specification names no timezone", Impact: "API and persistence"}}
	if check != nil || !reflect.DeepEqual(rep.Entries, want) {
		t.Fatalf("%+v %+v", rep, check)
	}

	// Without the key the line parses as before.
	v, reason, result, raw = runmodel.ParseVerdictLine(`{"verdict":"pass","reason":"ok","result":{"n":1}}`)
	if v != runmodel.VerdictPass || reason != "ok" || string(result) != `{"n":1}` || raw != nil {
		t.Fatalf("%q %q %s %s", v, reason, result, raw)
	}
	if v2, r2, res2 := runmodel.ParseVerdictResult(`{"verdict":"pass","reason":"ok","result":{"n":1},"assumptions":[]}`); v2 != v || r2 != reason || string(res2) != string(result) {
		t.Fatalf("ParseVerdictResult changed: %q %q %s", v2, r2, res2)
	}
	// A line that is no valid verdict carries no assumptions.
	for _, line := range []string{`{"assumptions":[]}`, `{"verdict":"maybe","assumptions":[]}`, `{"verdict":"pass","assumptions":[],"Assumptions":[]}`, `done`} {
		if v, _, _, raw := runmodel.ParseVerdictLine(line); raw != nil || v == runmodel.VerdictPass {
			t.Errorf("%s: %q %s", line, v, raw)
		}
	}
	// A fail or human line carries its list too.
	if v, _, _, raw := runmodel.ParseVerdictLine(`{"verdict":"fail","assumptions":[]}`); v != runmodel.VerdictFail || string(raw) != "[]" {
		t.Errorf("fail: %q %s", v, raw)
	}
}

func TestReadAssumptions(t *testing.T) {
	t.Parallel()
	entry := func(d, r, i string) string {
		b, _ := json.Marshal(map[string]string{"decision": d, "reason": r, "impact": i})
		return string(b)
	}
	ok := entry("d", "r", "i")
	at := strings.Repeat("x", runmodel.MaxAssumptionField)
	list := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat(ok+",", n), ",") + "]" }
	for name, c := range map[string]struct {
		raw   string
		count int // entries of a valid report
		check *runmodel.AssumptionsCheck
	}{
		"empty list":        {raw: `[]`},
		"one":               {raw: list(1), count: 1},
		"at the count":      {raw: list(runmodel.MaxAssumptions), count: runmodel.MaxAssumptions},
		"over the count":    {raw: list(runmodel.MaxAssumptions + 1), check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsTooMany, Count: runmodel.MaxAssumptions + 1}},
		"at the size":       {raw: "[" + entry(at, at, at) + "]", count: 1},
		"over the size":     {raw: "[" + ok + "," + entry("d", at+"x", "i") + "]", check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 2, Field: "reason", Problem: "too_long"}},
		"a NUL":             {raw: `[{"decision":"d","reason":"r","impact":"a\u0000b"}]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Field: "impact", Problem: "nul"}},
		"other keys":        {raw: `[{"id":"a9.9","decision":"d","reason":"r","impact":"i","state":"accepted"}]`, count: 1},
		"a string":          {raw: `"none"`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsNotList}},
		"null":              {raw: `null`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsNotList}},
		"an object":         {raw: `{}`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsNotList}},
		"entry is a string": {raw: `["UTC"]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Problem: "not_an_object"}},
		"entry is null":     {raw: `[null]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Problem: "not_an_object"}},
		"missing field":     {raw: `[{"decision":"d","reason":"r"}]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Field: "impact", Problem: "missing"}},
		"not a string":      {raw: `[{"decision":1,"reason":"r","impact":"i"}]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Field: "decision", Problem: "not_a_string"}},
		"null field":        {raw: `[{"decision":"d","reason":null,"impact":"i"}]`, check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 1, Field: "reason", Problem: "not_a_string"}},
		"empty field":       {raw: "[" + ok + "," + ok + "," + entry(" ", "r", "i") + "]", check: &runmodel.AssumptionsCheck{Kind: runmodel.AssumptionsEntry, Entry: 3, Field: "decision", Problem: "empty"}},
	} {
		rep, check := runmodel.ReadAssumptions(json.RawMessage(c.raw))
		if !reflect.DeepEqual(check, c.check) {
			t.Errorf("%s: check = %+v, want %+v", name, check, c.check)
			continue
		}
		if c.check != nil {
			if rep != nil || check.Reason() == "the assumptions list is invalid" {
				t.Errorf("%s: report %+v, reason %q", name, rep, check.Reason())
			}
			continue
		}
		if rep == nil || rep.Entries == nil || len(rep.Entries) != c.count {
			t.Errorf("%s: report = %+v", name, rep)
		}
	}
	if rep, check := runmodel.ReadAssumptions(nil); rep != nil || check == nil || check.Kind != runmodel.AssumptionsMissing ||
		!strings.Contains(check.Reason(), "reports no assumptions list") {
		t.Errorf("missing: %+v %+v", rep, check)
	}
	// Other keys are dropped, texts trimmed.
	rep, _ := runmodel.ReadAssumptions(json.RawMessage(`[{"decision":" d ","reason":"r","impact":"i","id":"x"}]`))
	if !reflect.DeepEqual(rep.Entries, []runmodel.AssumptionEntry{{Decision: "d", Reason: "r", Impact: "i"}}) {
		t.Errorf("entries = %+v", rep.Entries)
	}
}
