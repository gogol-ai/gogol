package rules

import (
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func TestPlanRateLimitWait(t *testing.T) {
	t.Parallel()
	end := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { x := end.Add(d); return &x }
	task := workflow.Task{MaxRateLimitWait: 6 * time.Hour}
	if p := PlanRateLimitWait(task, 0, nil, end); p != nil {
		t.Errorf("no reset: %+v", p)
	}
	if p := PlanRateLimitWait(task, 0, at(0), end); p != nil {
		t.Errorf("reset at the end: %+v", p)
	}
	if p := PlanRateLimitWait(workflow.Task{}, 0, at(time.Hour), end); p != nil {
		t.Errorf("waiting disabled: %+v", p)
	}
	p := PlanRateLimitWait(task, 0, at(2*time.Hour), end)
	if p == nil || p.Beyond || !p.Until.Equal(end.Add(2*time.Hour+30*time.Second)) || p.Need != 2*time.Hour+30*time.Second {
		t.Errorf("2h: %+v", p)
	}
	if p := PlanRateLimitWait(task, 0, at(30*time.Hour), end); p == nil || !p.Beyond {
		t.Errorf("30h: %+v", p)
	}
	if p := PlanRateLimitWait(task, 5*time.Hour, at(2*time.Hour), end); p == nil || !p.Beyond {
		t.Errorf("cap spent: %+v", p)
	}
	// Exactly the cap fits.
	if p := PlanRateLimitWait(task, time.Hour, at(5*time.Hour-30*time.Second), end); p == nil || p.Beyond {
		t.Errorf("exact fit: %+v", p)
	}
}
