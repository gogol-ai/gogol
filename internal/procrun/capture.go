//go:build unix

package procrun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Captured describes a short program whose output is read into memory
// rather than written to logs: a specification provider program.
// It runs without a start gate, a marker, a sandbox or the GOGOL_* variables
// of an attempt.
type Captured struct {
	// Path is the program, already resolved (see LookPath); Args are its
	// arguments, Args[0] included, as the program sees them.
	Path string
	Args []string
	Dir  string
	// Env is the program's complete environment; for a name given twice
	// the last entry wins.
	Env   []string
	Stdin []byte
	// Timeout, if positive, stops the program's group once it has run that
	// long.
	Timeout time.Duration
	// MaxStdout, if positive, is the most standard output kept: the first
	// byte past it stops the group at once, without waiting for the
	// program to exit or for its timeout.
	MaxStdout int
	// StderrTail is how much of the end of standard error is kept; earlier
	// bytes are dropped and do not stop the program.
	StderrTail int
	// KillGrace is how long the group has between SIGTERM and SIGKILL when
	// it is stopped, and leftovers when the program has exited.
	KillGrace time.Duration
}

// CaptureResult is how a captured program ended and what it wrote.
type CaptureResult struct {
	Stdout []byte
	// Stderr is the end of standard error, at most StderrTail bytes;
	// StderrDropped says that bytes before it were dropped.
	Stderr        []byte
	StderrDropped bool
	// ExitCode is the exit status of a program that exited by itself, -1
	// when it was ended by a signal, which Signal then names.
	ExitCode int
	Signal   syscall.Signal
	// Why the group was stopped before the program exited, if it was.
	TimedOut  bool
	Overflow  bool // standard output passed MaxStdout
	Cancelled bool // ctx ended
	// Leftovers says that processes were still running in the program's
	// group when it ended; they were stopped.
	Leftovers bool
	// StdoutCut says that standard output was not read to its end: a
	// process outside the group still held it open when reading stopped,
	// so Stdout may be only part of what was written.
	StdoutCut bool
}

// captureBeforeWait, when set by a test, runs after the program has
// started and before Capture waits for it.
var captureBeforeWait func()

// ReaderWait is how long output is read after the program's group has
// been stopped: a process that left the group may hold the pipes open.
const ReaderWait = 2 * time.Second

// Capture runs c as the leader of a new session and process group, writes
// c.Stdin to its standard input, and reads its standard output and error at
// the same time as it runs, so that neither pipe fills and blocks it. When
// the program exits, when c.Timeout passes, when standard output passes
// c.MaxStdout and when ctx ends, every process still in the group is
// stopped. A process that has left the group is not found. The error is
// for a program that could not be started.
func Capture(ctx context.Context, c Captured) (CaptureResult, error) {
	var res CaptureResult
	outR, outW, err := os.Pipe()
	if err != nil {
		return res, err
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		return res, err
	}
	defer errR.Close()
	cmd := &exec.Cmd{
		Path:   c.Path,
		Args:   c.Args,
		Dir:    c.Dir,
		Env:    dedupEnv(c.Env),
		Stdin:  bytes.NewReader(c.Stdin),
		Stdout: outW,
		Stderr: errW,
		// No controlling terminal, and a group of its own whose id is the
		// leader's pid.
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
		// A program that never reads its standard input must not hold up
		// Wait once it has exited.
		WaitDelay: ReaderWait,
	}
	if err := ctx.Err(); err != nil {
		outW.Close()
		errW.Close()
		return res, err
	}
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		return res, err
	}
	pgid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	overflow := make(chan struct{})
	var overflowed atomic.Bool
	var stdout, stderr []byte
	var stdoutEOF atomic.Bool // standard output was read to its end
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := outR.Read(buf)
			if n > 0 && !overflowed.Load() {
				if c.MaxStdout > 0 && len(stdout)+n > c.MaxStdout {
					overflowed.Store(true)
					close(overflow)
				} else {
					stdout = append(stdout, buf[:n]...)
				}
			}
			if err != nil {
				stdoutEOF.Store(errors.Is(err, io.EOF))
				return
			}
		}
	}()
	go func() {
		defer readers.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := errR.Read(buf)
			if n > 0 {
				stderr = append(stderr, buf[:n]...)
				if c.StderrTail >= 0 && len(stderr) > c.StderrTail {
					drop := len(stderr) - c.StderrTail
					stderr = append(stderr[:0:0], stderr[drop:]...)
					res.StderrDropped = true
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var timeout <-chan time.Time
	if c.Timeout > 0 {
		t := time.NewTimer(c.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	if captureBeforeWait != nil {
		captureBeforeWait()
	}
	var waitErr error
	exited := false
	select {
	case waitErr = <-done:
		exited = true
	case <-ctx.Done():
		res.Cancelled = true
	case <-timeout:
		res.TimedOut = true
	case <-overflow:
		res.Overflow = true
	}
	if !exited {
		if leaderExited(pgid) {
			// It exited in the same moment: its status decides, unless the
			// output was too long or ctx ended. A timeout that met the exit
			// is not one.
			waitErr, exited = <-done, true
			res.TimedOut = false
		} else {
			stopGroup(pgid, c.KillGrace, done)
		}
	}
	// A cancel is the caller's and is never lost, even when the program
	// exited in the same moment and select saw that first.
	if ctx.Err() != nil {
		res.Cancelled = true
	}
	// Anything the program left running in its group is stopped with it.
	res.Leftovers = stopLeftovers(pgid, c.KillGrace)

	finished := make(chan struct{})
	go func() { readers.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(ReaderWait):
		// A process outside the group holds a pipe: stop reading.
		outR.Close()
		errR.Close()
		<-finished
	}
	res.Stdout, res.Stderr = stdout, stderr
	res.StdoutCut = !stdoutEOF.Load()
	if overflowed.Load() {
		res.Overflow = true
	}
	if !exited {
		res.ExitCode = -1
		return res, nil
	}
	var ee *exec.ExitError
	switch {
	case waitErr == nil, errors.Is(waitErr, exec.ErrWaitDelay):
		res.ExitCode = 0
	case errors.As(waitErr, &ee):
		res.ExitCode = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			res.Signal = ws.Signal()
		}
	default:
		return res, waitErr
	}
	return res, nil
}
