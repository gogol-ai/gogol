//go:build unix

package proc

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestStartGroup(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out bytes.Buffer
	c, err := StartGroup(ChildSpec{
		Path:       "/bin/sh",
		Args:       []string{"-c", `echo "$CHILD_VAR $(pwd)"; echo pid >&3; exit 7`},
		Dir:        "/",
		Stdout:     &out,
		Stderr:     &out,
		ExtraFiles: []*os.File{w},
		Env:        []string{"CHILD_VAR=yes", "PATH=/usr/bin:/bin"},
	})
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	pid := c.cmd.Process.Pid
	pgid, err := syscall.Getpgid(pid)
	if err == nil && pgid != pid {
		t.Errorf("child's process group is %d, want its own (%d)", pgid, pid)
	}
	if code := c.Wait(); code != 7 {
		t.Errorf("exit code %d, want 7", code)
	}
	if got := out.String(); got != "yes /\n" {
		t.Errorf("output %q", got)
	}
	var fd3 bytes.Buffer
	fd3.ReadFrom(r)
	if strings.TrimSpace(fd3.String()) != "pid" {
		t.Errorf("descriptor 3 got %q", fd3.String())
	}
}

func TestStartGroupSignal(t *testing.T) {
	c, err := StartGroup(ChildSpec{Path: "/bin/sleep", Args: []string{"30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := c.Wait(); code != -1 {
		t.Errorf("exit code %d after SIGTERM, want -1", code)
	}
}

func TestStartGroupMissingProgram(t *testing.T) {
	if _, err := StartGroup(ChildSpec{Path: "/nonexistent/" + strconv.Itoa(os.Getpid())}); err == nil {
		t.Fatal("started a program that does not exist")
	}
}
