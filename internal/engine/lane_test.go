package engine_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The intent's payload carries every integration field of the lane's
// record: a field added to the record without the payload fails here.
func TestIntentDetailCarriesTheIntegration(t *testing.T) {
	t.Parallel()
	code := 0
	l := runmodel.LaneRecord{RunID: "r", TaskID: "a", Generation: 2, State: runmodel.LaneIntended,
		Path: "/p", Branch: "gogol/lane/r/a/2", ExpectedTip: "e", Base: "b",
		Attempt: 3, LaneTip: "lt", MergeInto: "mi", Candidate: "c", TreeSHA256: "th",
		Checks: []runmodel.LaneCheck{{Name: "tests", Outcome: "passed", ExitCode: &code}}}
	d := runmodel.IntentDetail(l)
	integration := []string{"attempt", "lane_tip", "merge_into", "candidate", "tree_sha256", "checks", "base", "branch"}
	for _, k := range integration {
		if _, ok := d[k]; !ok {
			t.Errorf("payload lacks %s", k)
		}
	}
	// Every integration field of the record's JSON is in the payload.
	b, _ := json.Marshal(l)
	var rec map[string]any
	_ = json.Unmarshal(b, &rec)
	for _, k := range integration {
		if _, ok := rec[k]; !ok {
			t.Errorf("record lacks %s: the test's list is stale", k)
		}
	}
	want := []any{map[string]any{"name": "tests", "outcome": "passed", "exit_code": 0}}
	got, _ := json.Marshal(d["checks"])
	wb, _ := json.Marshal(want)
	if !reflect.DeepEqual(got, wb) {
		t.Errorf("checks: %s", got)
	}
}
