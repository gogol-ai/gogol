//go:build unix

package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/plan"
	"github.com/gogol-ai/gogol/internal/planfs"
	"github.com/gogol-ai/gogol/internal/worktree"
)

const planUsage = "plan <provider> <spec-dir> --out DIR [--profile FILE] [--force] [--allow-provider-exec]"

// planIndependentNote is printed for a plan with units (noun: "group",
// "phase") that do not depend on each other: what that does and does not
// separate.
func planIndependentNote(noun string) string {
	return strings.ToUpper(noun[:1]) + noun[1:] + `s that do not depend on each other run one at a time and share one
working tree: the checks of one see what another left there, and a run
commit can include it.`
}

// planLanesNote is printed for a plan with lanes whose units do not all
// depend on each other.
func planLanesNote(noun string) string {
	return strings.ToUpper(noun[:1]) + noun[1:] + `s that do not depend on each other run in their own worktrees, up to
max_parallel at a time, and are merged into the run's branch as each ends.`
}

// defaultPlanProfile is read when --profile is not given.
const defaultPlanProfile = ".gogol/plan.yaml"

// planCmd writes a workflow and its prompts from a specification.
// It runs no agent and needs no state directory. 0 the plan was written or
// nothing is left to plan, 2 refused before anything was written, 1 writing
// failed (DIR is left as it was). A provider that is a program is run only
// with --allow-provider-exec.
func (e *env) planCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("gogol plan", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	outDir := fs.String("out", "", "directory to write workflow.yaml and prompts/ into")
	profilePath := fs.String("profile", "", "profile file (default "+defaultPlanProfile+")")
	force := fs.Bool("force", false, "replace a plan generated earlier in DIR")
	allowExec := fs.Bool("allow-provider-exec", false, "run the provider when it is a program (a provider file with program)")
	pos, err := parse(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: plan refused, nothing was written: "+format+"\n", a...)
		return ExitUsage
	}
	if err != nil {
		return ExitUsage
	}
	if len(pos) != 2 || *outDir == "" {
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", planUsage)
		return ExitUsage
	}
	providers := plan.DefaultProviders()
	provider, err := providers.Resolve(pos[0])
	if err != nil {
		if strings.HasPrefix(err.Error(), "unknown provider ") {
			return refuse("%v; providers that resolve: %s", err, strings.Join(providerNames(providers), ", "))
		}
		return refuse("%v", err)
	}
	var spec *plan.Spec
	var ran *plan.ProgramRun
	if prog := provider.Value.Program; prog != nil {
		if !*allowExec {
			shadows, _ := providers.Shadows(pos[0], provider.Source)
			shadowed := ""
			if len(shadows) > 0 {
				shadowed = ", shadows " + strings.Join(shadows, ", ") + ","
			}
			return refuse("the provider %s is a program: %s (%s level)%s names the command %s; gogol plan runs a provider program only when asked: give --allow-provider-exec to run it", pos[0], provider.Location, provider.Source, shadowed, prog.CommandText())
		}
		// Nothing is written before the program has exited and its reply
		// has been accepted; what the program itself changes is its own.
		// The directory is resolved once: the program and the plan read
		// the same one, whatever a link on the way to it does meanwhile.
		specDir, err := plan.ResolveSpecDir(pos[1])
		if err != nil {
			return refuse("%v", err)
		}
		ran, err = provider.Value.RunProgram(ctx, provider.Dir, specDir)
		if err == nil {
			spec, err = provider.Value.ReadReply(specDir, ran.Reply)
		}
		if err != nil {
			return refuse("%s: %v", provider.Location, err)
		}
	} else if spec, err = provider.Value.Read(pos[1]); err != nil {
		return refuse("%v", err)
	}
	if provider.Source != plan.SourceBuiltin {
		spec.ProviderSum = provider.Value.Sum()
	}
	path := *profilePath
	if path == "" {
		path = defaultPlanProfile
	}
	profile, err := plan.ReadProfile(path)
	if errors.Is(err, os.ErrNotExist) {
		return refuse("no profile at %s: a profile states the runner, tools, budget and checks of the generated tasks (see docs/planning.md); name one with --profile", path)
	}
	if err != nil {
		return refuse("%v", err)
	}
	out, err := plan.Generate(spec, profile, *outDir)
	if errors.Is(err, plan.ErrNothingLeft) {
		fmt.Fprintf(e.stdout, "Nothing is left to plan: every checkbox in %s is ticked. Nothing was written.\n", strings.Join(spec.TasksPaths(), ", "))
		return ExitOK
	}
	if err != nil {
		return refuse("%v", err)
	}
	if ctx.Err() != nil {
		// Interrupted after the provider gave its answer: nothing is written.
		return refuse("gogol plan was interrupted; %s is as it was", *outDir)
	}
	target, err := planfs.Check(*outDir, out, *force)
	if err != nil {
		return refuse("%s", planRefusal(err))
	}
	if err := target.Write(); err != nil {
		fmt.Fprint(e.stderr, planFailure(*outDir, err))
		return ExitFailure
	}

	if provider.Source != plan.SourceBuiltin {
		// A diagnostic: what cannot be inspected below never fails a plan
		// whose provider resolved.
		shadows, notInspected := providers.Shadows(pos[0], provider.Source)
		fmt.Fprintf(e.stdout, "Provider %s: %s", pos[0], provider.Location)
		if len(shadows) > 0 {
			fmt.Fprintf(e.stdout, " (shadows %s)", strings.Join(shadows, ", "))
		}
		fmt.Fprintln(e.stdout)
		for _, dir := range notInspected {
			fmt.Fprintf(e.stdout, "  %s was not inspected for a provider of that name: it cannot be searched\n", dir)
		}
		if ran != nil {
			fmt.Fprintf(e.stdout, "  ran %s (%s)\n", provider.Value.Program.CommandText(), plan.Printable(ran.Path))
			if ran.Leftovers {
				fmt.Fprintln(e.stdout, "  it left processes running in its process group; they were stopped")
			}
		}
	}
	wf := filepath.Join(*outDir, plan.WorkflowFile)
	fmt.Fprintf(e.stdout, "Wrote %s (%s: %s)\n", wf, count(len(out.Tasks), "task"), strings.Join(out.Tasks, ", "))
	for _, f := range out.Prompts {
		fmt.Fprintf(e.stdout, "Wrote %s\n", filepath.Join(*outDir, filepath.FromSlash(f.Name)))
	}
	if len(out.Skipped) > 0 {
		fmt.Fprintf(e.stdout, "Left out as finished: %s\n", unitList(spec.UnitNoun, out.Skipped))
	}
	fmt.Fprintln(e.stdout, "Order:")
	for _, id := range out.Tasks {
		if deps := out.DependsOn[id]; len(deps) > 0 {
			fmt.Fprintf(e.stdout, "  %s after %s\n", id, strings.Join(deps, ", "))
		} else {
			fmt.Fprintf(e.stdout, "  %s\n", id)
		}
	}
	switch {
	case out.Independent && out.Lanes:
		fmt.Fprintln(e.stdout, planLanesNote(spec.UnitNoun))
	case out.Independent:
		fmt.Fprintln(e.stdout, planIndependentNote(spec.UnitNoun))
	}
	var named []string
	for _, s := range spec.Sources {
		named = append(named, s.Path)
	}
	for _, w := range uncommitted(named) {
		fmt.Fprintf(e.stderr, "gogol: warning: %s: a run in a worktree of its own (--worktree) starts from the last commit and will not see this; commit it first\n", w)
	}
	fmt.Fprintf(e.stdout, "Read the files, then:\n  gogol validate %s\n  gogol run %s\n", wf, wf)
	return ExitOK
}

// providerNames are the providers that can be found and resolve, sorted.
func providerNames(providers *plan.Providers) []string {
	var names []string
	list, _ := providers.List()
	for _, l := range list {
		if l.Err == nil {
			names = append(names, l.Name)
		}
	}
	return names
}

// unitList names the units with these numbers: "phase 1, phase 2".
func unitList(noun string, nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprintf("%s %d", noun, n)
	}
	return strings.Join(parts, ", ")
}

// planRefusal is what the person is told when the output directory may not
// be written: what planfs found there and, where it matters, what --force
// does about it.
func planRefusal(err error) string {
	var r *planfs.Refusal
	if errors.As(err, &r) {
		switch r.Reason {
		case planfs.NotEmpty:
			return r.Error() + "; use --force to replace a plan generated there earlier"
		case planfs.NoEarlierPlan:
			return r.Error() + "; --force replaces only an earlier plan"
		case planfs.NotGenerated:
			return r.Error() + "; --force replaces only a generated plan"
		}
	}
	return err.Error()
}

// planFailure is what the person is told when writing the plan into dir
// failed: that dir is as it was, or where the earlier plan's files are.
func planFailure(dir string, err error) string {
	var we *planfs.WriteError
	if errors.As(err, &we) && we.Kept != "" {
		return fmt.Sprintf("gogol: plan failed and the earlier plan could not be put back: %v\nIts files are kept in %s; move them back into %s by hand.\n", err, we.Kept, dir)
	}
	return fmt.Sprintf("gogol: plan failed, %s is as it was: %v\n", dir, err)
}

// uncommitted reports which of the paths (relative to the current
// directory) git sees as untracked, ignored or modified, each as a phrase
// for a warning. Outside a git work tree, or without git, it reports
// nothing: the warning is a courtesy, not a requirement.
func uncommitted(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	codes, prefix, err := worktree.PathStatus(paths)
	if err != nil {
		return nil
	}
	state := map[string]string{}
	for p, code := range codes {
		word := "has uncommitted changes"
		switch code {
		case "??":
			word = "is not tracked by git"
		case "!!":
			word = "is ignored by git"
		}
		state[p] = word
	}
	var out []string
	for _, p := range paths {
		full := prefix + p
		if w, ok := state[full]; ok {
			out = append(out, p+" "+w)
			continue
		}
		// An ignored directory is listed once, with a trailing slash.
		for dir, w := range state {
			if strings.HasSuffix(dir, "/") && strings.HasPrefix(full, dir) {
				out = append(out, p+" "+w)
				break
			}
		}
	}
	return out
}
