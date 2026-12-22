//go:build unix

// Package prune removes the guard copies of finished runs that can never
// use them again: only runs/<run>/guard/<task>.<n>/files, under
// the run's lock, recorded first in a chained run.pruned event.
package prune

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Store is what pruning reads and writes of the state database.
type Store interface {
	ListRuns(ctx context.Context) ([]runmodel.RunRecord, error)
	GetRun(ctx context.Context, id string) (runmodel.RunRecord, error)
	Events(ctx context.Context, runID string) ([]runmodel.EventRecord, error)
	LastEvent(ctx context.Context, runID, typ string) (runmodel.EventRecord, bool, error)
	AppendRunEvent(ctx context.Context, runID, typ string, detail map[string]any, at time.Time) error
}

// Actions of a run in the report (D1).
const (
	ActionWouldPrune = "would prune"
	ActionPruned     = "pruned"
	ActionFinished   = "finished"
	ActionSkip       = "skip"
	ActionNone       = "none"
)

// ErrUsage marks a selection that is a usage error (exit 2).
var ErrUsage = errors.New("usage")

// ErrUnknownRun is returned by Select for a run id the state does not hold.
var ErrUnknownRun = errors.New("unknown run")

// Options select the runs to prune.
type Options struct {
	RunID         string
	OlderThan     time.Duration // 0: no age limit
	IncludeFailed bool
}

// Check reports a combination of options that is a usage error (D1, D3).
func (o Options) Check() error {
	switch {
	case o.RunID != "" && o.OlderThan > 0:
		return fmt.Errorf("%w: a run id and --older-than cannot be combined (the id already selects the run)", ErrUsage)
	case o.IncludeFailed && o.RunID == "" && o.OlderThan == 0:
		return fmt.Errorf("%w: --include-failed needs a run id or --older-than, so that a sweep never prunes a run that failed a moment ago", ErrUsage)
	}
	return nil
}

// ParseAge reads the DUR of --older-than: a Go duration ("36h") or a whole
// number of days with "d" ("14d"); zero, negative or anything else is an
// error.
func ParseAge(s string) (time.Duration, error) {
	var d time.Duration
	if n, ok := strings.CutSuffix(s, "d"); ok && n != "" && strings.Trim(n, "0123456789") == "" {
		days, err := strconv.Atoi(n)
		if err != nil || days > 1<<20 {
			return 0, fmt.Errorf("%w: --older-than %q: too many days", ErrUsage, s)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("%w: --older-than %q is not a duration (use e.g. 14d or 36h)", ErrUsage, s)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("%w: --older-than %q must be positive", ErrUsage, s)
	}
	return d, nil
}

// Select picks the runs o names out of runs (as ListRuns returns them):
// the one run of o.RunID, else every run, or with o.OlderThan every run
// that finished at least that long before now. tooRecent counts the runs
// that finished, but less than o.OlderThan ago.
func Select(runs []runmodel.RunRecord, o Options, now time.Time) (selected []runmodel.RunRecord, tooRecent int, err error) {
	if o.RunID != "" {
		for _, r := range runs {
			if r.ID == o.RunID {
				return []runmodel.RunRecord{r}, 0, nil
			}
		}
		return nil, 0, fmt.Errorf("%w %s", ErrUnknownRun, o.RunID)
	}
	for _, r := range runs {
		if o.OlderThan > 0 {
			if r.FinishedAt == nil {
				continue
			}
			if now.Sub(*r.FinishedAt) < o.OlderThan {
				tooRecent++
				continue
			}
		}
		selected = append(selected, r)
	}
	return selected, tooRecent, nil
}

// Ineligible is why a run of the status may not be pruned, "" when it may
// (D3). owned: another process holds the run's lock.
func Ineligible(status runmodel.RunStatus, includeFailed, owned bool) string {
	if owned {
		return "owned by another gogol process"
	}
	switch status {
	case runmodel.RunSucceeded:
		return ""
	case runmodel.RunFailed:
		if includeFailed {
			return ""
		}
		return "failed: can still be retried with gogol resume --retry; give --include-failed (with a run id or --older-than) to prune it, after which it cannot be resumed"
	case runmodel.RunNeedsHuman:
		return "needs_human: waits for a decision (gogol resume); a later review or rollback needs its copies"
	case runmodel.RunInterrupted:
		return "interrupted: can still be resumed (gogol resume); a later review or rollback needs its copies"
	case runmodel.RunCancelled:
		return "cancelled: can still be resumed (gogol resume); a later review or rollback needs its copies"
	case runmodel.RunRunning:
		return "running (no orchestrator): resume or decide it first"
	}
	return fmt.Sprintf("%s: not a status prune knows", status)
}

// Candidate is one copies directory of a guard snapshot.
type Candidate struct {
	// Rel is the directory as the event lists it, relative to the run
	// directory: always guard/<task>.<n>/files.
	Rel string
	// Path is the directory to remove: files, or files.pruning left by an
	// interrupted prune (Leftover).
	Path     string
	Leftover bool
	Files    int
	Bytes    int64
}

// Scan lists and measures the copies directories of a run (D5): entries
// guard/<task>.<n> where the run directory, guard, the entry and its files
// (or files.pruning) are each a real directory by Lstat. Anything that is
// a link is left alone and named in notes. exists is false when the run
// directory does not exist.
func Scan(runDir string) (cands []Candidate, notes []string, exists bool, err error) {
	fi, err := os.Lstat(runDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if !fi.IsDir() {
		return nil, []string{"the run directory is not a directory (a symbolic link?): left alone"}, true, nil
	}
	guardDir := filepath.Join(runDir, "guard")
	fi, err = os.Lstat(guardDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, true, nil
	}
	if err != nil {
		return nil, nil, true, err
	}
	if !fi.IsDir() {
		return nil, []string{"guard is not a directory (a symbolic link?): left alone"}, true, nil
	}
	ents, err := os.ReadDir(guardDir)
	if err != nil {
		return nil, nil, true, err
	}
	for _, e := range ents {
		name := e.Name()
		if !snapshotName(name) {
			continue
		}
		entry := filepath.Join(guardDir, name)
		fi, err := os.Lstat(entry)
		if err != nil {
			return nil, nil, true, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			notes = append(notes, "guard/"+name+" is a symbolic link: left alone")
			continue
		}
		if !fi.IsDir() {
			continue
		}
		for _, sub := range []string{"files", "files.pruning"} {
			p := filepath.Join(entry, sub)
			fi, err := os.Lstat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, nil, true, err
			}
			if !fi.IsDir() {
				notes = append(notes, "guard/"+name+"/"+sub+" is not a directory (a symbolic link?): left alone")
				continue
			}
			files, bytes, err := Measure(p)
			if err != nil {
				return nil, nil, true, err
			}
			cands = append(cands, Candidate{Rel: "guard/" + name + "/files", Path: p, Leftover: sub == "files.pruning", Files: files, Bytes: bytes})
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].Path < cands[j].Path })
	return cands, notes, true, nil
}

// snapshotName reports whether name is <task>.<n> with n a positive
// integer.
func snapshotName(name string) bool {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return false
	}
	n := name[i+1:]
	if strings.Trim(n, "0123456789") != "" || n[0] == '0' {
		return false
	}
	return true
}

// Measure walks dir without following links: the number of regular files
// and the sum of their sizes (apparent sizes, D10).
func Measure(dir string) (files int, bytes int64, err error) {
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes, err
}

// Result is what happened, or would happen, to one run.
type Result struct {
	RunID  string
	Status string // as shown
	Action string
	Files  int
	Bytes  int64 // freed, or that would be freed
	Dirs   int
	Detail string
	// Event: a run.pruned event was appended.
	Event bool
	// Failed lists the directories that could not be removed (exit 1).
	Failed []string
}

// Frees reports whether the result frees (or would free) space.
func (r Result) Frees() bool {
	return r.Action == ActionWouldPrune || r.Action == ActionPruned || r.Action == ActionFinished
}

// Runner prunes runs of one state directory.
type Runner struct {
	Store         Store
	StateDir      string
	IncludeFailed bool
	Apply         bool
	Version       string
	Now           func() time.Time
}

func (p *Runner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// prunedEvents reads the run's run.pruned events in order.
func prunedEvents(ctx context.Context, s Store, runID string) ([]runmodel.Pruned, error) {
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return nil, err
	}
	var out []runmodel.Pruned
	for _, ev := range evs {
		if ev.Type != runmodel.EventPruned {
			continue
		}
		p, err := runmodel.ParsePruned(ev)
		if err != nil {
			return nil, fmt.Errorf("run %s: unreadable run.pruned event %d: %w", runID, ev.Seq, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func fmtTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

// Run examines one run, and with Apply prunes it (D4–D7). rec is the run as
// listed; with Apply its status is read again under the lock. An error is
// one that stops the run's examination (a database error); a directory
// that cannot be removed is in Result.Failed instead.
func (p *Runner) Run(ctx context.Context, rec runmodel.RunRecord) (Result, error) {
	res := Result{RunID: rec.ID, Status: string(rec.Status)}
	runDir := rundir.Dir(p.StateDir, rec.ID)
	if fi, err := os.Lstat(runDir); errors.Is(err, fs.ErrNotExist) {
		// The lock is not taken: it would create the directory.
		res.Action, res.Detail = ActionNone, "no run directory"
		return res, nil
	} else if err != nil {
		return res, err
	} else if !fi.IsDir() {
		res.Action, res.Detail = ActionSkip, "the run directory is not a directory (a symbolic link?): left alone"
		return res, nil
	}
	status := rec.Status
	if p.Apply {
		release, err := rundir.Lock(p.StateDir, rec.ID)
		if errors.Is(err, rundir.ErrOwned) {
			res.Action, res.Detail = ActionSkip, Ineligible(status, p.IncludeFailed, true)
			return res, nil
		}
		if err != nil {
			return res, err
		}
		defer release()
		// A resume that just finished may have changed the status.
		cur, err := p.Store.GetRun(ctx, rec.ID)
		if err != nil {
			return res, err
		}
		status = cur.Status
		res.Status = string(status)
		if why := Ineligible(status, p.IncludeFailed, false); why != "" {
			res.Action, res.Detail = ActionSkip, why
			return res, nil
		}
	} else {
		owned := rundir.IsOwned(p.StateDir, rec.ID)
		if status == runmodel.RunRunning && !owned {
			res.Status = "running (no orchestrator)"
		}
		if why := Ineligible(status, p.IncludeFailed, owned); why != "" {
			res.Action, res.Detail = ActionSkip, why
			return res, nil
		}
	}

	cands, notes, _, err := Scan(runDir)
	if err != nil {
		return res, err
	}
	earlier, err := prunedEvents(ctx, p.Store, rec.ID)
	if err != nil {
		return res, err
	}
	listed := map[string]bool{}
	for _, e := range earlier {
		for _, d := range e.Dirs {
			listed[d] = true
		}
	}
	removing := map[string]bool{}
	for _, c := range cands {
		removing[c.Rel] = true
	}
	links, err := DiffLinks(runDir, removing)
	if err != nil {
		return res, err
	}
	var details []string
	if len(cands) == 0 {
		res.Action = ActionNone
		if len(earlier) > 0 {
			details = append(details, "already pruned "+fmtTime(earlier[len(earlier)-1].At)+"; nothing left")
		} else {
			details = append(details, "nothing to prune (no guard copies)")
		}
		details = append(details, p.removeLinks(links)...)
		res.Detail = strings.Join(append(details, notes...), "; ")
		return res, nil
	}

	ev := runmodel.Pruned{Status: string(status), IncludeFailed: p.IncludeFailed, Version: p.Version, Links: len(links)}
	seen := map[string]bool{}
	for _, c := range cands {
		res.Files += c.Files
		res.Bytes += c.Bytes
		if !seen[c.Rel] {
			seen[c.Rel] = true
			res.Dirs++
		}
		if !listed[c.Rel] {
			if !slices.Contains(ev.Dirs, c.Rel) {
				ev.Dirs = append(ev.Dirs, c.Rel)
			}
			ev.Files += c.Files
			ev.Bytes += c.Bytes
		}
	}
	unfinished := len(earlier) > 0 && len(ev.Dirs) < res.Dirs
	if !p.Apply {
		res.Action = ActionWouldPrune
		if unfinished {
			details = append(details, "finishes the prune of "+fmtTime(earlier[len(earlier)-1].At))
		}
		if status == runmodel.RunFailed {
			details = append(details, "failed: cannot be resumed after pruning")
		}
		details = append(details, p.removeLinks(links)...)
		res.Detail = strings.Join(append(details, notes...), "; ")
		return res, nil
	}

	// Recorded first, removed second (D7).
	if len(ev.Dirs) > 0 {
		if err := p.Store.AppendRunEvent(context.WithoutCancel(ctx), rec.ID, runmodel.EventPruned, ev.Detail(), p.now()); err != nil {
			return res, fmt.Errorf("record the prune of run %s: %w (nothing was removed)", rec.ID, err)
		}
		res.Event = true
		res.Action = ActionPruned
	} else {
		res.Action = ActionFinished
		details = append(details, "finished the prune of "+fmtTime(earlier[len(earlier)-1].At))
	}
	if res.Event && unfinished {
		details = append(details, "also finished the prune of "+fmtTime(earlier[len(earlier)-1].At))
	}
	for _, c := range cands {
		if err := remove(c); err != nil {
			res.Failed = append(res.Failed, fmt.Sprintf("%s: %v", c.Rel, err))
		}
	}
	if len(res.Failed) > 0 {
		details = append(details, "could not remove "+strings.Join(res.Failed, "; ")+" (run gogol prune "+rec.ID+" --apply again)")
	}
	// Only links whose target is now gone: a copies directory that could
	// not be removed keeps its links.
	if links, err = DiffLinks(runDir, nil); err != nil {
		res.Failed = append(res.Failed, fmt.Sprintf("diff links: %v", err))
	} else {
		details = append(details, p.removeLinks(links)...)
	}
	if status == runmodel.RunFailed {
		details = append(details, "failed: can no longer be resumed")
	}
	res.Detail = strings.Join(append(details, notes...), "; ")
	return res, nil
}

// DiffLinks lists the diff links that point to a guard copies directory
// that is gone, or is in removing (by Rel, guard/<task>.<n>/files): the
// links a and b that guard.WriteDiff makes directly in
// review/<task>.<n>/ and rollback/<task>.<n>/, where review or rollback
// and the entry are each a real directory by Lstat. A link is listed only
// when its target, resolved against its directory and cleaned, is
// <runDir>/guard/<task>.<n>/files; any other link is left alone.
func DiffLinks(runDir string, removing map[string]bool) ([]string, error) {
	var out []string
	for _, top := range []string{"review", "rollback"} {
		topDir := filepath.Join(runDir, top)
		fi, err := os.Lstat(topDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			continue
		}
		ents, err := os.ReadDir(topDir)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !snapshotName(e.Name()) || e.Type()&fs.ModeSymlink != 0 || !e.IsDir() {
				continue
			}
			dir := filepath.Join(topDir, e.Name())
			for _, side := range []string{"a", "b"} {
				link := filepath.Join(dir, side)
				fi, err := os.Lstat(link)
				if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
					continue
				}
				target, err := os.Readlink(link)
				if err != nil {
					continue
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(dir, target)
				}
				rel, err := filepath.Rel(runDir, filepath.Clean(target))
				if err != nil {
					continue
				}
				parts := strings.Split(filepath.ToSlash(rel), "/")
				if len(parts) != 3 || parts[0] != "guard" || !snapshotName(parts[1]) || parts[2] != "files" {
					continue
				}
				gone := removing[filepath.ToSlash(rel)]
				if !gone {
					_, err := os.Lstat(target)
					gone = errors.Is(err, fs.ErrNotExist)
				}
				if gone {
					out = append(out, link)
				}
			}
		}
	}
	return out, nil
}

// removeLinks removes the listed diff links with Apply, and says how many
// were or would be removed.
func (p *Runner) removeLinks(links []string) []string {
	if len(links) == 0 {
		return nil
	}
	if !p.Apply {
		return []string{fmt.Sprintf("would remove %s to removed copies", count(len(links), "dangling diff link"))}
	}
	var failed []string
	for _, l := range links {
		if err := os.Remove(l); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, err.Error())
		}
	}
	msg := []string{fmt.Sprintf("removed %s", count(len(links)-len(failed), "dangling diff link"))}
	if len(failed) > 0 {
		msg = append(msg, "could not remove "+strings.Join(failed, "; "))
	}
	return msg
}

// count is n and noun, plural unless n is 1.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// remove takes a copies directory out of every reader's path by renaming
// files to files.pruning in the same directory, then removes it; a
// files.pruning left by an interrupted prune is removed directly (D7).
// os.RemoveAll does not follow links inside the tree.
func remove(c Candidate) error {
	path := c.Path
	if !c.Leftover {
		pruning := filepath.Join(filepath.Dir(c.Path), "files.pruning")
		if _, err := os.Lstat(pruning); err == nil {
			// Both exist: the leftover is its own candidate; clear it first
			// so that the rename can take its name.
			if err := os.RemoveAll(pruning); err != nil {
				return err
			}
		}
		if err := os.Rename(c.Path, pruning); err != nil {
			return err
		}
		path = pruning
	}
	return os.RemoveAll(path)
}

// Summary is what the run.pruned events of a run say, for status (D9).
type Summary struct {
	Bytes int64
	Dirs  int // directories listed
	Last  time.Time
	// Remaining is the number of listed directories whose files or
	// files.pruning still exists (an incomplete prune).
	Remaining int
}

// Summarize sums the run.pruned events of a run's journal and checks with
// one Lstat per listed directory whether any remains; ok is false when the
// run was never pruned.
func Summarize(stateDir, runID string, evs []runmodel.EventRecord) (s Summary, ok bool) {
	runDir := rundir.Dir(stateDir, runID)
	seen := map[string]bool{}
	for _, ev := range evs {
		if ev.Type != runmodel.EventPruned {
			continue
		}
		p, err := runmodel.ParsePruned(ev)
		if err != nil {
			continue
		}
		ok = true
		s.Bytes += p.Bytes
		s.Last = p.At
		for _, d := range p.Dirs {
			if seen[d] || !filepath.IsLocal(d) {
				continue
			}
			seen[d] = true
			s.Dirs++
			full := filepath.Join(runDir, filepath.FromSlash(d))
			_, err1 := os.Lstat(full)
			_, err2 := os.Lstat(full + ".pruning")
			if err1 == nil || err2 == nil {
				s.Remaining++
			}
		}
	}
	return s, ok
}
