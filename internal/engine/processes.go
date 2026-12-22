package engine

import "time"

// Processes is what the engine asks the operating system about the process
// groups a crashed orchestrator left behind: of an attempt, on resume, and
// of a setup. The engine's maker gives New one (the local adapter asks the
// system).
type Processes interface {
	// Classify says what is left of the group recorded with its leader's
	// start time and marker file.
	Classify(pgid int, start, marker string) ProcessStatus
	// KillGroup stops the group and waits up to wait for it to be gone.
	KillGroup(pgid int, wait time.Duration) error
}

// ProcessStatus is what Classify found of a recorded process group.
type ProcessStatus int

const (
	ProcessGone       ProcessStatus = iota // nothing of the recorded group is running
	ProcessOurs                            // the recorded group is still running
	ProcessUnverified                      // a group with that id runs but ownership cannot be verified
)

func (s ProcessStatus) String() string {
	return [...]string{"gone", "ours", "unverified"}[s]
}
