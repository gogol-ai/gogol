//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/gogol-ai/gogol/internal/prune"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

const pruneUsage = "prune [<run-id>] [--older-than DUR] [--include-failed] [--apply]"

// pruneCmd removes the guard copies of finished runs that cannot run again: a
// dry run unless --apply. 0 the report or removal finished
// (also with skipped runs), 1 a removal failed, 2 usage, an unknown run, or
// a named run that is not eligible or is owned by another process.
func (e *env) pruneCmd(ctx context.Context, args []string) int {
	c := e.newCommand("prune", false)
	older := c.fs.String("older-than", "", "only runs that finished at least DUR ago (a Go duration or whole days, e.g. 14d)")
	includeFailed := c.fs.Bool("include-failed", false, "also prune failed runs, which then cannot be resumed (needs a run id or --older-than)")
	apply := c.fs.Bool("apply", false, "remove the copies (without it, only report)")
	pos, err := parse(c.fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	usage := func(format string, a ...any) int {
		if format != "" {
			fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		}
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", pruneUsage)
		return ExitUsage
	}
	if err != nil {
		return ExitUsage
	}
	if len(pos) > 1 {
		return usage("")
	}
	o := prune.Options{IncludeFailed: *includeFailed}
	if len(pos) == 1 {
		o.RunID = pos[0]
	}
	if *older != "" {
		if o.OlderThan, err = prune.ParseAge(*older); err != nil {
			return usage("%s", trimUsage(err))
		}
	}
	if err := o.Check(); err != nil {
		return usage("%s", trimUsage(err))
	}

	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if errors.Is(err, errNoState) {
		if o.RunID != "" {
			fmt.Fprintf(e.stderr, "gogol: run %s is unknown (%v)\n", o.RunID, err)
			return ExitUsage
		}
		fmt.Fprintf(e.stdout, "no runs (%v)\n", err)
		return ExitOK
	}
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	runs, err := s.ListRuns(ctx)
	if err != nil {
		return e.fail("%v", err)
	}
	selected, tooRecent, err := prune.Select(runs, o, time.Now())
	if errors.Is(err, prune.ErrUnknownRun) {
		fmt.Fprintf(e.stderr, "gogol: run %s is unknown\n", o.RunID)
		return ExitUsage
	}
	if err != nil {
		return e.fail("%v", err)
	}

	p := &prune.Runner{Store: s, StateDir: stateDir, IncludeFailed: o.IncludeFailed, Apply: *apply, Version: Version}
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tSTATUS\tACTION\tSIZE\tDETAIL")
	var freed int64
	n, events, failed, skipped := 0, 0, false, false
	var errs []error
	for _, r := range selected {
		res, err := p.Run(ctx, r)
		if err != nil {
			errs = append(errs, err)
			fmt.Fprintf(tw, "%s\t%s\t%s\t-\terror: %v\n", r.ID, r.Status, prune.ActionSkip, err)
			continue
		}
		size := "-"
		if res.Frees() {
			size = fmtBytes(res.Bytes)
			freed += res.Bytes
			n++
		}
		detail := res.Detail
		if detail == "" {
			detail = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", res.RunID, res.Status, res.Action, size, detail)
		if res.Event {
			events++
		}
		if len(res.Failed) > 0 {
			failed = true
		}
		if res.Action == prune.ActionSkip {
			skipped = true
		}
	}
	tw.Flush()
	for _, err := range errs {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
	}
	if *apply {
		fmt.Fprintf(e.stdout, "Freed %s in %s\n", fmtBytes(freed), count(n, "run"))
	} else {
		fmt.Fprintf(e.stdout, "Would free %s in %s; nothing was deleted (run again with --apply to delete)\n", fmtBytes(freed), count(n, "run"))
	}
	if o.OlderThan > 0 && tooRecent > 0 {
		fmt.Fprintf(e.stdout, "%s that finished less than %s ago %s not selected\n", count(tooRecent, "run"), *older, map[bool]string{true: "was", false: "were"}[tooRecent == 1])
	}
	if events > 0 {
		if o.RunID != "" {
			e.printJournalHead(ctx, s, o.RunID)
		} else {
			fmt.Fprintln(e.stdout, "each pruned run's journal gained one run.pruned event (gogol status <run> shows its head)")
		}
	}
	switch {
	case failed || len(errs) > 0:
		return ExitFailure
	case o.RunID != "" && skipped:
		return ExitUsage
	}
	return ExitOK
}

// trimUsage drops the "usage: " prefix of a prune.ErrUsage error.
func trimUsage(err error) string {
	msg := err.Error()
	if prefix := prune.ErrUsage.Error() + ": "; len(msg) > len(prefix) && msg[:len(prefix)] == prefix {
		return msg[len(prefix):]
	}
	return msg
}

// fmtBytes abbreviates a byte count like fmtTokens: exact
// below 1000, then one decimal with KB, MB or GB in powers of 1000.
func fmtBytes(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d B", n)
	case n < 999_950:
		return fmt.Sprintf("%.1f KB", float64(n)/1e3)
	case n < 999_950_000:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}

// dirCount is "1 directory" or "N directories".
func dirCount(n int) string {
	if n == 1 {
		return "1 directory"
	}
	return fmt.Sprintf("%d directories", n)
}

// prunedLine describes a run's prunes for status; "" when it
// was never pruned.
func prunedLine(stateDir string, run runmodel.RunRecord, evs []runmodel.EventRecord) string {
	sum, ok := prune.Summarize(stateDir, run.ID, evs)
	if !ok {
		return ""
	}
	line := fmt.Sprintf("Pruned:   guard copies removed %s, %s freed (%s)", fmtTime(sum.Last), fmtBytes(sum.Bytes), dirCount(sum.Dirs))
	if sum.Remaining > 0 {
		line += fmt.Sprintf("; incomplete: %d of %d directories remain (run gogol prune %s --apply again)", sum.Remaining, sum.Dirs, run.ID)
	}
	return line
}
