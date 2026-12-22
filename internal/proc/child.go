//go:build unix

package proc

import (
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// ChildSpec describes a child process started by StartGroup.
type ChildSpec struct {
	// Path is the program; Args its arguments, without the program name.
	Path string
	Args []string
	// Dir is the working directory ("" for gogol's own).
	Dir string
	// Stdout and Stderr receive the child's output.
	Stdout, Stderr io.Writer
	// ExtraFiles are passed on as descriptors 3 and up.
	ExtraFiles []*os.File
	// Env is the environment (nil for gogol's own).
	Env []string
}

// Child is a process started by StartGroup.
type Child struct {
	cmd *exec.Cmd
}

// StartGroup starts the child in a process group of its own, so that it
// does not get the terminal's signals itself: the caller passes on those it
// wants it to have, with Signal.
func StartGroup(spec ChildSpec) (*Child, error) {
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Stdout, cmd.Stderr = spec.Stdout, spec.Stderr
	cmd.ExtraFiles = spec.ExtraFiles
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Child{cmd: cmd}, nil
}

// Signal sends s to the child (not to its group).
func (c *Child) Signal(s os.Signal) error { return c.cmd.Process.Signal(s) }

// Wait waits for the child to exit and returns its exit code, -1 if a
// signal ended it or it could not be waited for.
func (c *Child) Wait() int {
	_ = c.cmd.Wait()
	return c.cmd.ProcessState.ExitCode()
}

// OpenURL starts the platform's opener (open on macOS, xdg-open elsewhere)
// with url, without a shell, and does not wait for it: the opener is reaped
// in the background.
func OpenURL(url string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, url)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
