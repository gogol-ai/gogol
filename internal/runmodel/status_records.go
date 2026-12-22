package runmodel

// StatusRecords holds the stored facts needed for one machine-readable
// status: a store reads them from one state of its database.
type StatusRecords struct {
	Run           RunRecord
	Tasks         []TaskStatusRecords
	JournalEvents int
	JournalOld    int
	JournalHead   string
}

// TaskStatusRecords holds one task and the evidence of its latest attempt.
type TaskStatusRecords struct {
	Task TaskRecord
	// Attempts is every attempt of the task, in order (its cost and the run
	// budget are summed from them).
	Attempts      []AttemptRecord
	LastAttempt   *AttemptRecord
	ProbedAttempt *AttemptRecord
	Checks        []CheckRecord
	Assumptions   []Assumption
}
