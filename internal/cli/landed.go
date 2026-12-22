//go:build unix

package cli

import (
	"context"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// landedOf reads and parses the landing of a succeeded run in a worktree;
// false when it was not landed or the event cannot be read or parsed.
func landedOf(ctx context.Context, s landStore, run runmodel.RunRecord) (runmodel.Landed, bool) {
	if run.Status != runmodel.RunSucceeded || run.Worktree == nil {
		return runmodel.Landed{}, false
	}
	ev, ok, err := s.LastEvent(ctx, run.ID, runmodel.EventLanded)
	if err != nil || !ok {
		return runmodel.Landed{}, false
	}
	l, err := runmodel.ParseLanded(ev)
	if err != nil {
		return runmodel.Landed{}, false
	}
	return l, true
}

// landedLine describes the landing of a succeeded run in a worktree; "" when
// it was not landed.
func landedLine(ctx context.Context, s landStore, run runmodel.RunRecord) string {
	l, ok := landedOf(ctx, s, run)
	if !ok {
		return ""
	}
	how := "fast-forward"
	if l.Mode != runmodel.LandModeFF {
		// A squash or merge landing names its gate.
		how = l.Mode + ", gate "
		switch {
		case l.Gate == nil:
			how += "not recorded"
		case l.Gate.Overridden:
			how += "overridden"
		default:
			how += "verified"
		}
		// How the gate's checks ran, from the record only.
		switch {
		case l.Gate == nil:
		case l.Gate.SandboxDisabled:
			how += ", gate unsandboxed"
		case l.Gate.Sandbox == "none":
			how += ", gate unsandboxed: no sandbox available"
		}
		if l.LandCommit != "" {
			how += ", land commit " + short(l.LandCommit)
		}
		if l.AlreadyContained {
			how += ", already contained"
		}
		return fmt.Sprintf("Landed:   into %s at %s (%s), %s", l.Branch, short(l.Commit), how, fmtTime(l.At))
	}
	switch {
	case l.AlreadyContained:
		how += ", already contained"
	case l.LandCommit != "":
		how += ", land commit " + short(l.LandCommit)
	}
	return fmt.Sprintf("Landed:   into %s at %s (%s), %s", l.Branch, short(l.Commit), how, fmtTime(l.At))
}
