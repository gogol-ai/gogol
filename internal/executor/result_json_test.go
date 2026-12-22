package executor

import (
	"encoding/json"
	"testing"
	"time"
)

// A judgement stores a Result as JSON, so its JSON is a stored format: a
// field renamed or moved in Go must keep its name and place in JSON.
func TestResultJSONIsStable(t *testing.T) {
	code, cost, n := 3, 0.25, int64(7)
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	r := Result{
		Outcome: OutcomeFailed, ExitCode: &code, StartedAt: at, FinishedAt: at.Add(time.Second),
		Error: "e", Truncated: true, Artifacts: []Artifact{{Kind: "note", Path: "/a"}},
		ErrorClass: ClassBudget, StallTimeout: time.Second, Silence: 2 * time.Second, ResetAt: &at, NotStarted: true,
		Agent: AgentResult{
			SessionID: "s", CostUSD: &cost, Denials: []string{"d"}, Reply: "r", Usage: &Usage{Input: &n},
			SpendStop: &SpendStop{Limit: SpendLimitRun, LimitMicros: 1, EstimateMicros: 2, SpentMicros: 3, ExcessMicros: 4, RunningMicros: 5},
			LiveMeter: &LiveMeter{UnpricedModels: []string{"m"}, UnpricedKinds: map[string][]string{"m": {"input"}},
				UnknownModel: true, ModelConflict: true, DiscardedLines: 1, UnreadableLines: 2, NoUsage: true, ExcessMicros: 3},
			PromptDrift: &PromptDrift{Recorded: "a", Actual: "b", Expected: true},
		},
	}
	got, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"Outcome":"failed","ExitCode":3,"StartedAt":"2026-12-20T10:00:00Z","FinishedAt":"2026-12-20T10:00:01Z",` +
		`"Error":"e","Truncated":true,"Artifacts":[{"Kind":"note","Path":"/a"}],"ErrorClass":"budget",` +
		`"StallTimeout":1000000000,"Silence":2000000000,"ResetAt":"2026-12-20T10:00:00Z","NotStarted":true,` +
		`"Agent":{"SessionID":"s","CostUSD":0.25,"Denials":["d"],"Reply":"r","Usage":{"input":7},` +
		`"SpendStop":{"Limit":"run","LimitMicros":1,"EstimateMicros":2,"SpentMicros":3,"ExcessMicros":4,"RunningMicros":5},` +
		`"LiveMeter":{"UnpricedModels":["m"],"UnpricedKinds":{"m":["input"]},"UnknownModel":true,"ModelConflict":true,` +
		`"DiscardedLines":1,"UnreadableLines":2,"NoUsage":true,"ExcessMicros":3},` +
		`"PromptDrift":{"recorded":"a","actual":"b","expected":true}}}`
	if string(got) != want {
		t.Errorf("Result JSON changed:\n got %s\nwant %s", got, want)
	}
}
