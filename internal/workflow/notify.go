package workflow

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Notification limits: a notification is a short call to a local program
// (osascript, notify-send, a webhook with curl), not work of the run.
const (
	DefaultNotifyTimeout = 30 * time.Second
	MaxNotifyTimeout     = 10 * time.Minute
)

// Subjects of a notification: a task or the whole run.
const (
	NotifyTask = "task"
	NotifyRun  = "run"
)

// NotifyStates are the states a notification may be asked for, in the
// order they are listed; NotifyDefault are those notified when the
// workflow sets no "on".
var (
	NotifyStates  = []string{"needs_human", "failed", "succeeded", "interrupted", "cancelled"}
	NotifyDefault = []string{"needs_human", "failed", "succeeded", "interrupted"}
)

// Notify is the command gogol runs when a task or the run reaches one of
// the listed states (execution.notify). It decides nothing: whatever the
// command does, the run goes on as without it.
type Notify struct {
	Command string `json:"command"`
	// On lists what is notified, each entry a state ("failed": a task or
	// the run) or a state of one subject ("run.succeeded",
	// "task.needs_human"). Parsing fills in NotifyDefault when the file
	// sets none, so the snapshot holds the list that applies.
	On      []string      `json:"on"`
	Timeout time.Duration `json:"timeout"`
}

// Wants reports whether a change of subject (NotifyTask or NotifyRun) to
// state is notified.
func (n *Notify) Wants(subject, state string) bool {
	if n == nil {
		return false
	}
	return slices.Contains(n.On, state) || slices.Contains(n.On, subject+"."+state)
}

// notifyEntryProblem checks one entry of execution.notify.on; "" when valid.
func notifyEntryProblem(e string) string {
	state := e
	if s, rest, ok := strings.Cut(e, "."); ok {
		if s != NotifyTask && s != NotifyRun {
			return fmt.Sprintf("execution.notify.on: %q: the prefix must be task. or run.", e)
		}
		state = rest
	}
	if !slices.Contains(NotifyStates, state) {
		return fmt.Sprintf("execution.notify.on: unknown state %q (allowed: %s, optionally prefixed with task. or run.)",
			e, strings.Join(NotifyStates, ", "))
	}
	return ""
}

// Problems checks a parsed or stored notify setting.
func (n *Notify) Problems() []string {
	if n == nil {
		return nil
	}
	var p []string
	if strings.TrimSpace(n.Command) == "" {
		p = append(p, "execution.notify requires a non-empty command")
	}
	if len(n.On) == 0 {
		p = append(p, "execution.notify.on must list at least one state")
	}
	seen := map[string]bool{}
	for _, e := range n.On {
		if msg := notifyEntryProblem(e); msg != "" {
			p = append(p, msg)
			continue
		}
		if seen[e] {
			p = append(p, fmt.Sprintf("execution.notify.on: %q is listed more than once", e))
		}
		seen[e] = true
	}
	if n.Timeout <= 0 || n.Timeout > MaxNotifyTimeout {
		p = append(p, fmt.Sprintf("execution.notify.timeout must be positive and at most %s, got %s", MaxNotifyTimeout, n.Timeout))
	}
	return p
}
