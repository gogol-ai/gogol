//go:build darwin

package proc

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

// kernStart returns "<seconds>.<microseconds>" for process pid: the start
// time the kernel keeps in kinfo_proc (kp_proc.p_starttime), read with one
// sysctl call (CTL_KERN, KERN_PROC, KERN_PROC_PID, pid) and no external
// program, so that it also works inside the OS sandbox, which denies
// running ps. It returns "" if pid does not exist or cannot be read.
func kernStart(pid int) string {
	return parseKinfoStart(kinfoProc(pid))
}

// kinfoProc returns the kinfo_proc of process pid, or nil if there is none
// or it cannot be read.
func kinfoProc(pid int) []byte {
	if pid <= 0 {
		return nil
	}
	mib := [4]int32{1, 14, 1, int32(pid)} // CTL_KERN, KERN_PROC, KERN_PROC_PID
	var buf [1024]byte                    // sizeof(kinfo_proc) is 648 on 64-bit darwin
	n := uintptr(len(buf))
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
	if errno != 0 || n > uintptr(len(buf)) {
		return nil
	}
	return buf[:n]
}

// parseKinfoStart reads the start time at the head of a kinfo_proc: a
// struct timeval of int64 seconds and int32 microseconds, little-endian,
// padded to 16 bytes. A short buffer (no such process) or an implausible
// value gives "".
func parseKinfoStart(buf []byte) string {
	if len(buf) < 16 {
		return ""
	}
	sec := int64(binary.LittleEndian.Uint64(buf[0:8]))
	usec := int32(binary.LittleEndian.Uint32(buf[8:12]))
	if sec <= 0 || usec < 0 || usec >= 1e6 {
		return ""
	}
	return fmt.Sprintf("%d.%06d", sec, usec)
}

// Offsets into a 64-bit darwin kinfo_proc (sys/sysctl.h, sys/proc.h): its
// kp_proc is a struct extern_proc, whose p_flag, p_stat and p_pid follow
// the start time and two pointers.
const (
	kinfoSize    = 648
	kinfoFlagOff = 32 // int32 p_flag
	kinfoStatOff = 36 // char p_stat
	kinfoPidOff  = 40 // int32 p_pid

	procWexit = 0x00002000 // P_WEXIT: the process is exiting
	procZomb  = 5          // SZOMB: exited, waiting to be reaped
)

// groupHasLiveMember reports whether a process of group pgid is neither a
// zombie nor exiting. darwin answers kill(-pgid, 0) with EPERM, as if a
// process of another user were in the group, both for a group of zombies
// and, for a moment after wait returned, for the group of a reaped leader
// that left nothing behind: the leader is off the process lists but still
// linked to its group. Counting that as alive reported leftovers of a
// program that left none. If the group's processes cannot be listed it
// assumes alive.
func groupHasLiveMember(pgid int) bool {
	for try := 0; ; try++ {
		buf, err := kinfoGroup(pgid)
		if err != nil {
			return true
		}
		if liveInKinfo(buf) {
			return true
		}
		// The list is a snapshot taken one process at a time: a member
		// that forked and then exited during it may have been seen exiting
		// while its child was not seen yet. A child that runs can be
		// signalled; one more list settles it.
		if try == 1 || syscall.Kill(-pgid, 0) != nil {
			return false
		}
	}
}

// kinfoGroup returns the kinfo_proc entries of the processes in group pgid
// (CTL_KERN, KERN_PROC, KERN_PROC_PGRP, pgid).
func kinfoGroup(pgid int) ([]byte, error) {
	mib := [4]int32{1, 14, 2, int32(pgid)}
	for try := 0; try < 5; try++ {
		var n uintptr
		if _, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
			uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
			0, uintptr(unsafe.Pointer(&n)), 0, 0); errno != 0 {
			return nil, errno
		}
		n += 8 * kinfoSize // room for members that join meanwhile
		buf := make([]byte, n)
		_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
			uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
			uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)), 0, 0)
		if errno == syscall.ENOMEM {
			continue // the group grew past the room left
		}
		if errno != 0 {
			return nil, errno
		}
		if n%kinfoSize != 0 {
			return nil, fmt.Errorf("kinfo_proc list of %d bytes", n)
		}
		return buf[:n], nil
	}
	return nil, syscall.ENOMEM
}

// liveInKinfo reports whether a list of kinfo_proc entries has a process
// that is neither a zombie nor exiting.
func liveInKinfo(buf []byte) bool {
	for off := 0; off+kinfoSize <= len(buf); off += kinfoSize {
		e := buf[off : off+kinfoSize]
		flag := binary.LittleEndian.Uint32(e[kinfoFlagOff:])
		if e[kinfoStatOff] != procZomb && flag&procWexit == 0 {
			return true
		}
	}
	return false
}
