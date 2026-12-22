//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/engine/push"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/worktree"
)

const pushUsage = "push <run-id> --remote NAME [--branch NAME] [--workflow FILE] [--expect-head HASH] [--no-sandbox] [--body FILE] [--open-pr [--base BRANCH] [--draft] [--forge NAME]]"

// push publishes a verified run's branch to a remote and, with
// --open-pr, opens a pull request for it: 0 pushed and recorded
// or already recorded, 2 a usage error or a refusal before anything was
// sent, 1 a failed transfer, record, summary or pull request.
func (e *env) push(ctx context.Context, args []string) int {
	c := e.newCommand("push", false)
	remote := c.fs.String("remote", "", "the name of a remote configured in this repository (required); a URL is not accepted")
	branch := c.fs.String("branch", "", "the branch to create at the remote (default: the run's branch, gogol/<run-id>)")
	wf := c.fs.String("workflow", "", "the trusted workflow file of the verification (default: the run's workflow file in its base commit)")
	expect := c.fs.String("expect-head", "", "a journal head saved earlier (64 hex digits): push only if the run's verified journal holds it")
	noSB := c.fs.Bool("no-sandbox", false, "run the verification's checks unconfined with your privileges; recorded, not an override")
	body := c.fs.String("body", "", "write a Markdown summary of the run's evidence to FILE once the push is recorded, for a pull request's description")
	openPR := c.fs.Bool("open-pr", false, "open a pull request from the pushed branch, with the summary as its description, and record it (GitHub through gh)")
	base := c.fs.String("base", "", "with --open-pr: the pull request's base branch (default: the repository's default branch)")
	draft := c.fs.Bool("draft", false, "with --open-pr: open the pull request as a draft")
	forgeName := c.fs.String("forge", "", "with --open-pr: the hosting service (default: chosen by the push URL's host; github)")
	pos, code, ok := e.args(c, args, 1, pushUsage)
	if !ok {
		return code
	}
	usageErr := func(msg string) int {
		fmt.Fprintf(e.stderr, "gogol: %s\nusage: gogol %s\n", msg, pushUsage)
		return ExitUsage
	}
	if *remote == "" {
		return usageErr("--remote is required: name a remote configured in this repository (git remote -v lists them)")
	}
	if !*openPR {
		for _, f := range []struct {
			name string
			set  bool
		}{{"--base", *base != ""}, {"--draft", *draft}, {"--forge", *forgeName != ""}} {
			if f.set {
				return usageErr(f.name + " needs --open-pr")
			}
		}
	}
	saved := strings.ToLower(*expect)
	if *expect != "" {
		if _, ok := journal.ParseHex(saved); !ok {
			return usageErr("--expect-head needs the full 64-digit hash as printed by run, resume, land, push, journal or verify")
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		return e.fail("%v", err)
	}
	bodyPath := ""
	if *body != "" {
		bodyPath = *body
		if !filepath.IsAbs(bodyPath) {
			bodyPath = filepath.Join(wd, bodyPath)
		}
		if fi, err := os.Lstat(bodyPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return usageErr(fmt.Sprintf("--body %s is a symbolic link; name a regular file", *body))
		} else if err == nil && !fi.Mode().IsRegular() {
			return usageErr(fmt.Sprintf("--body %s is not a regular file", *body))
		}
	}
	s, stateDir, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return e.fail("%v", err)
	}
	defer s.Close()
	id := pos[0]
	req := push.Request{RunID: id, CheckoutDir: wd, Remote: *remote, Branch: *branch, Workflow: *wf, ExpectHead: saved, NoSandbox: *noSB,
		Verifier: pushVerifier{d: verifyDeps(s, stateDir)},
		Announce: func(d worktree.Destination, branch, commit string) {
			fmt.Fprintf(e.stdout, "Pushing run %s to %s (%s) as branch %s at %s\n", id, *remote, d.Display, branch, short12(commit))
		}}
	if *openPR {
		req.PR = &push.PRRequest{Forge: *forgeName, Base: *base, Draft: *draft,
			Body: func(ctx context.Context, p runmodel.Pushed) ([]byte, error) {
				b, err := pushSummaryText(ctx, sqliteReader{s}, id, p)
				return []byte(b), err
			}}
	}
	res, err := e.engines.newEngine(s, stateDir, false).Push(ctx, req)
	var refusal *push.Refusal
	var prFail *push.PRFailure
	switch {
	case errors.As(err, &refusal):
		fmt.Fprintf(e.stderr, "gogol: push %s refused: %s\n", id, refusal.Msg)
		if res.Verdict != nil && res.Verdict.EventHash != "" {
			e.printJournalHead(ctx, s, id)
		}
		return ExitUsage
	case errors.As(err, &prFail):
		// The push is recorded; only the pull request is not.
	case err != nil:
		return e.fail("push %s: %v", id, err)
	}

	// The record, as the journal holds it now.
	p, v, err := recordedPush(ctx, sqliteReader{s}, id, res.Destination.ID, res.Branch)
	if err != nil {
		return e.fail("push %s: pushed to %s %s at %s and recorded, but the record cannot be read: %v", id, res.Remote, res.Branch, short12(res.Commit), err)
	}
	if res.AlreadyPushed {
		fmt.Fprintf(e.stdout, "Run %s already pushed to %s %s at %s on %s; nothing was sent or checked\n",
			id, p.Remote, p.Branch, short12(p.Commit), fmtTime(p.At))
	} else {
		fmt.Fprintln(e.stdout, pushedText(p, true))
	}
	if v != nil {
		fmt.Fprintln(e.stdout, verifiedText(*v))
	}
	e.printJournalHead(ctx, s, id)
	if bodyPath != "" {
		if err := writePushSummary(ctx, sqliteReader{s}, id, p, bodyPath); err != nil {
			if prFail != nil {
				// Both, so that a pull request left unrecorded is not hidden.
				return e.fail("pushed to %s %s at %s and recorded; no pull request was recorded: %v; and the summary could not be written: %v; run the same command again",
					p.Remote, p.Branch, short12(p.Commit), prFail.Err, err)
			}
			return e.fail("pushed to %s %s at %s and recorded; only the summary could not be written: %v; run the same command again",
				p.Remote, p.Branch, short12(p.Commit), err)
		}
		fmt.Fprintf(e.stdout, "Summary:  %s\n", *body)
	}
	switch {
	case prFail != nil:
		return e.fail("pushed to %s %s at %s and recorded; no pull request was recorded: %v; run the same command again",
			p.Remote, p.Branch, short12(p.Commit), prFail.Err)
	case res.PR != nil:
		how := "opened"
		switch {
		case res.PRRecorded:
			how = "already recorded"
		case res.PR.Outcome == push.PROutcomeAlreadyOpen:
			how = "found open"
		}
		fmt.Fprintf(e.stdout, "%s, %s\n", prText(*res.PR), how)
	default:
		fmt.Fprintf(e.stdout, "Open the pull request from %s, or run the same command with --open-pr\n", p.Branch)
	}
	return ExitOK
}

// prText describes a recorded pull request: the "PR:" line of push and
// status.
func prText(pr runmodel.PullRequest) string {
	draft := ""
	if pr.Draft {
		draft = ", draft"
	}
	return fmt.Sprintf("PR:       #%d %s (%s into %s%s)", pr.Number, pr.URL, pr.Branch, pr.Base, draft)
}

// prLines are the "PR:" lines of status: one per (destination, branch),
// from the last event of each.
func prLines(ctx context.Context, s interface {
	Events(context.Context, string) ([]runmodel.EventRecord, error)
}, runID string) []string {
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return nil
	}
	var out []string
	for _, pr := range runmodel.PullRequests(evs) {
		out = append(out, prText(pr)+", "+fmtTime(pr.At))
	}
	return out
}

// recordedPush is the last recorded push of branch to the destination and
// the run.verified event it names, nil if that event cannot be read.
func recordedPush(ctx context.Context, s runReader, runID, destID, branch string) (runmodel.Pushed, *runmodel.Verified, error) {
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return runmodel.Pushed{}, nil, err
	}
	for _, p := range runmodel.Pushes(evs) {
		if p.DestinationID == destID && p.Branch == branch {
			return p, verifiedOf(evs, p), nil
		}
	}
	return runmodel.Pushed{}, nil, errors.New("no run.pushed event")
}

// verifiedOf is the run.verified event a push names, nil if
// the journal holds none with its hash.
func verifiedOf(evs []runmodel.EventRecord, p runmodel.Pushed) *runmodel.Verified {
	for _, ev := range evs {
		if ev.Type == runmodel.EventVerified && ev.Hash != "" && ev.Hash == p.Verified.Event {
			if v, err := runmodel.ParseVerified(ev); err == nil {
				return &v
			}
		}
	}
	return nil
}

// pushedText describes a recorded push: the "Pushed:" line of push (long)
// and of status.
func pushedText(p runmodel.Pushed, long bool) string {
	var how []string
	if p.LandCommit != "" {
		how = append(how, "land commit "+short12(p.LandCommit))
	}
	if p.Outcome == push.OutcomeAlreadyRemote {
		how = append(how, "already on the remote")
	}
	extra := ""
	if len(how) > 0 {
		extra = " (" + strings.Join(how, ", ") + ")"
	}
	if long {
		return fmt.Sprintf("Pushed:   to %s %s at %s%s", p.Remote, p.Branch, short12(p.Commit), extra)
	}
	return fmt.Sprintf("Pushed:   to %s %s at %s%s, %s", p.Remote, p.Branch, short12(p.Commit), extra, fmtTime(p.At))
}

// pushedLines are the "Pushed:" lines of status: one per
// (destination, branch), from the last event of each.
func pushedLines(ctx context.Context, s interface {
	Events(context.Context, string) ([]runmodel.EventRecord, error)
}, runID string) []string {
	evs, err := s.Events(ctx, runID)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range runmodel.Pushes(evs) {
		out = append(out, pushedText(p, false))
	}
	return out
}

// writePushSummary writes the evidence summary of a recorded push to path
// through a temporary file and a rename.
func writePushSummary(ctx context.Context, s runReader, runID string, p runmodel.Pushed, path string) error {
	text, err := pushSummaryText(ctx, s, runID, p)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// pushSummaryText is the evidence summary of a recorded push, from the
// records: the --body file and the pull request's description.
func pushSummaryText(ctx context.Context, s runReader, runID string, p runmodel.Pushed) (string, error) {
	var r *runReport
	err := s.InSnapshot(ctx, func(v runReader) error {
		var err error
		r, err = gatherReport(ctx, v, runID)
		return err
	})
	if err != nil {
		return "", err
	}
	if r.chain.Break != nil {
		return "", fmt.Errorf("the journal of run %s is broken at %s", runID, r.chain.Break)
	}
	if r.chain.Head == "" {
		return "", fmt.Errorf("the journal of run %s is not chained", runID)
	}
	var b strings.Builder
	r.pushSummary(&b, p)
	return b.String(), nil
}

// pushSummary is the evidence summary of a push: recorded facts only, no
// text an agent or the operator wrote, no cost, no absolute path and no
// URL. The same records give the same bytes.
func (r *runReport) pushSummary(w *strings.Builder, p runmodel.Pushed) {
	run := r.run
	fmt.Fprintf(w, "# gogol run %s\n\n", mdCode(run.ID))
	file, sum := "", ""
	for _, ev := range r.events {
		if ev.Type != "run.created" {
			continue
		}
		var c struct {
			File string `json:"workflow_file"`
			Sum  string `json:"workflow_file_sha256"`
		}
		if json.Unmarshal([]byte(ev.Payload), &c) == nil {
			file, sum = c.File, c.Sum
		}
		break
	}
	if file != "" && !filepath.IsAbs(file) {
		fmt.Fprintf(w, "- **Workflow:** %s, sha256 %s\n", mdCode(file), mdCode(sum))
	} else {
		fmt.Fprintf(w, "- **Workflow:** %s, snapshot sha256 %s (no workflow file recorded)\n", mdCode(run.Name), mdCode(run.SHA256))
	}
	if wt := run.Worktree; wt != nil {
		fmt.Fprintf(w, "- **Base commit:** %s\n", mdCode(wt.BaseCommit))
	}
	pushed := mdCode(p.Commit)
	if p.LandCommit != "" {
		pushed += " (a land commit of the run's uncommitted changes)"
	}
	fmt.Fprintf(w, "- **Pushed commit:** %s on branch %s\n", pushed, mdCode(p.Branch))
	if a := p.Anchor; a != nil {
		fmt.Fprintf(w, "- **Final anchor:** task %s, attempt %d, tree sha256 %s\n", mdCode(a.Task), a.Attempt, mdCode(a.Tree))
	} else {
		fmt.Fprintf(w, "- **Final anchor:** none recorded\n")
	}

	decided := map[string]bool{}
	for _, d := range operatorDecisions(r.events) {
		if d.task != "" {
			decided[d.task] = true
		}
	}
	fmt.Fprintf(w, "\n## Tasks\n\n| Task | Executor | State | Attempts | Checks | Reviewed | Decided by operator |\n|---|---|---|---|---|---|---|\n")
	for _, def := range r.wf.Tasks {
		t, ok := r.tasks[def.ID]
		if !ok {
			continue
		}
		reviewed := "no"
		if last := lastFinished(r.atts[def.ID]); last != nil && last.Review != nil && last.Review.Verdict != "" {
			reviewed = "yes"
		}
		dec := "no"
		if decided[def.ID] {
			dec = "yes"
		}
		fmt.Fprintf(w, "| %s | %s | %s | %d | %s | %s | %s |\n", mdCode(def.ID), mdText(string(def.Executor), 40), mdSafe(string(t.State)), t.Attempts,
			r.checksCell(def), reviewed, dec)
	}

	fmt.Fprintf(w, "\n## Verification\n\n")
	v := p.Verified
	sb := nonEmpty(v.Sandbox, "none")
	if v.SandboxDisabled {
		sb = "none (--no-sandbox)"
	}
	fmt.Fprintf(w, "- **Result:** %s (%s)\n", mdSafe(verify.ResultWord(v.Result, false)), mdSafe(verify.CountsText(v.Counts)))
	fmt.Fprintf(w, "- **Sandbox:** %s\n", mdSafe(sb))
	fmt.Fprintf(w, "- **Event:** %s\n", mdCode(v.Event))

	fmt.Fprintf(w, "\n## Journal\n\n- **Head:** %s\n\nCheck it with:\n\n```\ngogol journal %s --expect-head %s\n```\n", mdCode(r.chain.Head), run.ID, r.chain.Head)
	fmt.Fprintf(w, "\n---\nGenerated by gogol %s from the run's records.\n", mdSafe(Version))
}
