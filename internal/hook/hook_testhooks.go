//go:build testhooks

// Package hook names points of a command at which a test build can stop,
// kill or delay it. This file is compiled only with the testhooks build
// tag: the tests of crashes between two processes build gogol with it.
package hook

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Env holds the hooks of a test build: "point=action" pairs separated by
// ";". Actions: "kill" (the process kills itself), "kill-parent" (its
// parent, then itself), "wait:PATH" (block until PATH exists) and
// "sh:COMMAND" (run COMMAND with sh and wait for it).
const Env = "GOGOL_TEST_HOOK"

// On reports whether the hooks set the switch name, as "name=on": a test
// build uses it to act as an older version did.
func On(name string) bool {
	for _, h := range strings.Split(os.Getenv(Env), ";") {
		if h == name+"=on" {
			return true
		}
	}
	return false
}

// EnvMember is the environment variable a group sets to the member a
// command runs for (group.EnvMember; group imports hook's callers, so the
// name is repeated here).
const EnvMember = "GOGOL_GROUP_MEMBER"

// AtMember runs the action set for point followed by ":" and the group
// member the command runs for ("" outside a group), if any.
func AtMember(point string) { At(point + ":" + os.Getenv(EnvMember)) }

// At runs the action set for the point, if any.
func At(point string) {
	for _, h := range strings.Split(os.Getenv(Env), ";") {
		name, action, ok := strings.Cut(h, "=")
		if !ok || name != point {
			continue
		}
		switch {
		case action == "kill":
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		case action == "kill-parent":
			_ = syscall.Kill(os.Getppid(), syscall.SIGKILL)
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		case strings.HasPrefix(action, "wait:"):
			for {
				if _, err := os.Stat(strings.TrimPrefix(action, "wait:")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		case strings.HasPrefix(action, "sh:"):
			cmd := exec.Command("sh", "-c", strings.TrimPrefix(action, "sh:"))
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, Env+"=") && !strings.HasPrefix(kv, "GOGOL_GROUP_") {
					cmd.Env = append(cmd.Env, kv)
				}
			}
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			_ = cmd.Run()
		}
	}
}
