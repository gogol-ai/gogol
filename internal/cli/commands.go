//go:build unix

package cli

import (
	"context"
	"fmt"
)

// cmdEntry is one command of gogol, or one subcommand of a command group.
type cmdEntry struct {
	// name is the word that selects it (after "gogol", or after the
	// group's name); aliases are its other spellings.
	name    string
	aliases []string
	run     func(e *env, ctx context.Context, args []string) int
	// sub are the subcommands of a command group, which its handler looks
	// the next word up in.
	sub []cmdEntry
	// forwardsSignals: the command waits for a child command and passes
	// SIGINT, SIGTERM and SIGHUP on to it (ForwardsSignals).
	forwardsSignals bool
}

// commands are gogol's top-level commands, in the order the usage text
// first names them. A new command is its handler's file and a row here;
// the dispatcher names no command.
var commands = []cmdEntry{
	{name: "validate", run: withoutContext((*env).validate)},
	{name: "doctor", run: (*env).doctor},
	{name: "graph", run: withoutContext((*env).graphCmd)},
	{name: "runners", run: withoutContext((*env).runners)},
	{name: "run", run: (*env).run},
	{name: "cassette", run: (*env).cassetteCmd, sub: cassetteCommands},
	{name: "status", run: (*env).status},
	{name: "list", run: (*env).list},
	{name: "logs", run: (*env).logs},
	{name: "serve", run: (*env).serveCmd},
	{name: "resume", run: (*env).resume},
	{name: "land", run: (*env).land},
	{name: "push", run: (*env).push},
	{name: "worktree", run: (*env).worktreeCmd},
	{name: "journal", run: (*env).journalCmd},
	{name: "report", run: (*env).reportCmd},
	{name: "telemetry", run: (*env).telemetryCmd},
	{name: "verify", run: (*env).verifyCmd},
	{name: "prune", run: (*env).pruneCmd},
	{name: "plan", run: (*env).planCmd},
	{name: "providers", run: withoutContext((*env).providers)},
	{name: "group", run: (*env).groupCmd, sub: groupCommands},
	{name: "help", aliases: []string{"--help", "-h", "-help"}, run: (*env).help},
	{name: "version", aliases: []string{"--version", "-version"}, run: (*env).version},
}

// withoutContext adapts the handler of a command that starts nothing a
// context could cancel.
func withoutContext(run func(*env, []string) int) func(*env, context.Context, []string) int {
	return func(e *env, _ context.Context, args []string) int { return run(e, args) }
}

// findCommand returns the command of cmds that word names, by its name or
// an alias.
func findCommand(cmds []cmdEntry, word string) (cmdEntry, bool) {
	for _, c := range cmds {
		if c.name == word {
			return c, true
		}
		for _, a := range c.aliases {
			if a == word {
				return c, true
			}
		}
	}
	return cmdEntry{}, false
}

// ForwardsSignals reports whether the command given by args passes
// SIGINT, SIGTERM and SIGHUP on to a child command it waits for, and so
// must keep handling them after the first.
func ForwardsSignals(args []string) bool {
	return forwardsSignals(commands, args)
}

// forwardsSignals follows args through cmds and their subcommands to the
// command they name, and reports what its row says.
func forwardsSignals(cmds []cmdEntry, args []string) bool {
	for _, word := range args {
		c, ok := findCommand(cmds, word)
		if !ok {
			return false
		}
		if c.forwardsSignals {
			return true
		}
		cmds = c.sub
	}
	return false
}

func (e *env) help(context.Context, []string) int {
	fmt.Fprint(e.stdout, usageText)
	return ExitOK
}

func (e *env) version(context.Context, []string) int {
	fmt.Fprintln(e.stdout, "gogol", Version)
	return ExitOK
}
