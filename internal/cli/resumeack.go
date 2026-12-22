//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/serve"
)

// resumeAck writes the acknowledgement of `resume --ack-file`: accepted once
// every decision was applied, refused only while none
// was, and nothing in every other case.
type resumeAck struct {
	path string
	// applied: an operator decision's transaction committed.
	applied bool
	written bool
	// reason is the refusal's code, when known before the end.
	reason string
	// said is what resume wrote to stderr, the refusal's message.
	said limitedBuffer
	// seq and head are the run's journal head when resume ended.
	seq  int64
	head string
}

// accept writes the acceptance; called by the engine once every decision
// was applied.
func (a *resumeAck) accept(seq int64, head string) error {
	if a.path == "" || a.written {
		return nil
	}
	a.written = true
	return serve.WriteAck(a.path, serve.Ack{Decision: serve.AckAccepted, JournalSeq: seq, JournalHead: head})
}

// onDecided is the engine's OnDecided: nil without --ack-file, so that a
// resume asked for no acknowledgement does not look for its event.
func (a *resumeAck) onDecided(stderr io.Writer) func(int64, string, error) {
	if a.path == "" {
		return nil
	}
	return func(seq int64, head string, err error) {
		if err != nil {
			// Taken, but not nameable: no acknowledgement, so whoever waits
			// for one reads the outcome as unknown and looks at the run.
			fmt.Fprintf(stderr, "gogol: warning: --ack-file: the decisions were applied, but their journal event cannot be named (%v): no acknowledgement was written\n", err)
			return
		}
		if err := a.accept(seq, head); err != nil {
			fmt.Fprintf(stderr, "gogol: warning: --ack-file: %v\n", err)
		}
	}
}

// classify takes the refusal's code from the engine's error.
func (a *resumeAck) classify(err error) {
	switch {
	case err == nil:
	case errors.Is(err, rundir.ErrOwned):
		a.reason = serve.RefusalRunOwned
	case errors.Is(err, engine.ErrStaleHead):
		a.reason = serve.RefusalStaleState
	case errors.Is(err, engine.ErrRunPruned):
		a.reason = serve.RefusalPruned
	case errors.Is(err, runmodel.ErrNotFound):
		a.reason = serve.RefusalNotFound
	case errors.Is(err, engine.ErrBadDecision):
		a.reason = serve.RefusalBadDecision
	case a.reason == serve.RefusalNotFound:
	default:
		a.reason = serve.RefusalError
	}
}

// readHead notes the run's journal head as this resume leaves it.
func (a *resumeAck) readHead(ctx context.Context, s runReader, runID string) {
	if a.path == "" || a.written || a.applied {
		return
	}
	a.seq, a.head, _ = s.JournalHead(ctx, runID)
}

// finish writes the refusal of a resume that ended with code before any
// decision was applied. stderr gets a failure to write it.
func (a *resumeAck) finish(code int, stderr io.Writer) {
	if a.path == "" || a.written || a.applied || code == ExitOK {
		return
	}
	reason := a.reason
	if reason == "" {
		reason = serve.RefusalError
		if code == ExitUsage {
			reason = serve.RefusalBadDecision
		}
	}
	a.written = true
	err := serve.WriteAck(a.path, serve.Ack{Decision: serve.AckRefused, Reason: reason,
		Message: refusalMessage(a.said.String()), JournalSeq: a.seq, JournalHead: a.head})
	if err != nil {
		fmt.Fprintf(stderr, "gogol: warning: --ack-file: %v\n", err)
	}
}

// refusalMessage is what resume said, without notes and usage lines.
func refusalMessage(said string) string {
	var lines []string
	for _, l := range strings.Split(said, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "", strings.HasPrefix(l, "usage:"), strings.HasPrefix(l, "gogol: note:"):
			continue
		}
		lines = append(lines, strings.TrimPrefix(l, "gogol: "))
	}
	return strings.Join(lines, "\n")
}

// limitedBuffer keeps the first 16 KiB written to it.
type limitedBuffer struct{ b bytes.Buffer }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := 16<<10 - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.b.String() }
