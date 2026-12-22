package gitmodel

import "fmt"

// RawChange is one entry of `git diff-tree --raw`: a path whose mode or
// object differs between two commits.
type RawChange struct {
	Path             string
	OldMode, NewMode string // "000000" where absent
	OldID, NewID     string
	Status           byte // A, D, M, T
}

// KindVerifySnapshot is the Gogol-Kind trailer of a verify snapshot.
const KindVerifySnapshot = "verify-snapshot"

// SnapshotMessage is the message of a verify snapshot: a dangling
// commit of a run's uncommitted worktree that gogol verify judges. It names
// no task and no tree, so Names and IsLandCommit never match it and nothing
// is ever read back from it.
type SnapshotMessage struct {
	Run string
}

// String is the snapshot's message: a subject and the trailers.
func (m SnapshotMessage) String() string {
	return fmt.Sprintf("gogol: verify snapshot of run %s (uncommitted, not a run commit)\n\n%s: %s\n%s: %s\n",
		m.Run, TrailerRun, m.Run, TrailerKind, KindVerifySnapshot)
}

// Reflog is never written: a snapshot moves no ref.
func (SnapshotMessage) Reflog() string { return "" }

// IsVerifySnapshot reports whether trailers are those of a verify snapshot
// of run.
func IsVerifySnapshot(trailers map[string]string, run string) bool {
	_, task := trailers[TrailerTask]
	return trailers[TrailerRun] == run && trailers[TrailerKind] == KindVerifySnapshot && !task
}
