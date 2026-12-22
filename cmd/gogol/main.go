package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/gogol-ai/gogol/internal/cli"
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	// The first SIGINT, SIGTERM or SIGHUP (the terminal closed) cancels the
	// command gracefully: running tasks get SIGTERM and kill_grace. After
	// it the signals get their default action again, so a second one ends
	// gogol at once, leaving running tasks for resume --kill-orphans.
	// SIGINT or SIGHUP ignored when gogol started (nohup, a background
	// job of a non-interactive shell) stays ignored: handling it would undo
	// that. Go cannot tell whether SIGTERM was ignored, so it is always
	// handled.
	var handled []os.Signal
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			handled = append(handled, s)
		}
	}
	sigs := make(chan os.Signal, 1)
	if len(handled) > 0 {
		signal.Notify(sigs, handled...)
	}
	// Writing to a closed pipe (the reader of `gogol run | tee log` ended
	// on the same Ctrl-C) must fail the write, not kill gogol before
	// it has stopped its tasks. Notify, unlike Ignore, is not inherited by
	// the programs gogol starts: they keep the default SIGPIPE.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	go func() {
		s := <-sigs
		if cli.ForwardsSignals(os.Args[1:]) {
			// A group command passes every signal on to the member command
			// it waits for, once each, and must outlive it to record how
			// it ended: the signals keep their handler.
			cancel()
			return
		}
		signal.Reset(handled...)
		cancel() // first: the message below may fail to write
		if len(os.Args) > 1 && os.Args[1] == "serve" {
			// The server runs no task: it only stops serving.
			fmt.Fprintf(os.Stderr, "gogol: %v: stopping the server\n", s)
			return
		}
		fmt.Fprintf(os.Stderr, "gogol: %v: cancelling; send it again to quit at once (running tasks may then be left behind, or die at their next write to the output gogol no longer reads; see resume --kill-orphans)\n", s)
	}()
	if os.Getpid() == 1 && len(os.Args) > 1 && (os.Args[1] == "run" || os.Args[1] == "resume") {
		// As the init process of a container gogol would inherit every
		// orphaned process and never reap it, and the kernel ignores signals
		// it has no handler for, so a second Ctrl-C would not end it.
		fmt.Fprintln(os.Stderr, "gogol: warning: running as process 1; orphaned processes of tasks will not be reaped. "+
			"Run it under an init process (docker run --init, tini).")
	}
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}
