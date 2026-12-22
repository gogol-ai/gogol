//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// chainReader reads a run's journal as stored.
type chainReader interface {
	ChainEntries(ctx context.Context, runID string) ([]journal.Entry, error)
}

// journalLine is the journal head line: the number of events, how many
// predate chaining, and the head ("" when no event is chained).
func journalLine(label string, total, old int, head string) string {
	if head == "" || old >= total {
		return fmt.Sprintf("%s %s, not chained (recorded before journal chaining)", label, count(total, "event"))
	}
	before := ""
	if old > 0 {
		before = fmt.Sprintf(" (%d before chaining)", old)
	}
	return fmt.Sprintf("%s %s%s, head %s", label, count(total, "event"), before, head)
}

// beforeJournalCheck is a test seam: called before run, resume and land
// recompute the chain for their head line.
var beforeJournalCheck func(runID string)

// printJournalHead recomputes the run's chain and prints its head line, the
// line the operator saves. A broken chain is reported on stderr instead, so
// that no head is saved over it; neither changes the exit code.
func (e *env) printJournalHead(ctx context.Context, s chainReader, runID string) {
	if beforeJournalCheck != nil {
		beforeJournalCheck(runID)
	}
	es, err := s.ChainEntries(context.WithoutCancel(ctx), runID)
	if err != nil {
		fmt.Fprintf(e.stderr, "gogol: warning: cannot read the journal of run %s: %v\n", runID, err)
		return
	}
	r := journal.Verify(es)
	if r.Break != nil {
		fmt.Fprintf(e.stderr, "gogol: journal of run %s is broken at %s; check with gogol journal %s\n", runID, r.Break, runID)
		return
	}
	fmt.Fprintln(e.stdout, journalLine("Journal:", r.Total, r.Old, r.Head))
}

// journalCmd checks a run's journal chain: 0 ok, 1 broken or the
// saved head not found, 2 cannot check. It never writes the journal.
func (e *env) journalCmd(ctx context.Context, args []string) int {
	c := e.newCommand("journal", false)
	expect := c.fs.String("expect-head", "", "a head saved earlier (64 hex digits): must be an event of the verified chain")
	const usage = "journal <run-id> [--expect-head HASH]"
	pos, code, ok := e.args(c, args, 1, usage)
	if !ok {
		return code
	}
	saved := strings.ToLower(*expect)
	if *expect != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			fmt.Fprintf(e.stderr, "gogol: --expect-head needs the full 64-digit hash as printed by run, resume, land or journal\nusage: gogol %s\n", usage)
			return ExitUsage
		}
	}
	cannot := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		return ExitUsage
	}
	s, _, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return cannot("%v", err)
	}
	defer s.Close()
	id := pos[0]
	if _, err := s.GetRun(ctx, id); errors.Is(err, runmodel.ErrNotFound) {
		return cannot("run %q is not recorded", id)
	} else if err != nil {
		return cannot("%v", err)
	}
	es, err := s.ChainEntries(ctx, id)
	if err != nil {
		return cannot("read the journal of run %s: %v", id, err)
	}
	r := journal.Verify(es)
	switch {
	case r.Break != nil:
		fmt.Fprintf(e.stdout, "broken at %s\n", r.Break)
		return ExitFailure
	case r.Unchained():
		msg := fmt.Sprintf("journal of run %s cannot be checked: none of its %s is chained (recorded before journal chaining)", id, count(r.Total, "event"))
		if saved != "" {
			fmt.Fprintf(e.stdout, "%s\nsaved head not found in the journal\n", msg)
			return ExitFailure
		}
		return cannot("%s", msg)
	}
	line := fmt.Sprintf("ok: %s, head %s", count(r.Total, "event"), r.Head)
	if r.Old > 0 {
		line += fmt.Sprintf(" (%d before chaining, sealed at seq %d)", r.Old, r.SealSeq)
	}
	fmt.Fprintln(e.stdout, line)
	if saved == "" {
		fmt.Fprintln(e.stdout, "This checks that the journal is consistent; compare the head with one you saved (--expect-head) to detect a rewrite or truncation.")
		return ExitOK
	}
	pos2, found := r.Find(saved)
	switch {
	case !found:
		fmt.Fprintln(e.stdout, "saved head not found in the journal: the journal was rewritten or truncated after you saved it")
		return ExitFailure
	case pos2 == r.Total:
		fmt.Fprintln(e.stdout, "saved head matches")
	default:
		after := r.Total - pos2
		verb := "were"
		if after == 1 {
			verb = "was"
		}
		fmt.Fprintf(e.stdout, "saved head is event %d of %d; %s %s appended after it\n", pos2, r.Total, count(after, "event"), verb)
	}
	return ExitOK
}
