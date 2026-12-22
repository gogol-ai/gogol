//go:build darwin

package proc

import (
	"encoding/binary"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var kernStartForm = regexp.MustCompile(`^\d+\.\d{6}$`)

func TestKernStartSelf(t *testing.T) {
	got := kernStart(os.Getpid())
	if !kernStartForm.MatchString(got) {
		t.Fatalf("kernStart(self) = %q, want <sec>.<usec>", got)
	}
	if fp := StartTime(os.Getpid()); fp != "kern:"+got {
		t.Errorf("StartTime(self) = %q, want kern:%s", fp, got)
	}
	for _, pid := range []int{0, -1} {
		if s := kernStart(pid); s != "" {
			t.Errorf("kernStart(%d) = %q, want \"\"", pid, s)
		}
	}
}

// The kernel fingerprint names the same second as ps (when ps can run:
// it cannot inside the sandbox).
func TestKernStartAgreesWithPs(t *testing.T) {
	pgid, _ := startGroup(t, "exec sleep 30")
	ps := startTime(pgid, "TZ=UTC")
	if ps == "" {
		t.Skip("ps cannot run here (sandbox?)")
	}
	k := kernStart(pgid)
	sec, _, ok := strings.Cut(k, ".")
	if !ok {
		t.Fatalf("kernStart = %q", k)
	}
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Unix(n, 0).UTC().Format("Mon Jan _2 15:04:05 2006"); got != ps {
		t.Errorf("kernel start %q (%s) != ps %q", got, k, ps)
	}
	if got := kernLstart(pgid, time.UTC); !sameLstart(got, ps) {
		t.Errorf("kernLstart %q != ps %q", got, ps)
	}
	if local := startTime(pgid, ""); !sameLstart(kernLstart(pgid, time.Local), local) {
		t.Errorf("kernLstart local %q != ps %q", kernLstart(pgid, time.Local), local)
	}
	if fp := StartTime(pgid); fp != "kern:"+k {
		t.Errorf("StartTime = %q, want kern:%s", fp, k)
	}
}

// A process that is gone (reaped) has no fingerprint.
func TestKernStartReapedPid(t *testing.T) {
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if s := kernStart(cmd.Process.Pid); s != "" {
		t.Errorf("kernStart(reaped pid) = %q, want \"\"", s)
	}
}

// A zombie (killed, not yet waited for) keeps its proc entry and its start
// time, as ps reports it too (design D6).
func TestKernStartZombie(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	before := kernStart(pid)
	if before == "" {
		t.Fatal("no start time for a running child")
	}
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// Wait until it is a zombie, without reaping it: p_stat (a char at
	// offset 36 of extern_proc, after p_un, p_vmspace, p_sigacts and
	// p_flag) becomes SZOMB.
	const pStat, szomb = 36, 5
	for deadline := time.Now().Add(5 * time.Second); ; {
		if b := kinfoProc(pid); len(b) > pStat && b[pStat] == szomb {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not become a zombie")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := kernStart(pid); got != before {
		t.Errorf("zombie start = %q, want %q (kept while running)", got, before)
	}
}

func TestParseKinfoStart(t *testing.T) {
	tv := func(sec int64, usec int32) []byte {
		b := make([]byte, 648)
		binary.LittleEndian.PutUint64(b[0:], uint64(sec))
		binary.LittleEndian.PutUint32(b[8:], uint32(usec))
		return b
	}
	for _, c := range []struct {
		name string
		buf  []byte
		want string
	}{
		{"empty (no such process)", nil, ""},
		{"short", tv(1765642071, 48213)[:15], ""},
		{"zero", tv(0, 0), ""},
		{"negative seconds", tv(-5, 1), ""},
		{"usec 1e6", tv(1765642071, 1000000), ""},
		{"negative usec", tv(1765642071, -1), ""},
		{"valid", tv(1765642071, 48213), "1765642071.048213"},
		{"valid, 16 bytes", tv(1765642071, 999999)[:16], "1765642071.999999"},
	} {
		if got := parseKinfoStart(c.buf); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The kinfo_proc offsets groupHasLiveMember reads hold on this machine:
// the test's own group lists the test process, running.
func TestKinfoGroupSelf(t *testing.T) {
	buf, err := kinfoGroup(syscall.Getpgrp())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for off := 0; off+kinfoSize <= len(buf); off += kinfoSize {
		e := buf[off : off+kinfoSize]
		if int(int32(binary.LittleEndian.Uint32(e[kinfoPidOff:]))) != os.Getpid() {
			continue
		}
		found = true
		if st := e[kinfoStatOff]; st != 2 { // SRUN
			t.Errorf("own p_stat = %d, want 2 (SRUN)", st)
		}
		if binary.LittleEndian.Uint32(e[kinfoFlagOff:])&procWexit != 0 {
			t.Error("own p_flag has P_WEXIT")
		}
	}
	if !found {
		t.Fatalf("own pid %d not in the %d-byte list of group %d", os.Getpid(), len(buf), syscall.Getpgrp())
	}
	if !liveInKinfo(buf) || !groupHasLiveMember(syscall.Getpgrp()) {
		t.Error("own group not live")
	}
}

func TestLiveInKinfo(t *testing.T) {
	entry := func(stat byte, flag uint32) []byte {
		e := make([]byte, kinfoSize)
		binary.LittleEndian.PutUint32(e[kinfoFlagOff:], flag)
		e[kinfoStatOff] = stat
		return e
	}
	cat := func(es ...[]byte) []byte {
		var b []byte
		for _, e := range es {
			b = append(b, e...)
		}
		return b
	}
	for _, tc := range []struct {
		name string
		buf  []byte
		want bool
	}{
		{"empty", nil, false},
		{"running", entry(2, 0x4004), true},
		{"sleeping", entry(3, 0), true},
		{"stopped", entry(4, 0), true},
		{"zombie", entry(procZomb, 0), false},
		{"exiting", entry(2, 0x4004|procWexit), false},
		{"zombie and exiting", cat(entry(procZomb, 0), entry(2, procWexit)), false},
		{"exiting and running", cat(entry(2, procWexit), entry(3, 0)), true},
	} {
		if got := liveInKinfo(tc.buf); got != tc.want {
			t.Errorf("%s: liveInKinfo = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A group whose only member is a zombie (exited, not yet reaped) is not
// alive, although it may still be signalled.
func TestGroupAliveZombie(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	defer cmd.Wait()
	if !GroupAlive(pgid) {
		t.Fatal("running group not alive")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// Not waited for: the process stays a zombie.
	deadline := time.Now().Add(10 * time.Second)
	for {
		buf, err := kinfoGroup(pgid)
		if err != nil {
			t.Fatal(err)
		}
		if len(buf) == kinfoSize && buf[kinfoStatOff] == procZomb {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no zombie in group %d: %d bytes", pgid, len(buf))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("kill(-pgid, 0) on the zombie's group: %v", syscall.Kill(-pgid, 0))
	if GroupAlive(pgid) {
		t.Error("group of a zombie alive")
	}
}
