//go:build unix

// Package proc identifies and signals Unix process groups, used to detect
// task processes that outlived a dead orchestrator. It also starts a child
// in a process group of its own and opens a URL with the platform's opener.
package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// StartTime returns a fingerprint of the start of process pid, or "" if it
// cannot be determined. It is only meaningful when compared (by Classify)
// to another value produced on the same machine, and does not depend on the
// caller's time zone. Its kind is in its prefix:
//
//   - "proc:<boot id>:<start ticks>" on Linux: the kernel's start time in
//     clock ticks since boot, which, unlike ps's wall-clock start time,
//     does not change when the clock is stepped.
//   - "kern:<seconds>.<microseconds>" on macOS: the kernel's start time
//     (kinfo_proc p_starttime, read with sysctl), with microseconds padded
//     to 6 digits. It needs no external program, so it can be read inside
//     the OS sandbox.
//   - "utc:<lstart>" elsewhere, or when the kernel read fails: the start
//     time as printed by ps, in UTC, with one-second resolution.
//
// Fingerprints without a prefix were recorded by older binaries: ps start
// times, in UTC or (before that) in the recorder's local time. Binaries
// older than the "kern:" kind take a "kern:" fingerprint for such an
// untagged one, find it never matches and treat a live group as gone:
// a run recorded by this binary must not be resumed by an older one while
// its attempts may still run.
func StartTime(pid int) string {
	if s := kernelStartOf(pid); s != "" {
		return "proc:" + s
	}
	if s := kernStartOf(pid); s != "" {
		return "kern:" + s
	}
	if s := startTime(pid, "TZ=UTC"); s != "" {
		return "utc:" + s
	}
	return ""
}

// sameStart compares the start of the process pid now running with the
// recorded fingerprint. known is false if the current start cannot be
// determined.
func sameStart(pid int, recorded string) (same, known bool) {
	if rest, ok := strings.CutPrefix(recorded, "proc:"); ok {
		cur := kernelStartOf(pid)
		return cur == rest, cur != ""
	}
	if rest, ok := strings.CutPrefix(recorded, "kern:"); ok {
		cur := kernStartOf(pid)
		return cur == rest, cur != ""
	}
	if rest, ok := strings.CutPrefix(recorded, "utc:"); ok {
		cur := startTime(pid, "TZ=UTC")
		if cur == "" {
			// ps cannot run (the sandbox): the kernel start, as ps prints it.
			cur = kernLstart(pid, time.UTC)
			return sameLstart(cur, rest), cur != ""
		}
		return cur == rest, cur != ""
	}
	if unknownKind(recorded) {
		// A kind from a newer binary: it cannot be compared here.
		return false, false
	}
	// An older binary's fingerprint: in UTC, or in the local time of the
	// process that recorded it (accepted in this process's zone). Only such
	// fingerprints get the second comparison, which a reused pid starting
	// exactly the zone offset later would also pass.
	cur := startTime(pid, "TZ=UTC")
	if cur == "" {
		// ps cannot run (the sandbox): the kernel start, as ps prints it,
		// in UTC and in this process's local time.
		cur = kernLstart(pid, time.UTC)
		if cur == "" {
			return false, false
		}
		return sameLstart(cur, recorded) || sameLstart(kernLstart(pid, time.Local), recorded), true
	}
	return cur == recorded || startTime(pid, "") == recorded, true
}

// lstartLayout is how ps -o lstart prints a time with LC_ALL=C.
const lstartLayout = "Mon Jan _2 15:04:05 2006"

// kernLstart is the start of pid read from the kernel (darwin only; ""
// elsewhere or when it cannot be read), formatted in loc as ps -o lstart
// prints it, for comparing fingerprints that older binaries recorded with
// ps when ps cannot run.
func kernLstart(pid int, loc *time.Location) string {
	k := kernStartOf(pid)
	secs, _, _ := strings.Cut(k, ".")
	sec, err := strconv.ParseInt(secs, 10, 64)
	if k == "" || err != nil || sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).In(loc).Format(lstartLayout)
}

// sameLstart compares two ps start times with runs of spaces collapsed, so
// that day padding does not matter.
func sameLstart(a, b string) bool {
	return a != "" && strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// unknownKind reports whether recorded starts with a tag ("^[a-z]+:") this
// binary does not know. Untagged ps start times begin with a capitalised
// weekday (LC_ALL=C), so they never look tagged.
func unknownKind(recorded string) bool {
	tag, _, ok := strings.Cut(recorded, ":")
	if !ok || tag == "" {
		return false
	}
	for _, c := range tag {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// startTimeHook replaces ps in tests, kernelStartHook /proc and
// kernStartHook the darwin sysctl read.
var (
	startTimeHook   func(pid int, tz string) string
	kernelStartHook func(pid int) string
	kernStartHook   func(pid int) string
)

func kernStartOf(pid int) string {
	if kernStartHook != nil {
		return kernStartHook(pid)
	}
	return kernStart(pid)
}

func kernelStartOf(pid int) string {
	if kernelStartHook != nil {
		return kernelStartHook(pid)
	}
	return kernelStart(pid)
}

// startTime runs ps with extra environment settings; tz "" keeps the
// caller's time zone, as fingerprints recorded before StartTime fixed UTC
// did.
func startTime(pid int, tz string) string {
	if startTimeHook != nil {
		return startTimeHook(pid, tz)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if tz != "" {
		cmd.Env = append(cmd.Env, tz)
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// GroupAlive reports whether any process in group pgid is running. A
// zombie (exited, not yet reaped) does not count: with no init process to
// reap them (a container started without --init), killed processes stay
// zombies, and the group would never look gone.
func GroupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	return groupHasLiveMember(pgid)
}

// Status is the result of Classify.
type Status int

const (
	Gone       Status = iota // nothing of the recorded group is running
	Ours                     // the recorded group is still running
	Unverified               // a group with that id runs but ownership cannot be verified
)

func (s Status) String() string {
	return [...]string{"gone", "ours", "unverified"}[s]
}

// Classify decides whether the process group recorded as (pgid, start,
// marker) is still running. The group leader is the process whose pid
// equals pgid; marker is the attempt's lock file, held by its processes.
//
//   - group not alive: Gone.
//   - no recorded start time: Unverified (never safe to signal).
//   - leader no longer exists but the group does: Ours if the attempt's
//     marker is still locked (some process of the attempt runs) and a
//     survivor is in the session the attempt started (its session id
//     equals pgid: attempts run as session leaders), else Unverified. Ids
//     alone are not enough: after the recorded group ended, the id may have
//     been reused by another group or session (a pipeline, a daemon) whose
//     leader has exited too; such processes do not hold the marker.
//   - leader exists but its start time cannot be read (sysctl or ps failed
//     or timed out), or start is of a kind this binary does not know:
//     Unverified.
//   - leader exists with the recorded start time: Ours.
//   - leader exists with a different start time: the id was reused by an
//     unrelated process after the recorded group ended: Gone.
func Classify(pgid int, start, marker string) Status {
	if !GroupAlive(pgid) {
		return Gone
	}
	if start == "" {
		return Unverified
	}
	if !leaderExists(pgid) {
		return survivors(pgid, marker)
	}
	same, known := sameStart(pgid, start)
	switch {
	case same:
		return Ours
	case !known:
		// The leader may have exited just now, or ps failed: only the
		// former is safe to treat as ours.
		if !leaderExists(pgid) && GroupAlive(pgid) {
			return survivors(pgid, marker)
		}
		return Unverified
	}
	return Gone
}

// survivors classifies a live group whose leader has exited: Ours if a
// process of the group, in session pgid, holds the attempt's marker open;
// Unverified otherwise (including when that cannot be determined). The
// holder must be in the group itself: a process of the attempt that
// escaped into a session of its own keeps the marker too, and then says
// nothing about whoever reused the id.
func survivors(pgid int, marker string) Status {
	if !MarkerHeld(marker) {
		return Unverified
	}
	held, err := groupHoldsMarker(pgid, marker)
	if err != nil || !held {
		return Unverified
	}
	return Ours
}

// inAttemptGroup reports whether process pid is in group and session pgid.
func inAttemptGroup(pid, pgid int) bool {
	pg, err := syscall.Getpgid(pid)
	if err != nil || pg != pgid {
		return false
	}
	sid, err := Getsid(pid)
	return err == nil && sid == pgid
}

// MarkerHeld reports whether the marker file at path is locked by another
// open file, i.e. a process that inherited it still runs. A missing path or
// file is not held.
func MarkerHeld(path string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// leaderExists reports whether a process with pid pgid exists.
func leaderExists(pgid int) bool {
	err := syscall.Kill(pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// KillGroup sends SIGKILL to the group and waits until it is gone. A
// group of only zombies or exiting processes counts as gone, although on
// darwin it refuses the signal with EPERM.
func KillGroup(pgid int, wait time.Duration) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if err != nil && !errors.Is(err, syscall.ESRCH) && (!errors.Is(err, syscall.EPERM) || GroupAlive(pgid)) {
		return err
	}
	deadline := time.Now().Add(wait)
	for GroupAlive(pgid) {
		if time.Now().After(deadline) {
			return errors.New("process group still alive after SIGKILL")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}
