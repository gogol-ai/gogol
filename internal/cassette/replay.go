package cassette

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/executor/agent"
	"github.com/gogol-ai/gogol/internal/procrun"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Replayer serves the agent attempts and reviews of a replayed run from a
// cassette. It is safe for concurrent use.
type Replayer struct {
	c          *Cassette
	ph         *Placeholders
	stateDir   string
	allowDrift bool
	// links tells whether a path's parent is a real directory.
	links Links

	// injectedFrom maps a task to its lowest injected attempt.
	injectedFrom map[string]int

	mu       sync.Mutex
	used     map[Key]bool
	drifts   []string
	expected []string
	failed   []string
}

var _ agent.Replayer = (*Replayer)(nil)

// NewReplayer serves c in a run whose values are v (its worktree root,
// state directory, repository, home and run id): recorded streams get v's
// paths, and prompts are normalized with them before they are hashed.
// links tells it where a delta's file can be written (Links).
func NewReplayer(c *Cassette, v Values, stateDir string, allowDrift bool, links Links) (*Replayer, error) {
	if links == nil {
		return nil, errors.New("cassette replay: no link resolver given")
	}
	ph, err := NewPlaceholders(v)
	if err != nil {
		return nil, err
	}
	from := map[string]int{}
	for _, in := range c.Manifest.Injections {
		if n, ok := from[in.Task]; !ok || in.Attempt < n {
			from[in.Task] = in.Attempt
		}
	}
	return &Replayer{c: c, ph: ph, stateDir: stateDir, allowDrift: allowDrift, links: links, used: map[Key]bool{}, injectedFrom: from}, nil
}

// Used reports whether the replay asked for the recording k.
func (r *Replayer) Used(k Key) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.used[k]
}

// Drifts lists the prompt drifts accepted, one line each.
func (r *Replayer) Drifts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.drifts...)
}

// ExpectedDrifts lists the prompt drifts served because an injected fault
// came before the attempt in its task, one line each.
func (r *Replayer) ExpectedDrifts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.expected...)
}

// afterInjection reports whether attempt k comes after an injected fault of
// its task: its earlier-attempts block cannot be the recorded one.
func (r *Replayer) afterInjection(k Key) bool {
	n, ok := r.injectedFrom[k.Task]
	return ok && (k.Attempt > n || k.Review && k.Attempt == n)
}

// Replay implements agent.Replayer.
func (r *Replayer) Replay(ctx context.Context, req executor.Request, prompt string, cmd procrun.Command) agent.Replayed {
	start := time.Now()
	out := agent.Replayed{Cassette: r.c.ID}
	fail := func(format string, a ...any) agent.Replayed {
		now := time.Now()
		out.Result = executor.Result{Outcome: executor.OutcomeInfraError, Error: "replay: " + fmt.Sprintf(format, a...),
			StartedAt: start, FinishedAt: now}
		r.mu.Lock()
		r.failed = append(r.failed, out.Result.Error)
		r.mu.Unlock()
		return out
	}
	k := Key{Task: req.TaskID, Attempt: req.Attempt, Review: req.Agent.Review != ""}
	ref, rec, msg := r.recording(k)
	if msg != "" {
		return fail("%s", msg)
	}
	out.RecordedEnd = rec.EndedAt
	if it := max(req.Iteration, 1); it != rec.Iteration {
		return fail("task %s attempt %d is iteration %d in this run and %d in the cassette", req.TaskID, req.Attempt, it, rec.Iteration)
	}
	drift, msg := r.checkPrompt(k, ref, rec, prompt)
	if msg != "" {
		return fail("%s", msg)
	}
	if !k.Review {
		if msg := r.applyDelta(req, ref); msg != "" {
			return fail("%s", msg)
		}
	}
	stdout, msg := r.writeLogs(req, k, ref)
	if msg != "" {
		return fail("%s", msg)
	}
	if cmd.StdoutSink != nil {
		_, _ = cmd.StdoutSink.Write(stdout)
	}
	res, msg := r.endResult(k, rec.End)
	if msg != "" {
		return fail("%s", msg)
	}
	res.StartedAt, res.Agent.PromptDrift = start, drift
	// What the recorded run's meter said, whatever the end: its notes, and
	// the excess the check before a start counts.
	if e := rec.End.LiveMeter; e != nil {
		res.Agent.LiveMeter = e.Meter()
	}
	res.FinishedAt = time.Now()
	out.Result = res
	return out
}

// recording is the replayable recording of k, which it marks used; msg
// says why there is none.
func (r *Replayer) recording(k Key) (ref RecordingRef, rec *Recording, msg string) {
	ref, ok := r.c.Ref(k)
	if !ok {
		return ref, nil, fmt.Sprintf("the cassette has no recording for %s; %s", k, r.records(k))
	}
	r.mu.Lock()
	r.used[k] = true
	r.mu.Unlock()
	if !ref.Replayable {
		return ref, nil, fmt.Sprintf("%s is not replayable: %s", k, ref.Reason)
	}
	rec, err := r.c.Recording(ref)
	if err != nil {
		return ref, nil, fmt.Sprintf("%s: %v", k, err)
	}
	if !rec.Replayable || rec.End == nil {
		return ref, nil, fmt.Sprintf("%s is not replayable: %s", k, rec.Reason)
	}
	return ref, rec, ""
}

// checkPrompt compares the prompt as sent with the recorded one (D8),
// normalized as at export. A fault gogol made has no recorded prompt,
// which is never compared. A drift is accepted, and noted,
// when drifts are allowed or an injected fault explains it; msg says why
// it is not.
func (r *Replayer) checkPrompt(k Key, ref RecordingRef, rec *Recording, prompt string) (drift *executor.PromptDrift, msg string) {
	norm := r.ph.NormalizePrompt(prompt)
	actual := PromptSHA256(norm)
	if (rec.Injected != "" && rec.PromptSHA256 == "") || actual == rec.PromptSHA256 {
		return nil, ""
	}
	recorded, _ := r.c.Read(path.Join(ref.Dir, promptName))
	line := firstDifference(string(recorded), norm)
	expected := r.afterInjection(k)
	if !r.allowDrift && !expected {
		return nil, fmt.Sprintf("cassette stale: %s: prompt sha256 %s in the cassette, %s in this run; first difference at line %d",
			k, short(rec.PromptSHA256), short(actual), line)
	}
	drift = &executor.PromptDrift{Recorded: rec.PromptSHA256, Actual: actual, Expected: expected}
	note := fmt.Sprintf("%s: prompt sha256 %s recorded, %s replayed (first difference at line %d)",
		k, short(rec.PromptSHA256), short(actual), line)
	r.mu.Lock()
	if expected {
		r.expected = append(r.expected, note)
	} else {
		r.drifts = append(r.drifts, note)
	}
	r.mu.Unlock()
	return drift, ""
}

// writeLogs writes the recorded stdout and stderr, their placeholders
// restored, where the attempt's logs go, and returns the stdout.
func (r *Replayer) writeLogs(req executor.Request, k Key, ref RecordingRef) (stdout []byte, msg string) {
	stdout, err := r.c.Read(path.Join(ref.Dir, stdoutName))
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", k, err)
	}
	stderr, err := r.c.Read(path.Join(ref.Dir, stderrName))
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", k, err)
	}
	stdout, stderr = r.ph.Restore(stdout), r.ph.Restore(stderr)
	if err := os.WriteFile(req.StdoutPath, stdout, 0o600); err != nil {
		return nil, fmt.Sprintf("%s: write the stdout log: %v", k, err)
	}
	if err := os.WriteFile(req.StderrPath, stderr, 0o600); err != nil {
		return nil, fmt.Sprintf("%s: write the stderr log: %v", k, err)
	}
	return stdout, ""
}

// endResult is the process-level result of the recorded end e; msg says
// why the end cannot be replayed.
func (r *Replayer) endResult(k Key, e *End) (res executor.Result, msg string) {
	switch e.Kind {
	case EndExit:
		if e.ExitCode == nil {
			return res, fmt.Sprintf("%s: the recorded end is an exit without an exit code", k)
		}
		code := *e.ExitCode
		res.ExitCode = &code
		if code == 0 {
			res.Outcome = executor.OutcomeSucceeded
		} else {
			res.Outcome, res.Error = executor.OutcomeFailed, fmt.Sprintf("exit status %d", code)
		}
	case EndTimeout:
		res.Outcome = executor.OutcomeTimeout
	case EndStalled:
		res.Outcome, res.ErrorClass = executor.OutcomeTimeout, executor.ClassStalled
		res.StallTimeout = time.Duration(e.StallTimeout * float64(time.Second))
		res.Silence = time.Duration(e.Silence * float64(time.Second))
		res.Error = fmt.Sprintf("no output for %s; stopped as stalled (stall_timeout %s)", res.Silence.Round(time.Second), res.StallTimeout)
	case EndStartFailure:
		res.Outcome, res.Error = executor.OutcomeInfraError, string(r.ph.Restore([]byte(e.Message)))
	case EndForbiddenTool:
		// Stopped by gogol for what its output showed. The agent executor
		// reads the replayed stream and decides again; this is what the
		// process level gave.
		res.Outcome, res.ErrorClass, res.Error = executor.OutcomeFailed, executor.ClassFatal, string(r.ph.Restore([]byte(e.Message)))
	case EndSpendStop:
		// The recorded stop, as it was decided in the recorded run: a
		// replay is never metered (its stream arrives at once, so its
		// timing says nothing).
		if e.SpendStop == nil {
			return res, fmt.Sprintf("%s: the recorded end is a spend stop without its stop", k)
		}
		stop := e.SpendStop.Stop()
		res.Outcome, res.ErrorClass, res.Agent.SpendStop, res.Error = executor.OutcomeFailed, executor.ClassBudget, &stop, stop.Text()
	default:
		return res, fmt.Sprintf("%s: unknown end %q in the cassette", k, e.Kind)
	}
	return res, ""
}

// records describes which attempts of k's task the cassette records.
func (r *Replayer) records(k Key) string {
	var ns []int
	for _, ref := range r.c.Manifest.Recordings {
		if ref.Task == k.Task && ref.Review == k.Review {
			ns = append(ns, ref.Attempt)
		}
	}
	sort.Ints(ns)
	var which string
	switch {
	case len(ns) == 0:
		if k.Review {
			return "it records no review of " + k.Task
		}
		return "it records no attempt of " + k.Task
	case len(ns) == 1:
		which = fmt.Sprintf("attempt %d", ns[0])
	case ns[len(ns)-1]-ns[0] == len(ns)-1:
		which = fmt.Sprintf("attempts %d–%d", ns[0], ns[len(ns)-1])
	default:
		parts := make([]string, len(ns))
		for i, n := range ns {
			parts[i] = fmt.Sprint(n)
		}
		which = "attempts " + strings.Join(parts, ", ")
	}
	if k.Review {
		return fmt.Sprintf("it records the reviews of %s of %s", which, k.Task)
	}
	return fmt.Sprintf("it records %s of %s", which, k.Task)
}

// applyDelta checks every path of the attempt's delta against its recorded
// before entry and then applies the after entries in req.WorkDir (D7). It
// returns "" or why nothing was written.
func (r *Replayer) applyDelta(req executor.Request, ref RecordingRef) string {
	k := ref.key()
	raw, err := r.c.Read(path.Join(ref.Dir, deltaName))
	if err != nil {
		return fmt.Sprintf("%s: %v", k, err)
	}
	var entries []DeltaEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Sprintf("%s: %s: %v", k, deltaName, err)
	}
	stateRel := ""
	if rel, err := filepath.Rel(req.WorkDir, r.stateDir); err == nil && filepath.IsLocal(rel) {
		stateRel = filepath.ToSlash(rel)
	}
	var diverged []string
	blobs := map[string][]byte{}
	// The delta is one plan: a path the delta itself removes does not
	// block another path of it (a file that becomes a directory and back).
	removed := map[string]bool{}
	for _, d := range entries {
		if d.After == nil {
			removed[d.Path] = true
		}
	}
	for _, d := range entries {
		p := d.Path
		switch {
		case !localPath(p):
			return fmt.Sprintf("task %s attempt %d: the recorded path %q is not a clean relative path; nothing of the delta was written", k.Task, k.Attempt, p)
		case p == ".git" || strings.HasPrefix(p, ".git/"):
			return fmt.Sprintf("task %s attempt %d: the recorded path %s is inside .git; nothing of the delta was written", k.Task, k.Attempt, p)
		case stateRel != "" && (p == stateRel || strings.HasPrefix(p, stateRel+"/")):
			return fmt.Sprintf("task %s attempt %d: the recorded path %s is inside the state directory; nothing of the delta was written", k.Task, k.Attempt, p)
		}
		cur, bad, err := entryInPlan(r.links, req.WorkDir, p, removed)
		if err != nil {
			return fmt.Sprintf("task %s attempt %d: %s: %v; nothing of the delta was written", k.Task, k.Attempt, p, err)
		}
		if bad != "" {
			return fmt.Sprintf("task %s attempt %d: the recorded path %s passes through %s, which is a symbolic link or a file in this tree; nothing of the delta was written", k.Task, k.Attempt, p, bad)
		}
		if !sameEntry(cur, d.Before) {
			diverged = append(diverged, p)
		}
		if a := d.After; a != nil && a.Link == "" {
			b, err := r.c.Read(path.Join(blobsDir, a.Hash))
			if err != nil {
				return fmt.Sprintf("%s: the content of %s: %v", k, p, err)
			}
			blobs[p] = b
		}
	}
	if len(diverged) > 0 {
		more := ""
		if len(diverged) > 10 {
			more = fmt.Sprintf(" and %d more", len(diverged)-10)
			diverged = diverged[:10]
		}
		return fmt.Sprintf("the tree before task %s attempt %d differs from the recording: %s%s", k.Task, k.Attempt, strings.Join(diverged, ", "), more)
	}
	// Removals first, so that a file can become a directory and back; a
	// directory the removals leave empty goes with them.
	for _, d := range entries {
		if d.After == nil {
			if err := os.Remove(filepath.Join(req.WorkDir, filepath.FromSlash(d.Path))); err != nil && !os.IsNotExist(err) {
				return fmt.Sprintf("task %s attempt %d: remove %s: %v", k.Task, k.Attempt, d.Path, err)
			}
			pruneEmptyParents(req.WorkDir, d.Path)
		}
	}
	for _, d := range entries {
		if d.After == nil {
			continue
		}
		if err := writeEntry(r.links, req.WorkDir, d.Path, *d.After, blobs[d.Path]); err != nil {
			return fmt.Sprintf("task %s attempt %d: write %s: %v", k.Task, k.Attempt, d.Path, err)
		}
	}
	return ""
}

// writeEntry puts entry e at workDir/p: a symbolic link with its target
// (never followed), or a regular file with content b and e's mode, through
// a temporary file and a rename. A parent that is not a real directory is
// refused.
func writeEntry(links Links, workDir, p string, e snapshot.Entry, b []byte) error {
	full := filepath.Join(workDir, filepath.FromSlash(p))
	if bad, err := links.LinkedParent(workDir, p); err != nil || bad != "" {
		return fmt.Errorf("%s is not a directory (a symbolic link or a file)", bad)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if bad, err := links.LinkedParent(workDir, p); err != nil || bad != "" {
		return fmt.Errorf("parent of %s changed while writing", p)
	}
	if e.Link != "" {
		// A directory of its own gives the link a name that cannot be an
		// existing file of the tree.
		tmpDir, err := os.MkdirTemp(filepath.Dir(full), ".gogol-replay-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		tmp := filepath.Join(tmpDir, "link")
		if err := os.Symlink(e.Link, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, full)
	}
	if sha256Hex(b) != e.Hash {
		return fmt.Errorf("content does not have sha256 %s", short(e.Hash))
	}
	f, err := os.CreateTemp(filepath.Dir(full), ".gogol-replay-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(os.FileMode(e.Mode)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, full)
}

// entryInPlan is entryOf for a path of a delta whose removals are planned
// (removed): a parent that is a file or link the delta removes, or a
// directory whose every file the delta removes, is not in the way.
func entryInPlan(links Links, workDir, p string, removed map[string]bool) (*snapshot.Entry, string, error) {
	if bad, err := links.LinkedParent(workDir, p); err == nil && bad != "" && removed[bad] {
		return nil, "", nil
	}
	full := filepath.Join(workDir, filepath.FromSlash(p))
	if fi, err := os.Lstat(full); err == nil && fi.IsDir() {
		clear := true
		_ = filepath.WalkDir(full, func(fp string, d os.DirEntry, err error) error {
			if err != nil {
				clear = false
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(workDir, fp)
			if err != nil || !removed[filepath.ToSlash(rel)] {
				clear = false
				return filepath.SkipAll
			}
			return nil
		})
		if clear {
			return nil, "", nil
		}
	}
	return entryOf(links, workDir, p)
}

// pruneEmptyParents removes the directories above the removed path p, from
// the innermost out, while they are empty; it stops at workDir.
func pruneEmptyParents(workDir, p string) {
	dir := filepath.Dir(filepath.Join(workDir, filepath.FromSlash(p)))
	for dir != workDir && strings.HasPrefix(dir, workDir+string(filepath.Separator)) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
