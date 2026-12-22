package engine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

func TestParseDecisionsFile(t *testing.T) {
	t.Parallel()
	// The file of docs/recovery.md.
	const documented = `task: implement-api
attempt: 2
decisions:
  - id: a2.1
    decision: accept
  - id: a2.2
    decision: reject
    answer: Return 404 when the record does not exist
`
	f, err := ParseDecisionsFile("d.yaml", []byte(documented))
	want := DecisionsFile{Path: "d.yaml", Task: "implement-api", Attempt: 2, Decisions: []runmodel.AssumptionDecision{
		{ID: "a2.1", Accept: true}, {ID: "a2.2", Answer: "Return 404 when the record does not exist"}}}
	if err != nil || !reflect.DeepEqual(f, want) {
		t.Fatalf("%+v, %v", f, err)
	}
	head := "task: t\nattempt: 1\ndecisions:\n"
	at := strings.Repeat("x", MaxAnswerBytes)
	if _, err := ParseDecisionsFile("d.yaml", []byte(head+"  - {id: a1.1, decision: reject, answer: "+at+"}\n")); err != nil {
		t.Fatalf("an answer at the bound: %v", err)
	}
	for name, c := range map[string]struct{ text, want string }{
		"unknown key":             {head + "  - {id: a1.1, decision: accept}\nreason: because\n", "field reason not found"},
		"unknown entry key":       {head + "  - {id: a1.1, decision: accept, note: x}\n", "field note not found"},
		"duplicate id":            {head + "  - {id: a1.1, decision: accept}\n  - {id: a1.1, decision: reject, answer: no}\n", "decisions[1]: a1.1 is decided twice"},
		"reject without answer":   {head + "  - {id: a1.1, decision: reject}\n", "decisions[0] (a1.1): reject needs an answer"},
		"reject with empty":       {head + "  - {id: a1.1, decision: reject, answer: \"  \"}\n", "decisions[0] (a1.1): reject needs an answer"},
		"accept with answer":      {head + "  - {id: a1.1, decision: accept, answer: fine}\n", "decisions[0] (a1.1): an answer goes with reject only"},
		"answer with a NUL":       {head + "  - {id: a1.1, decision: reject, answer: \"a\\0b\"}\n", "decisions[0] (a1.1): the answer holds a NUL character"},
		"answer over the bound":   {head + "  - {id: a1.1, decision: reject, answer: " + at + "x}\n", "the answer is 2001 bytes, at most 2000 allowed"},
		"unknown decision":        {head + "  - {id: a1.1, decision: approve}\n", `decision must be "accept" or "reject", got "approve"`},
		"no id":                   {head + "  - {decision: accept}\n", "decisions[0]: id is required"},
		"no task":                 {"attempt: 1\ndecisions:\n  - {id: a1.1, decision: accept}\n", "task is required"},
		"no attempt":              {"task: t\ndecisions:\n  - {id: a1.1, decision: accept}\n", "attempt is required"},
		"attempt zero":            {"task: t\nattempt: 0\ndecisions:\n  - {id: a1.1, decision: accept}\n", "attempt must be 1 or more"},
		"no decisions":            {"task: t\nattempt: 1\n", "decisions is required"},
		"not YAML":                {"task: [unclosed\n", "d.yaml: "},
		"not a mapping":           {"- a\n- b\n", "d.yaml: "},
		"empty":                   {"", "the file is empty"},
		"two documents":           {head + "  - {id: a1.1, decision: accept}\n---\ntask: u\n", "more than one YAML document"},
		"a key given twice":       {"task: t\ntask: u\nattempt: 1\ndecisions:\n  - {id: a1.1, decision: accept}\n", "already defined"},
		"attempt is not a number": {"task: t\nattempt: two\ndecisions:\n  - {id: a1.1, decision: accept}\n", "d.yaml: "},
	} {
		_, err := ParseDecisionsFile("d.yaml", []byte(c.text))
		if err == nil || !strings.HasPrefix(err.Error(), "d.yaml: ") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func TestDecisionsBlockText(t *testing.T) {
	t.Parallel()
	rows := []runmodel.Assumption{
		{ID: "a1.1", State: runmodel.AssumptionUndecided, Decision: "never decided"},
		{ID: "a2.1", State: runmodel.AssumptionAccepted, Decision: "Store timestamps\nin UTC"},
		{ID: "a2.2", State: runmodel.AssumptionRejected, Decision: "Return 200 with an empty list when nothing matches", Answer: "Return 404 when the\nrecord does not exist"},
		{ID: "r2.1", State: runmodel.AssumptionRecord, Decision: "a record"},
		{ID: "a3.1", State: runmodel.AssumptionOpen, Decision: "waits"},
	}
	want := `--- gogol: operator decisions for this task ---
The operator of this run decided the assumptions earlier attempts of this task reported.
accepted a2.1: Store timestamps in UTC
rejected a2.2: Return 200 with an empty list when nothing matches
  answer: Return 404 when the record does not exist
--- end of operator decisions ---
`
	if got := decisionsBlock(rows); got != want {
		t.Fatalf("block:\n%s", got)
	}
	if got := decisionsBlock(rows[:1]); got != "" {
		t.Fatalf("a task without decisions has a block:\n%s", got)
	}
	if got := DecisionsBlock("prompt\n\n" + want + "\nmore"); got+"\n" != want {
		t.Fatalf("extracted:\n%s", got)
	}
}
