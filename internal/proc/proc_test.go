//go:build unix

package proc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startGroup starts script in its own process group. A single goroutine reaps
// the leader; the returned channel closes once it has exited.
func startGroup(t *testing.T, script string) (pgid int, exited <-chan struct{}) {
	t.Helper()
	return start(t, script, &syscall.SysProcAttr{Setsid: true}) // as procrun starts attempts
}

func start(t *testing.T, script string, attr *syscall.SysProcAttr) (pgid int, exited <-chan struct{}) {
	t.Helper()
	pgid, _, exited = startWith(t, script, attr, false)
	return pgid, exited
}

// startMarked starts script as procrun starts an attempt: in a session of
// its own, holding a locked marker file it passes on to what it starts.
func startMarked(t *testing.T, script string) (pgid int, marker string, exited <-chan struct{}) {
	t.Helper()
	return startWith(t, script, &syscall.SysProcAttr{Setsid: true}, true)
}

func startWith(t *testing.T, script string, attr *syscall.SysProcAttr, marked bool) (pgid int, marker string, exited <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = attr
	var mf *os.File
	if marked {
		marker = filepath.Join(t.TempDir(), "attempt.alive")
		f, err := os.OpenFile(marker, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		mf = f
		cmd.ExtraFiles = []*os.File{f}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if mf != nil {
		mf.Close()
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	pgid = cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL); <-done })
	return pgid, marker, done
}

func TestClassifyLiveGroup(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 60")
	start := StartTime(pgid)
	if start == "" {
		t.Skip("start time not readable here")
	}
	if got := Classify(pgid, start, ""); got != Ours {
		t.Errorf("same start: %v", got)
	}
	// A reused id: the fingerprint recorded is another process's, of the
	// same kind (so this works for every kind, and without ps).
	other, _ := startGroup(t, "exec sleep 60")
	if strings.HasPrefix(start, "utc:") {
		time.Sleep(1100 * time.Millisecond) // ps has one-second resolution
	} else {
		time.Sleep(50 * time.Millisecond) // Linux counts clock ticks
	}
	later, _ := startGroup(t, "exec sleep 60")
	otherStart, laterStart := StartTime(other), StartTime(later)
	if otherStart == "" || otherStart == laterStart {
		t.Fatalf("fingerprints of two processes: %q, %q", otherStart, laterStart)
	}
	if got := Classify(later, otherStart, ""); got != Gone {
		t.Errorf("reused id (different start) must be Gone, got %v", got)
	}
	if got := Classify(pgid, "", ""); got != Unverified {
		t.Errorf("no fingerprint: %v", got)
	}
}

func TestClassifySurvivorsAfterLeaderExit(t *testing.T) {
	pgid, marker, exited := startMarked(t, "sleep 60 & exit 0")
	<-exited // leader reaped, the background child keeps the group alive
	if !GroupAlive(pgid) {
		t.Fatal("group should be alive")
	}
	if got := Classify(pgid, "recorded", marker); got != Ours {
		t.Errorf("survivors of the recorded group: %v", got)
	}
}

// Found by review: a foreign session leader that reused the recorded id and
// exited, leaving its group behind (a double-forked daemon), has the same
// ids as the attempt's survivors. It does not hold the attempt's marker.
func TestClassifyForeignSessionWithSameIdUnverified(t *testing.T) {
	pgid, exited := startGroup(t, "sleep 60 & exit 0") // setsid, no marker
	<-exited
	if !GroupAlive(pgid) {
		t.Fatal("group should be alive")
	}
	// The attempt's marker exists but nothing holds it any more.
	stale := filepath.Join(t.TempDir(), "attempt.alive")
	os.WriteFile(stale, nil, 0o600)
	for _, marker := range []string{"", stale, filepath.Join(t.TempDir(), "missing")} {
		if got := Classify(pgid, "recorded", marker); got != Unverified {
			t.Errorf("marker %q: %v, want unverified", marker, got)
		}
	}
}

// A group whose id equals the recorded one but that is not a session of
// its own (another program's pipeline, after the recorded group ended and
// the pid was reused) is never treated as ours once its leader is gone.
func TestClassifySurvivorsOutsideSessionUnverified(t *testing.T) {
	pgid, exited := start(t, "sleep 60 & exit 0", &syscall.SysProcAttr{Setpgid: true})
	<-exited
	if !GroupAlive(pgid) {
		t.Fatal("group should be alive")
	}
	if got := Classify(pgid, "recorded", ""); got != Unverified {
		t.Errorf("foreign survivors: %v, want unverified", got)
	}
}

func TestKillGroup(t *testing.T) {
	pgid, _ := startGroup(t, "sleep 60 & sleep 60 & wait")
	if err := KillGroup(pgid, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := Classify(pgid, "x", ""); got != Gone {
		t.Errorf("after kill: %v", got)
	}
	if err := KillGroup(pgid, time.Second); err != nil {
		t.Errorf("killing a gone group must succeed: %v", err)
	}
}

func TestGroupAliveRejectsInvalid(t *testing.T) {
	for _, p := range []int{0, 1, -5} {
		if GroupAlive(p) {
			t.Errorf("GroupAlive(%d) = true", p)
		}
	}
}

// The fingerprint must not depend on the caller's time zone: a run started
// under one TZ and resumed under another still recognises its group.
func TestStartTimeIgnoresTZ(t *testing.T) {
	pgid, _ := startGroup(t, "sleep 30")
	t.Setenv("TZ", "Asia/Tokyo")
	tokyo := StartTime(pgid)
	legacy := startTime(pgid, "") // the pre-UTC fingerprint, in local time; "" without ps
	t.Setenv("TZ", "America/Los_Angeles")
	if la := StartTime(pgid); tokyo == "" || la != tokyo {
		t.Fatalf("StartTime under Tokyo = %q, under LA = %q", tokyo, la)
	}
	if got := Classify(pgid, tokyo, ""); got != Ours {
		t.Fatalf("Classify after TZ change = %v, want ours", got)
	}
	// A fingerprint recorded in local time by an older binary still matches
	// when resumed in the same zone.
	t.Setenv("TZ", "Asia/Tokyo")
	if legacy == "" {
		t.Skip("ps cannot run here (sandbox); legacy path not exercised")
	}
	if legacy == tokyo {
		t.Skip("local time equals UTC here; legacy path not exercised")
	}
	if got := Classify(pgid, legacy, ""); got != Ours {
		t.Fatalf("Classify(legacy fingerprint) = %v, want ours", got)
	}
}

// If the leader's start time cannot be read while the leader runs (ps
// fails, or /proc on Linux), the group's identity is unknown: it must not
// be treated as ours (and killed).
func TestClassifyPsFailureIsUnverified(t *testing.T) {
	pgid, _ := startGroup(t, "sleep 30")
	start := StartTime(pgid)
	startTimeHook = func(int, string) string { return "" }
	kernelStartHook = func(int) string { return "" }
	kernStartHook = func(int) string { return "" }
	t.Cleanup(func() { startTimeHook, kernelStartHook, kernStartHook = nil, nil, nil })
	if got := Classify(pgid, start, ""); got != Unverified {
		t.Fatalf("Classify with failing ps = %v, want unverified", got)
	}
}

// Found by review: the local-time comparison is for fingerprints recorded
// by older binaries only. A new fingerprint matches exactly, so a reused pid
// whose process started exactly the zone offset later is not taken as ours.
func TestLocalTimeFallbackOnlyForLegacy(t *testing.T) {
	pgid, _ := startGroup(t, "sleep 30")
	t.Setenv("TZ", "Asia/Tokyo")
	local := startTime(pgid, "")
	utc := startTime(pgid, "TZ=UTC")
	if local == "" || local == utc {
		t.Skip("ps unavailable or local time equals UTC")
	}
	if got := Classify(pgid, local, ""); got != Ours {
		t.Errorf("legacy local fingerprint: %v, want ours", got)
	}
	if got := Classify(pgid, "utc:"+local, ""); got != Gone {
		t.Errorf("new fingerprint compared in local time: %v, want gone", got)
	}
	if fp := StartTime(pgid); !strings.HasPrefix(fp, "utc:") && !strings.HasPrefix(fp, "proc:") && !strings.HasPrefix(fp, "kern:") {
		t.Errorf("StartTime = %q, want a tagged fingerprint", fp)
	}
}

// Found by review: the marker was checked apart from the group. A process
// of the attempt that escaped into its own session keeps the marker; that
// must not make an unrelated group that reused the id look like ours.
func TestClassifyMarkerHeldOutsideGroupUnverified(t *testing.T) {
	_, marker, _ := startMarked(t, "exec sleep 60") // the escaped process
	foreign, exited := startGroup(t, "sleep 60 & exit 0")
	<-exited
	if !GroupAlive(foreign) || !MarkerHeld(marker) {
		t.Fatal("setup")
	}
	if got := Classify(foreign, "recorded", marker); got != Unverified {
		t.Errorf("foreign group with the marker held elsewhere: %v, want unverified", got)
	}
}

// hookStarts stubs every start-time reader for the test: ps returns
// psUTC and psLocal ("" TZ), the kernel readers return kern and "".
func hookStarts(t *testing.T, psUTC, psLocal string, kern func(int) string) {
	t.Helper()
	startTimeHook = func(_ int, tz string) string {
		if tz == "" {
			return psLocal
		}
		return psUTC
	}
	kernelStartHook = func(int) string { return "" }
	kernStartHook = kern
	t.Cleanup(func() { startTimeHook, kernelStartHook, kernStartHook = nil, nil, nil })
}

// Fingerprints recorded by older binaries are compared through ps exactly
// as before, never through the kernel read; without ps they are unverified.
func TestOldFingerprintFormsUsePs(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 60")
	const utc, local = "Thu Jan  1 00:00:00 1970", "Thu Jan  1 09:00:00 1970"
	noKern := func(int) string { panic("old fingerprint forms must not use the kernel read") }
	hookStarts(t, utc, local, noKern)
	for fp, want := range map[string]Status{
		"utc:" + utc:                   Ours,
		utc:                            Ours, // untagged, UTC
		local:                          Ours, // untagged, recorder's local time
		"utc:Fri Jan  2 00:00:00 1970": Gone,
		"Fri Jan  2 00:00:00 1970":     Gone,
		"utc:" + local:                 Gone, // tagged values get no local-time check
	} {
		if got := Classify(pgid, fp, ""); got != want {
			t.Errorf("Classify(%q) = %v, want %v", fp, got, want)
		}
	}
	// ps cannot run (the sandbox) and the kernel start cannot be read.
	hookStarts(t, "", "", func(int) string { return "" })
	for _, fp := range []string{"utc:" + utc, utc, local} {
		if got := Classify(pgid, fp, ""); got != Unverified {
			t.Errorf("without ps or kernel, Classify(%q) = %v, want unverified", fp, got)
		}
	}
}

// "Old fingerprint compared inside the sandbox" and "Old
// fingerprint of a reused id inside the sandbox": without ps, utc: and
// untagged fingerprints are compared with the kernel start formatted as ps
// prints it, in UTC, and for untagged ones also in local time.
func TestOldFingerprintFormsWithoutPs(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 60")
	t.Setenv("TZ", "Asia/Tokyo")
	loc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skip("no zone data")
	}
	saved := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = saved })
	start := time.Date(2026, 12, 3, 4, 5, 6, 0, time.UTC)
	hookStarts(t, "", "", func(int) string { return fmt.Sprintf("%d.123456", start.Unix()) })
	utc := "Thu Dec  3 04:05:06 2026"
	local := "Thu Dec  3 13:05:06 2026"
	for fp, want := range map[string]Status{
		"utc:" + utc:                   Ours,
		"utc:Thu Dec 3 04:05:06 2026":  Ours, // padding differs
		utc:                            Ours,
		local:                          Ours,
		"utc:" + local:                 Gone, // tagged: no local-time check
		"utc:Thu Dec  3 04:05:07 2026": Gone,
		"Thu Dec  3 04:05:07 2026":     Gone,
	} {
		if got := Classify(pgid, fp, ""); got != want {
			t.Errorf("Classify(%q) = %v, want %v", fp, got, want)
		}
	}
}

// A kind this binary does not know (a newer binary's) is never compared
// as an untagged ps string: the group is unverified.
func TestUnknownFingerprintKindUnverified(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 60")
	hookStarts(t, "zzz:1", "zzz:1", func(int) string { return "1.000001" })
	for _, fp := range []string{"zzz:1", "darwin:1765642071.048213"} {
		if got := Classify(pgid, fp, ""); got != Unverified {
			t.Errorf("Classify(%q) = %v, want unverified", fp, got)
		}
	}
}

// A kern: fingerprint whose current start cannot be read is unverified;
// one that differs only in microseconds (a pid reused within the same
// second) is gone.
func TestKernFingerprint(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 60")
	const s = "1765642071"
	hookStarts(t, "", "", func(int) string { return "" })
	if got := Classify(pgid, "kern:"+s+".000001", ""); got != Unverified {
		t.Errorf("unreadable kernel start: %v, want unverified", got)
	}
	hookStarts(t, "Thu Jan  1 00:00:00 1970", "", func(int) string { return s + ".000002" })
	if got := Classify(pgid, "kern:"+s+".000001", ""); got != Gone {
		t.Errorf("same second, other microsecond: %v, want gone", got)
	}
	if got := Classify(pgid, "kern:"+s+".000002", ""); got != Ours {
		t.Errorf("same kernel start: %v, want ours", got)
	}
	if got := StartTime(pgid); got != "kern:"+s+".000002" {
		t.Errorf("StartTime = %q, want the kern: kind first", got)
	}
}
