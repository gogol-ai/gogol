//go:build unix

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// attempt is the state of one Execute: the request as the launcher
// adjusted it, the prompt as sent, and what is collected for the result.
type attempt struct {
	e    *Executor
	req  executor.Request
	spec *runner.Spec
	prof *runner.Profile

	prompt  string
	session string // the session continued, "" for a new one

	// stream reads a JSON-lines reply as the program writes it; metered is
	// whether the live spend stop watches it.
	stream  *runner.StreamReader
	metered bool

	res   executor.Result
	notes []string
	arts  []executor.Artifact
}

// infra is the result of an attempt that failed for gogol's own reasons.
func infra(msg string) executor.Result {
	now := time.Now()
	return executor.Result{Outcome: executor.OutcomeInfraError, Error: msg, StartedAt: now, FinishedAt: now}
}

// notStarted is the result of an attempt refused before its start, for a
// reason that holds for the task: failed, fatal, counted against no limit.
func notStarted(why string) *executor.Result {
	now := time.Now()
	return &executor.Result{Outcome: executor.OutcomeFailed, ErrorClass: executor.ClassFatal, NotStarted: true,
		StartedAt: now, FinishedAt: now, Error: "agent executor: " + why}
}

// ended turns what a launcher step returned into the attempt's result, if
// the step ended it.
func ended(stop *executor.Result, err error) (executor.Result, bool) {
	switch {
	case err != nil:
		return infra(fmt.Sprintf("agent executor: %v", err)), true
	case stop != nil:
		return *stop, true
	}
	return executor.Result{}, false
}

// note adds a line to the attempt's notes; an empty one is dropped.
func (a *attempt) note(s string) {
	if s != "" {
		a.notes = append(a.notes, s)
	}
}

// write stores an artifact of the attempt.
func (a *attempt) write(kind, name, body string) error {
	p := filepath.Join(a.req.ArtifactDir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		return fmt.Errorf("write %s artifact: %w", kind, err)
	}
	a.arts = append(a.arts, executor.Artifact{Kind: kind, Path: p})
	return nil
}

// writeNotes stores the notes collected so far, if any.
func (a *attempt) writeNotes() {
	if len(a.notes) > 0 {
		_ = a.write(KindNote, "notes.txt", strings.Join(a.notes, "\n")+"\n")
	}
}

// compose builds the prompt as sent from the task's prompt and picks the
// session it continues, if any.
func (a *attempt) compose(prompt string) {
	req := a.req
	review := req.Agent.Review != ""
	if review {
		// A review starts a new session whatever the iteration, and gets
		// gogol's facts about the work instead of feedback or inputs.
		prompt += runner.FeedbackSeparator + req.Agent.Review
	} else if _, follows := req.Config[runner.ConfigFollowupPrompt]; follows && req.Iteration > 1 {
		// A loop iteration of a task with a follow-up prompt continues the
		// previous iteration's session: the follow-up and gogol's
		// failure feedback replace the prompt. Without a session to continue
		// the agent starts afresh with the prompt.
		if req.Agent.ContinueSession != "" {
			a.session = req.Agent.ContinueSession
			prompt = req.Config[runner.ConfigFollowupPrompt] + runner.FeedbackSeparator + req.Agent.Feedback
			if req.Agent.Decisions != "" {
				// The operator's decisions on the task's assumptions bind a
				// continued session too.
				prompt += runner.FeedbackSeparator + req.Agent.Decisions
			}
		} else {
			a.note(fmt.Sprintf("no session to continue from iteration %d (its reply reported none); started afresh with the prompt",
				req.Iteration-1))
		}
	}
	if a.session == "" && !review {
		if len(req.Inputs) > 0 {
			// A new session gets the outputs of earlier tasks with its
			// prompt, as data. A continued one has them from its
			// first turn.
			prompt += runner.FeedbackSeparator + InputsBlock(req.Inputs)
		}
		if req.Agent.Decisions != "" {
			// After the inputs and before gogol's record of earlier attempts.
			prompt += runner.FeedbackSeparator + req.Agent.Decisions
		}
		if req.Agent.History != "" {
			// A new session after earlier attempts of the task gets gogol's
			// record of them, as data, last. A continued one has
			// the feedback instead.
			prompt += runner.FeedbackSeparator + req.Agent.History
		}
	}
	a.prompt = prompt
}

// values are what the runner's command is built from.
func (a *attempt) values() runner.Values {
	c := a.req.Config
	return runner.Values{
		Session:        a.session,
		Prompt:         a.prompt,
		Model:          c[workflow.ConfigModel],
		Effort:         c[workflow.ConfigEffort],
		PermissionMode: c[workflow.ConfigPermissionMode],
		Tools:          c[workflow.ConfigAllowedTools],
		Budget:         c[workflow.ConfigMaxBudgetUSD],
	}
}

// unsupported is why the runner cannot run the attempt as asked, "" when
// it can; a capability it lacks that is only advisory is noted instead.
// Preparation and validation reject each of these: this guards a run
// prepared by an older build.
func (a *attempt) unsupported(ignored []string) string {
	spec := a.spec
	if a.session != "" && !spec.Supports(runner.CapResume) {
		// Never send a follow-up to a fresh agent.
		return fmt.Sprintf("runner %q cannot continue a session", spec.Name)
	}
	for _, c := range ignored {
		if !runner.Advisory(c) {
			// Never run an agent with fewer limits than the task asked for.
			return fmt.Sprintf("runner %q cannot express %s", spec.Name, c)
		}
		a.note(fmt.Sprintf("runner %q does not support %s; the requested %s %q was not passed",
			spec.Name, c, c, a.req.Config[runner.CapabilityConfig[c]]))
	}
	if a.req.Agent.StallTimeout > 0 && spec.Progress == "" {
		// A program silent until it exits would be stopped as stalled every
		// time.
		return fmt.Sprintf("runner %q declares no progress signal, which stall_timeout needs", spec.Name)
	}
	return ""
}

// finish completes the result: what the meter has to say, the notes and
// the artifacts.
func (a *attempt) finish() (executor.Result, error) {
	if a.metered {
		// What the meter has to say, whatever the outcome; a run that
		// reported a cost has no excess over its cap.
		u, _ := a.stream.LiveUsage()
		a.res.Agent.LiveMeter = a.req.Agent.Spend.End(u, a.res.Agent.CostUSD != nil)
	}
	if s := a.res.Agent.SpendStop; s != nil {
		a.note("gogol stopped the agent for its spending; nothing was read from its partial output: " + s.Text())
	}
	a.writeNotes()
	a.res.Artifacts = append(a.res.Artifacts, a.arts...)
	return a.res, nil
}

// stoppedForForbidden ends the attempt as stopped for a tool its runner
// forbids, or for lines that could not be checked for one, and reports
// whether it did. asRecorded is a replayed stop of that kind. It wins over
// every other outcome, a timeout or a cancellation that raced the stop
// included: the program did, or may have done, what its
// runner forbids.
func (a *attempt) stoppedForForbidden(asRecorded bool) bool {
	stream, res := a.stream, &a.res
	forbids := a.spec.Output.ForbiddenTools != nil
	if stream == nil || !forbids && !asRecorded {
		return false
	}
	var msg, note string
	if forbids {
		if tool := stream.Forbidden(); tool != "" {
			msg = forbiddenText(tool)
			note = "gogol stopped the agent: its stream showed a call of " + tool + ", which its runner forbids"
		} else if n := stream.Unchecked(); n > 0 {
			msg = uncheckedText(a.e.limit())
			note = fmt.Sprintf("gogol stopped the agent: %d line(s) of its stream were over the line limit and could not be checked for forbidden tools", n)
		}
	}
	if msg == "" && asRecorded {
		msg = res.Error
		note = "the attempt ends as recorded, stopped by gogol for a forbidden tool, although the replayed stream does not show the call"
	}
	if msg == "" {
		return false
	}
	switch {
	case strings.Contains(res.Error, msg):
		msg = res.Error // a replay of an attempt stopped for it: its recorded reason
	case res.Error != "":
		msg += " (" + res.Error + ")"
	}
	// What the reply says is kept beside the reason, and its session, cost
	// and usage are recorded; the class stays fatal.
	resp, _ := stream.Response()
	var also []string
	for _, r := range []string{resp.Error, resp.ClassReason, resp.Incomplete} {
		if r != "" && !strings.Contains(msg, r) {
			also = append(also, r)
		}
	}
	if resp.Class != "" && resp.ClassReason == "" {
		also = append(also, "the runner reported class "+resp.Class)
	}
	if len(also) > 0 {
		msg += "; also: " + strings.Join(also, "; ")
	}
	res.Agent.SessionID, res.Agent.CostUSD, res.Agent.Usage, res.Agent.Denials = resp.Session, resp.Cost, resp.Usage, resp.Denials
	a.note(sessionIncrease(a.spec, a.req, a.session, res))
	res.Outcome, res.ErrorClass, res.Error = executor.OutcomeFailed, executor.ClassFatal, msg
	res.StallTimeout, res.Silence = 0, 0
	a.note(note)
	return true
}

// reply is the reply of an exited program as read.
type reply struct {
	resp runner.Response
	err  error // why the reply is unusable
	// cut is whether a json or text reply was cut at the log cap.
	cut bool
}

// readReply reads the reply of the exited program, from the stream or from
// its stdout log; ok is false when the log could not be read, which ends
// the attempt as an infrastructure error.
func (a *attempt) readReply() (r reply, ok bool) {
	limit := a.e.limit()
	if a.stream != nil {
		r.resp, r.err = a.stream.Response()
		if a.res.Truncated {
			if st, err := os.Stat(a.req.StdoutPath); err == nil && st.Size() >= limit {
				// The log keeps the stream's beginning; its end is kept here.
				if err := a.write(KindStreamTail, "stream-tail.jsonl", string(a.stream.Tail())); err != nil {
					a.note(err.Error())
				} else {
					a.note(fmt.Sprintf("the stdout log was cut at %d bytes; the reply was read from the whole stream, whose last lines are in stream-tail.jsonl", limit))
				}
			}
		}
		return r, true
	}
	stdout, err := os.ReadFile(a.req.StdoutPath)
	if err != nil {
		a.res.Outcome, a.res.Error = executor.OutcomeInfraError, fmt.Sprintf("read reply: %v", err)
		return r, false
	}
	r.resp, r.err = runner.ParseResponse(a.spec.Output, stdout)
	r.cut = a.res.Truncated && int64(len(stdout)) >= limit
	return r, true
}

// record copies what the reply reports into the result, with its notes,
// and stores its text.
func (a *attempt) record(resp runner.Response) {
	res := &a.res
	res.Agent.SessionID, res.Agent.CostUSD, res.Agent.Reply, res.Agent.Denials = resp.Session, resp.Cost, resp.Text, resp.Denials
	// Usage is copied as reported: a continued session's increase
	// below applies to the reported cost only.
	res.Agent.Usage = resp.Usage
	a.note(resp.CostNote)
	a.note(resp.UsageNote)
	a.note(resp.TextNote)
	a.note(sessionIncrease(a.spec, a.req, a.session, res))
	if resp.Text != "" {
		if err := a.write(KindReply, "reply.md", resp.Text); err != nil {
			a.note(err.Error())
		}
	}
	if resp.SkippedLines > 0 {
		a.note(fmt.Sprintf("%d non-JSON line(s) in the reply were skipped", resp.SkippedLines))
	}
	if resp.OverLimitLines > 0 {
		a.note(fmt.Sprintf("%d line(s) of the reply were over the line limit of %d bytes and were skipped unread", resp.OverLimitLines, a.e.limit()))
	}
}

// classify decides the outcome and class of an exited program from its
// reply r. Every failure carries a class: the runner's own typed signal
// when its output.classes table matched, unknown otherwise. A
// matching rule marks the reply as a failure even when the process exited
// 0 and reported no error. streamed is whether the reply was a JSON-lines
// stream.
func classify(res *executor.Result, spec *runner.Spec, r reply, streamed bool) {
	resp := r.resp
	class := executor.ClassUnknown
	if resp.Class != "" {
		class = executor.ErrorClass(resp.Class)
	}
	switch {
	case res.Outcome == executor.OutcomeFailed:
		// Non-zero exit: keep it failed, but prefer the runner's own words.
		// A stream without its result says so.
		switch {
		case resp.Error != "":
			res.Error = resp.Error + " (" + res.Error + ")"
		case streamed && r.err != nil:
			res.Error = r.err.Error() + " (" + res.Error + ")"
		}
		res.ErrorClass = class
	case r.cut:
		res.Outcome, res.Error = executor.OutcomeFailed, "reply truncated at the log size limit; it cannot be parsed"
		res.ErrorClass = executor.ClassUnknown
	case r.err != nil:
		res.Outcome, res.Error, res.ErrorClass = executor.OutcomeFailed, "unusable reply: "+r.err.Error(), class
	case resp.Error != "":
		res.Outcome, res.Error, res.ErrorClass = executor.OutcomeFailed, resp.Error, class
	case resp.Class != "":
		res.Outcome, res.Error, res.ErrorClass = executor.OutcomeFailed, "runner reported "+resp.ClassReason, class
	}
	if d := spec.Output.Denials; d != nil && d.Fail && len(resp.Denials) > 0 {
		// A refused action that ends the turn: after a class rule, which
		// names a cause with its own handling, and before the error value,
		// an unusable reply and the exit code, which it explains. It is
		// deterministic for the task's mode, so fatal.
		denied := "the agent was refused, which ended its turn: " + strings.Join(resp.Denials, "; ")
		switch {
		case resp.Class != "" && res.ErrorClass == class:
			res.Error += "; " + denied
		case res.Outcome == executor.OutcomeFailed:
			res.Error, res.ErrorClass = denied+" ("+res.Error+")", executor.ClassFatal
		default:
			res.Outcome, res.Error, res.ErrorClass = executor.OutcomeFailed, denied, executor.ClassFatal
		}
	}
	if resp.Incomplete != "" {
		// The last rule: the program did not show that it
		// finished. It decides only when nothing above did; otherwise its
		// reason is kept beside theirs.
		switch {
		case res.Outcome == executor.OutcomeSucceeded:
			res.Outcome, res.Error, res.ErrorClass = executor.OutcomeFailed, resp.Incomplete, executor.ClassUnknown
		case !strings.Contains(res.Error, resp.Incomplete):
			res.Error += "; " + resp.Incomplete
		}
	}
	if res.ErrorClass != executor.ClassUnknown && resp.ClassReason != "" && !strings.Contains(res.Error, resp.ClassReason) {
		res.Error += " [" + resp.ClassReason + "]"
	}
}
