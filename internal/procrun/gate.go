//go:build unix

package procrun

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// gateArg, as the first argument, makes a binary that links this package
// act as the start gate instead of doing its own work (see init).
const gateArg = "__gogol_start_gate__"

// gateExe is the binary started as the gate: this one, so the program is
// exec'd by a process that leaves its environment alone. A shell would add
// PWD and SHLVL, and on macOS the system shell drops every DYLD_* variable.
// Empty if it cannot be found; the shell gate is used then. On Linux it is
// /proc/self/exe, which names this process's binary even after the file
// was deleted or replaced (e.g. by an upgrade during a long run).
// Elsewhere it is a path, and gateFile is what was there at startup.
var gateExe, gateFile = gateBinary()

func gateBinary() (string, os.FileInfo) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/proc/self/exe"); err == nil {
			return "/proc/self/exe", nil
		}
	}
	path, err := os.Executable()
	if err != nil {
		return "", nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", nil
	}
	return path, fi
}

// gatePath returns the gate binary to start now, or "" for the shell gate:
// a path is used only while it still holds the binary this process was
// started from (the same file, size, modification and status change time:
// a rewrite that restores the modification time still changes the
// status change time). Anything else there would run before the attempt is
// recorded, without waiting for the gate.
func gatePath() string {
	if gateExe == "" || gateFile == nil {
		return gateExe
	}
	fi, err := os.Stat(gateExe)
	if err != nil || !os.SameFile(fi, gateFile) || fi.Size() != gateFile.Size() || !fi.ModTime().Equal(gateFile.ModTime()) ||
		changeTime(fi) != changeTime(gateFile) {
		return ""
	}
	return gateExe
}

// shellScript reports whether a file the kernel could not execute is a
// shell script without "#!", which a shell would run itself: not a binary
// (a NUL byte in its first line, as bash checks) and not a script whose
// "#!" interpreter failed.
func shellScript(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 128)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if line, _, ok := bytes.Cut(head, []byte("\n")); ok {
		head = line
	}
	return !bytes.HasPrefix(head, []byte("#!")) && !bytes.Contains(head, []byte{0})
}

// gatePayload releases gogol gate: the program's environment, as
// "<length>\n" and the entries separated by NUL bytes. The gate runs the
// program only once it has read all of it and the pipe has closed, so a
// release cut short by a dying orchestrator runs nothing.
func gatePayload(env []string) []byte {
	data := strings.Join(env, "\x00")
	return []byte(strconv.Itoa(len(data)) + "\n" + data)
}

func parseGatePayload(b []byte) ([]string, bool) {
	head, data, ok := bytes.Cut(b, []byte("\n"))
	if !ok {
		return nil, false
	}
	n, err := strconv.Atoi(string(head))
	if err != nil || n != len(data) {
		return nil, false
	}
	if n == 0 {
		return []string{}, true
	}
	return strings.Split(string(data), "\x00"), true
}

// gateUnusable reports whether starting the gate binary failed because the
// file cannot be run (gone, not executable, not a program).
func gateUnusable(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOEXEC) ||
		errors.Is(err, syscall.ETXTBSY)
}

func init() {
	if len(os.Args) >= 3 && os.Args[1] == gateArg {
		os.Exit(gateMain(os.Args[2:]))
	}
}

// gateMain reads the release (the program's environment, see gatePayload)
// from fd 3 until the pipe closes, then execs argv (argv[0] is the
// resolved program path) with that environment. If the pipe closes without
// a complete release (the orchestrator died before recording the process),
// nothing runs.
func gateMain(argv []string) int {
	gate := os.NewFile(3, "start-gate")
	data, err := io.ReadAll(gate)
	gate.Close()
	env, ok := parseGatePayload(data)
	if err != nil || !ok {
		return 125 // released by no one: the orchestrator is gone
	}
	err = syscall.Exec(argv[0], argv, env)
	if errors.Is(err, syscall.ENOEXEC) && shellScript(argv[0]) {
		// A script without "#!": run it with the shell, as a shell would.
		err = syscall.Exec("/bin/sh", append([]string{"sh"}, argv...), env)
	}
	fmt.Fprintf(os.Stderr, "gogol: exec %s: %v\n", argv[0], err)
	if errors.Is(err, syscall.ENOENT) {
		return 127
	}
	return 126
}
