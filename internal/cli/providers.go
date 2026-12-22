//go:build unix

package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/gogol-ai/gogol/internal/plan"
)

// providers lists every specification provider name it can find, each with
// what resolving it gives, exactly as "gogol plan" resolves it: where it
// comes from, its tasks file and unit heading and what it shadows, or the
// error. A name that does not resolve, and a provider directory that cannot
// be listed, make the command exit 1.
func (e *env) providers(args []string) int {
	c := e.newCommand("providers", false)
	if _, code, ok := e.args(c, args, 0, "providers"); !ok {
		return code
	}
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PROVIDER\tSOURCE\tTASKS\tUNIT\tLOCATION")
	broken := 0
	list, unlisted := plan.DefaultProviders().List()
	for _, l := range list {
		if l.Err != nil {
			broken++
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t%s: ERROR: %s%s\n", l.Name, l.Source, l.Location, listedError(l.Location, l.Err), shadowNote(l.Shadows))
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", l.Name, l.Source, l.Value.TasksDescription(), l.Value.UnitDescription(), l.Location+shadowNote(l.Shadows))
	}
	tw.Flush()
	for _, u := range unlisted {
		fmt.Fprintf(e.stderr, "gogol: the %s provider directory %s could not be listed (%v); providers defined only there are not shown\n", u.Source, u.Dir, u.Err)
	}
	if broken > 0 {
		fmt.Fprintf(e.stderr, "gogol: %d provider(s) cannot be used\n", broken)
	}
	if broken > 0 || len(unlisted) > 0 {
		return ExitFailure
	}
	return ExitOK
}
