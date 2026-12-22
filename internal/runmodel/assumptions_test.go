package runmodel

import "testing"

func TestDecidedState(t *testing.T) {
	t.Parallel()
	yes, no := AssumptionDecision{ID: "a1", Accept: true}, AssumptionDecision{ID: "a2", Answer: "no"}
	for _, c := range []struct {
		decisions []AssumptionDecision
		want      TaskState
	}{
		{[]AssumptionDecision{yes, yes}, Succeeded},
		{[]AssumptionDecision{no}, Pending},
		{[]AssumptionDecision{no, yes}, Pending},
	} {
		if got := DecidedState(c.decisions); got != c.want {
			t.Errorf("%+v: %s, want %s", c.decisions, got, c.want)
		}
	}
}
