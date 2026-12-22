//go:build unix

package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/runner"
)

// runners lists every runner name it can find, each with what resolving it
// gives: where it comes from, what it shadows, whether its program is
// installed and what it supports, or the error. A name that does not
// resolve, and a runner directory that cannot be listed, make the command
// exit 1.
func (e *env) runners(args []string) int {
	c := e.newCommand("runners", false)
	wf := c.fs.String("workflow", "", "workflow file whose runners/ directory to include")
	if _, code, ok := e.args(c, args, 0, "runners [--workflow FILE]"); !ok {
		return code
	}
	if *wf != "" {
		// A mistyped path would otherwise list the runners without the
		// project's runners/ directory and still report success.
		if st, err := os.Stat(*wf); err != nil || st.IsDir() {
			if err == nil {
				err = errors.New("is a directory")
			}
			fmt.Fprintf(e.stderr, "gogol: --workflow %s: %v\n", *wf, err)
			return ExitUsage
		}
	}
	reg := runner.ForWorkflow(*wf)
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "RUNNER\tSOURCE\tPROGRAM\tCAPABILITIES\tREAD_ONLY\tLIVE_USAGE\tRECORDED\tLOCATION")
	broken := 0
	list, unlisted := reg.ListLevels()
	for _, l := range list {
		if l.Err != nil {
			broken++
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t-\t-\t%s: ERROR: %s%s\n", l.Name, l.Source, l.Location, listedError(l.Location, l.Err), shadowNote(l.Shadows))
			continue
		}
		program := l.Spec.Program()
		if _, err := procrun.LookPath(program, "", nil); err != nil {
			program += " (not installed)"
		}
		var caps []string
		for _, cp := range runner.Capabilities {
			if l.Spec.Supports(cp) {
				caps = append(caps, cp)
			}
		}
		capList := strings.Join(caps, ",")
		if capList == "" {
			capList = "-"
		}
		// What a reviewer may use, e.g. "modes=plan;tools=Read".
		readOnly := "-"
		if ro := l.Spec.ReadOnly; ro != nil {
			var parts []string
			if len(ro.PermissionModes) > 0 {
				parts = append(parts, "modes="+strings.Join(ro.PermissionModes, ","))
			}
			if len(ro.Tools) > 0 {
				parts = append(parts, "tools="+strings.Join(ro.Tools, ","))
			}
			readOnly = strings.Join(parts, ";")
		}
		// Whether the live spend stop can meter it (output.live_usage).
		live := "-"
		if l.Spec.Output.LiveUsage != nil {
			live = "yes"
		}
		// The program version a built-in's mapping was recorded with.
		recorded := runner.RecordedVersion(l.Source, l.Name)
		if recorded == "" {
			recorded = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.Name, l.Source, program, capList, readOnly, live, recorded, l.Location+shadowNote(l.Shadows))
	}
	tw.Flush()
	for _, u := range unlisted {
		fmt.Fprintf(e.stderr, "gogol: the %s runner directory %s could not be listed (%v); runners defined only there are not shown\n", u.Source, u.Dir, u.Err)
	}
	if broken > 0 {
		fmt.Fprintf(e.stderr, "gogol: %d runner(s) cannot be used\n", broken)
	}
	if broken > 0 || len(unlisted) > 0 {
		return ExitFailure
	}
	return ExitOK
}

// listedError is the error of a listed definition without the location it
// starts with, which the listing prints in a column of its own.
func listedError(location string, err error) string {
	return strings.TrimPrefix(err.Error(), location+": ")
}

// shadowNote names the lower definitions a listed one hides.
func shadowNote(shadows []string) string {
	if len(shadows) == 0 {
		return ""
	}
	return " (shadows " + strings.Join(shadows, ", ") + ")"
}
