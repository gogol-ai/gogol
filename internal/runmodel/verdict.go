package runmodel

// Verdict is how a task's work judged itself. Pass, Fail and
// Human come from the work; Missing and Invalid mean it gave no usable
// verdict, which is never read as a pass or a fail.
type Verdict string

const (
	VerdictPass    Verdict = "pass"
	VerdictFail    Verdict = "fail"
	VerdictHuman   Verdict = "human"
	VerdictMissing Verdict = "missing"
	VerdictInvalid Verdict = "invalid"
)
