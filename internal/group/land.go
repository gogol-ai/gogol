package group

import (
	"fmt"
	"strings"
)

// Exit codes of a group landing.
const (
	ExitLanded  = 0
	ExitStopped = 1 // a landing was started and not every member is landed, or the group is landed outside its intent
	ExitRefused = 2 // refused, or the intent abandoned, with nothing changed
)

// LandRequest is what the operator asked a group landing for.
type LandRequest struct {
	Mode      string // ff, squash or merge
	NoSandbox bool
}

// ModeFlag is the flag of a landing mode, "" for a fast-forward.
func ModeFlag(mode string) string {
	if mode == "" || mode == "ff" {
		return ""
	}
	return " --" + mode
}

// Target is where a member would land: the branch checked out in its
// directory and that branch's HEAD.
type Target struct {
	Branch string
	Head   string
}

// Child outcomes of a member's gogol land.
const (
	ChildOK      = "ok"      // exit 0
	ChildRefused = "refused" // exit 2: refused, nothing changed
	ChildFailed  = "failed"  // anything else
)

// LandEnv is everything a group landing does outside its own decisions,
// in four roles: reading members, running their landings, recording, and
// telling the operator. One value usually implements all of them.
type LandEnv interface {
	LandState
	LandChildren
	LandRecorder
	LandObserver
}

// LandState reads the group and its members. Only Reconcile records
// anything: the results that members' states have moved past.
type LandState interface {
	// Group is the group as recorded now.
	Group() *Group
	// MemberLanding reads the landing of the member's run from the
	// member's own journal, judged against the open intent; nil when the
	// journal records none.
	MemberLanding(member string) (*Landing, error)
	// Reconcile records every member's result that its state has moved
	// past; an error refuses the command.
	Reconcile() error
	// Target reads the branch checked out in the member's directory and
	// its HEAD.
	Target(member string) (Target, error)
	// DepsAsRecorded hashes the directories of the members the member
	// depends on; the error names the first that is not as recorded.
	DepsAsRecorded(member string) error
}

// LandChildren runs a member's gogol land as a child process and returns
// its outcome (ChildOK, ChildRefused or ChildFailed).
type LandChildren interface {
	// Check runs the member's landing as a check; Land runs it. Both record
	// their operation before the child starts; Land also records that the
	// member's landing of the intent starts and how it ended.
	Check(member string, req LandRequest, t Target) (string, error)
	Land(member string, req LandRequest, t Target) (string, error)
}

// LandRecorder records the landing in the group. Every method changes what
// LandState.Group returns.
type LandRecorder interface {
	RecordLanding(l Landing) error
	RecordChecked(results map[string]string, passed bool) error
	RecordIntent(in Intent) error
	SetExpectedHead(member, head string) error
	Abandon(why string) error
	RecordStop(landed, notLanded []string) error
	Finish(state string) error
}

// LandObserver is told what the landing does; it changes nothing the
// landing reads.
type LandObserver interface {
	// AfterIntent is called once the intent stands and before any member is
	// landed.
	AfterIntent()
	Say(format string, a ...any)
}

// lander runs one group landing.
type lander struct {
	state    LandState
	children LandChildren
	rec      LandRecorder
	obs      LandObserver
	req      LandRequest
}

// Land lands a group, or continues its landing, in the fixed order of the
// protocol: facts are recorded before anything is required, and no command
// that can change a repository runs before this command is known to agree
// with the intent. It returns the exit code; an error is a failed
// operation (exit 1).
func Land(env LandEnv, req LandRequest) (int, error) {
	if req.Mode == "" {
		req.Mode = "ff"
	}
	l := &lander{state: env, children: env, rec: env, obs: env, req: req}
	if code, done := l.final(); done {
		return code, nil
	}

	// 1. Facts: every landing a member's own journal shows. Nothing is
	// required for it.
	if err := l.recordFacts(); err != nil {
		return ExitStopped, err
	}
	// 2. The command must agree with a landing that may have begun.
	if code, done := l.agreeWithStarted(); done {
		return code, nil
	}
	// 3. Recover every landing shown as started and not ended.
	if code, done, err := l.recoverStarted(); done || err != nil {
		return code, err
	}
	// 4. Decide about the intent.
	if code, done, err := l.decideIntent(); done || err != nil {
		return code, err
	}
	// 5. Require: every member not yet landed done, its dependencies as
	// recorded.
	left, code, done := l.require()
	if done {
		return code, nil
	}
	// 6. Check every member not yet landed, then require once more.
	p, code, done, err := l.check(left)
	if done || err != nil {
		return code, err
	}
	// 7. Intend, before anything lands.
	if err := l.intend(p); err != nil {
		return ExitStopped, err
	}
	l.obs.AfterIntent()
	// 8. Land, in order.
	return l.landAll(p)
}

// plan is what the checks leave for the landing: the members not yet
// landed, where each lands, and the intent open before the checks.
type plan struct {
	g       *Group  // the group as recorded after the last requirement
	in      *Intent // the open intent before the checks, nil for none
	left    []Member
	targets map[string]Target
}

// final reports a group whose landing is over: landed, or landed outside
// its intent. Nothing is checked or changed.
func (l *lander) final() (int, bool) {
	g := l.state.Group()
	switch g.Landing {
	case LandingLanded:
		l.obs.Say("Group %s is already landed; nothing was checked or changed", g.ID)
		return ExitLanded, true
	case LandingOutside:
		l.obs.Say("Group %s is landed outside its intent (%s): this is final; see gogol group status %s", g.ID, LandingOutside, g.ID)
		return ExitStopped, true
	}
	return 0, false
}

// agreeWithStarted refuses a command whose mode differs from that of an
// open intent of which a landing was started.
func (l *lander) agreeWithStarted() (int, bool) {
	g := l.state.Group()
	in := g.OpenIntent()
	if in == nil || !in.AnyStarted() || (in.Mode == l.req.Mode && in.NoSandbox == l.req.NoSandbox) {
		return 0, false
	}
	var started []string
	for _, m := range in.Members {
		if m.Started {
			started = append(started, m.Member)
		}
	}
	l.obs.Say("Refused: a %s landing of %s was started%s, and the mode of a landing that may have begun cannot be changed; no branch was changed.\n"+
		"Continue it with: gogol group land %s%s%s",
		modeWord(in.Mode), strings.Join(started, ", "), sandboxWord(in.NoSandbox), g.ID, ModeFlag(in.Mode), sandboxFlag(in.NoSandbox))
	return ExitRefused, true
}

// recoverStarted recovers every landing of the open intent shown as
// started and not ended. The absence of a landing record proves nothing:
// gogol land can die between moving the branch and writing it.
func (l *lander) recoverStarted() (int, bool, error) {
	in := l.state.Group().OpenIntent()
	if in == nil {
		return 0, false, nil
	}
	for _, im := range in.Members {
		if !im.Started || l.state.Group().LandingOf(im.Member) != nil || (im.Ended != "" && im.Ended != LandingFailed) {
			continue
		}
		if code, done, err := l.recoverOne(im); done || err != nil {
			return code, done, err
		}
	}
	return 0, false, nil
}

// recoverOne recovers one landing that was started and has no recorded
// end, or failed.
//
// A landing that failed (its command was killed, or an operation failed
// after the checks) may have moved the branch as well as one with no
// recorded end. Where the branch is says which: still at the commit the
// intent expects, nothing was landed, and a failed landing is checked and
// landed as the others; anywhere else, only gogol land can tell, and the
// expected commit is kept until it has. There gogol land lands nothing
// new: it records a landing its run is contained by, or refuses a branch
// that is elsewhere.
func (l *lander) recoverOne(im IntentMember) (int, bool, error) {
	t, err := l.state.Target(im.Member)
	if err != nil || t.Branch != im.Branch {
		at := "its directory cannot be read"
		if err == nil {
			at = fmt.Sprintf("its directory is on %s, the landing intent names %s", nonEmpty(t.Branch, "a detached HEAD"), im.Branch)
		}
		l.obs.Say("Refused: a landing of %s was started and its outcome is not known, and %s; check out %s there and run the command again. No branch was changed",
			im.Member, at, im.Branch)
		return l.refused(), true, nil
	}
	if t.Head == im.ExpectedHead {
		if im.Ended == LandingFailed {
			return 0, false, nil
		}
		// Nothing was landed yet, so running the command again would be a
		// landing made now: it is made only of a member that is still done.
		if why := l.notReady(im.Member); why != "" {
			l.obs.Say("Refused: the landing of %s was started and did not move %s, and is not run again: %s; no branch was changed: gogol group status %s",
				im.Member, im.Branch, why, l.state.Group().ID)
			return l.refused(), true, nil
		}
	}
	what := "has no recorded end"
	if im.Ended == LandingFailed {
		what = "failed, with its branch no longer at " + short(im.ExpectedHead)
	}
	l.obs.Say("Recovering the landing of %s (run %s) that was started and %s", im.Member, im.RunID, what)
	out, err := l.landOne(im.Member, Target{Branch: im.Branch, Head: im.ExpectedHead})
	if err != nil {
		return ExitStopped, true, err
	}
	if out == ChildFailed {
		code, err := l.stop()
		return code, true, err
	}
	return 0, false, nil
}

// notReady reconciles and says why the member may not be landed now: the
// reconciliation failed or the member is not done; "" when it may.
func (l *lander) notReady(member string) string {
	if err := l.state.Reconcile(); err != nil {
		return err.Error()
	}
	if nd := NotDone(l.state.Group(), member); nd != "" {
		return "it is not done (" + nd + ")"
	}
	return ""
}

// decideIntent finishes a group whose every member is landed, and abandons
// an open intent that can be abandoned, so that every member is checked
// anew.
func (l *lander) decideIntent() (int, bool, error) {
	if code, done, err := l.finishIfLanded(); done || err != nil {
		return code, done, err
	}
	in := l.state.Group().OpenIntent()
	if in == nil || !l.abandonable(in) {
		return 0, false, nil
	}
	why := "no landing of it was started"
	if in.AnyStarted() {
		why = "every landing of it that was started was refused with nothing changed"
	}
	if err := l.rec.Abandon(why); err != nil {
		return ExitStopped, true, err
	}
	l.obs.Say("The earlier landing intent is abandoned (%s); every member is checked anew", why)
	return 0, false, nil
}

// require returns the members not yet landed once each is done and has
// its dependencies as recorded; otherwise it refuses.
func (l *lander) require() ([]Member, int, bool) {
	if err := l.state.Reconcile(); err != nil {
		l.obs.Say("Refused: %v", err)
		return nil, l.refused(), true
	}
	g := l.state.Group()
	var left []Member
	for _, m := range g.Members {
		if g.LandingOf(m.ID) == nil {
			left = append(left, m)
		}
	}
	for _, m := range left {
		if why := NotDone(g, m.ID); why != "" {
			l.obs.Say("Refused: member %s is not done (%s); a group is landed only when every member is done: gogol group status %s", m.ID, why, g.ID)
			return nil, l.refused(), true
		}
	}
	for _, m := range left {
		if err := l.state.DepsAsRecorded(m.ID); err != nil {
			l.obs.Say("Refused: member %s: %v", m.ID, err)
			return nil, l.refused(), true
		}
	}
	return left, 0, false
}

// check checks every member left, all of them even after a refusal, then
// requires again what was required before the checks, and records the
// result. It refuses unless every member passed.
func (l *lander) check(left []Member) (*plan, int, bool, error) {
	p := &plan{in: l.state.Group().OpenIntent(), left: left, targets: map[string]Target{}}
	results := map[string]string{}
	passed, err := l.checkMembers(p, results)
	if err != nil {
		return nil, ExitStopped, true, err
	}
	// A check appends to its member's journal, and a result may have got a
	// mark while the checks ran: what was required before them is required
	// again of what is recorded now.
	if passed {
		passed = l.requireAgain(p, results)
	}
	if err := l.rec.RecordChecked(results, passed); err != nil {
		return nil, ExitStopped, true, err
	}
	if !passed {
		l.obs.Say("Refused: not every member can be landed, so none was; no branch was changed by gogol")
		return nil, l.refused(), true, nil
	}
	return p, 0, false, nil
}

// checkMembers runs the check of every member left and fills in where each
// lands and its result; it reports whether every check passed.
func (l *lander) checkMembers(p *plan, results map[string]string) (bool, error) {
	passed := true
	for _, m := range p.left {
		t, err := l.state.Target(m.ID)
		if err != nil {
			results[m.ID] = "refused: " + err.Error()
			passed = false
			l.obs.Say("  %-12s %s", m.ID, results[m.ID])
			continue
		}
		if p.in != nil {
			if im := p.in.Member(m.ID); im != nil && im.Branch != t.Branch {
				results[m.ID] = fmt.Sprintf("refused: its directory is on %s, the landing intent names %s", nonEmpty(t.Branch, "a detached HEAD"), im.Branch)
				passed = false
				l.obs.Say("  %-12s %s", m.ID, results[m.ID])
				continue
			}
		}
		p.targets[m.ID] = t
		out, err := l.children.Check(m.ID, l.req, t)
		if err != nil {
			return false, err
		}
		switch out {
		case ChildOK:
			results[m.ID] = fmt.Sprintf("would land into %s at %s", t.Branch, short(t.Head))
		case ChildRefused:
			results[m.ID] = "refused (see above)"
			passed = false
		default:
			results[m.ID] = "the check failed (see above)"
			passed = false
		}
		l.obs.Say("  %-12s %s", m.ID, results[m.ID])
	}
	return passed, nil
}

// requireAgain requires of what is recorded after the checks that every
// member left is done and has its dependencies as recorded; it reports
// whether all of them do.
func (l *lander) requireAgain(p *plan, results map[string]string) bool {
	passed := true
	if err := l.state.Reconcile(); err != nil {
		l.obs.Say("Refused: %v", err)
		passed = false
	}
	p.g = l.state.Group()
	for _, m := range p.left {
		if why := NotDone(p.g, m.ID); why != "" {
			results[m.ID] = "refused after the checks: it is not done (" + why + ")"
			passed = false
			l.obs.Say("  %-12s %s", m.ID, results[m.ID])
		}
	}
	if !passed {
		return false
	}
	for _, m := range p.left {
		if err := l.state.DepsAsRecorded(m.ID); err != nil {
			results[m.ID] = "refused after the checks: " + err.Error()
			passed = false
			l.obs.Say("  %-12s %s", m.ID, results[m.ID])
		}
	}
	return passed
}

// intend records the intent before anything lands; under a standing
// intent, it records the new expected HEAD of a member whose branch moved.
func (l *lander) intend(p *plan) error {
	if p.in == nil {
		intent := Intent{Mode: l.req.Mode, NoSandbox: l.req.NoSandbox}
		for _, m := range p.left {
			intent.Members = append(intent.Members, IntentMember{Member: m.ID, RunID: p.g.Run(m.ID), Branch: p.targets[m.ID].Branch, ExpectedHead: p.targets[m.ID].Head})
		}
		return l.rec.RecordIntent(intent)
	}
	for _, m := range p.left {
		if im := p.in.Member(m.ID); im != nil && im.ExpectedHead != p.targets[m.ID].Head {
			if err := l.rec.SetExpectedHead(m.ID, p.targets[m.ID].Head); err != nil {
				return err
			}
		}
	}
	return nil
}

// landAll lands every member left, in order, and ends the landing: landed,
// or stopped at the first member that is not landed.
func (l *lander) landAll(p *plan) (int, error) {
	for _, m := range p.left {
		if code, done, err := l.landMember(m.ID, p.targets[m.ID]); done || err != nil {
			return code, err
		}
	}
	code, done, err := l.finishIfLanded()
	if err != nil || done {
		return code, err
	}
	return l.stop()
}

// landMember lands one member of the plan. Just before the landing, a mark
// recorded since the checks, on the member or on one it depends on, stops
// the landing here. A refusal of the only landing started abandons the
// intent.
func (l *lander) landMember(member string, t Target) (int, bool, error) {
	if why := l.notReady(member); why != "" {
		l.obs.Say("Refused: member %s is not landed: %s", member, why)
		if in := l.state.Group().OpenIntent(); in != nil && l.abandonable(in) {
			if err := l.rec.Abandon("no landing of it was started"); err != nil {
				return ExitStopped, true, err
			}
			l.obs.Say("The landing intent is abandoned and no member was landed; no branch was changed")
			return ExitRefused, true, nil
		}
		code, err := l.stop()
		return code, true, err
	}
	out, err := l.landOne(member, t)
	if err != nil {
		return ExitStopped, true, err
	}
	if out == ChildOK {
		return 0, false, nil
	}
	if in := l.state.Group().OpenIntent(); out == ChildRefused && in != nil && l.abandonable(in) {
		if err := l.rec.Abandon("the only landing started was refused with nothing changed"); err != nil {
			return ExitStopped, true, err
		}
		l.obs.Say("Refused: the landing of %s was refused with nothing changed; the landing intent is abandoned and no member was landed", member)
		return ExitRefused, true, nil
	}
	code, err := l.stop()
	return code, true, err
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

func modeWord(mode string) string {
	if mode == "ff" || mode == "" {
		return "fast-forward"
	}
	return mode
}

func sandboxWord(off bool) string {
	if off {
		return " with --no-sandbox"
	}
	return ""
}

func sandboxFlag(off bool) string {
	if off {
		return " --no-sandbox"
	}
	return ""
}

// recordFacts records the landing of every member whose own journal shows
// one and the group has not recorded.
func (l *lander) recordFacts() error {
	for _, m := range l.state.Group().Members {
		if _, err := l.fact(m.ID); err != nil {
			return err
		}
	}
	return nil
}

// fact records the member's landing if its journal shows one; it reports
// whether the member is landed.
func (l *lander) fact(member string) (bool, error) {
	g := l.state.Group()
	if g.Run(member) == "" {
		return false, nil
	}
	if g.LandingOf(member) != nil {
		return true, nil
	}
	found, err := l.state.MemberLanding(member)
	if err != nil {
		// A member whose state cannot be read has no fact to record; what
		// needs it later refuses.
		l.obs.Say("  %-12s its landing cannot be read: %v", member, err)
		return false, nil
	}
	if found == nil {
		return false, nil
	}
	if err := l.rec.RecordLanding(*found); err != nil {
		return false, err
	}
	how := "by the landing intent"
	if !found.Conforms {
		how = "outside the landing intent: " + found.Why
	}
	l.obs.Say("  %-12s landed into %s: %s..%s (%s), %s", member, found.Branch, short(found.HeadBefore), short(found.Commit), modeWord(found.Mode), how)
	return true, nil
}

// landOne runs a member's landing and records it from the member's own
// journal. The child's exit status matters only when the journal shows no
// landing.
func (l *lander) landOne(member string, t Target) (string, error) {
	g := l.state.Group()
	in := g.OpenIntent()
	req := l.req
	if in != nil {
		req = LandRequest{Mode: in.Mode, NoSandbox: in.NoSandbox}
	}
	out, err := l.children.Land(member, req, t)
	if err != nil {
		return ChildFailed, err
	}
	landed, err := l.fact(member)
	if err != nil {
		return ChildFailed, err
	}
	if landed {
		return ChildOK, nil
	}
	if out == ChildOK {
		// The command said it landed and the journal has no record.
		l.obs.Say("  %-12s gogol land ended without a landing record", member)
		return ChildFailed, nil
	}
	return out, nil
}

// abandonable reports whether an open intent can be closed as abandoned: no
// member of it is landed, and no landing of it was started or every started
// one ended as a refusal that changed nothing.
func (l *lander) abandonable(in *Intent) bool {
	g := l.state.Group()
	for _, im := range in.Members {
		if lg := g.LandingOf(im.Member); lg != nil && lg.RunID == im.RunID {
			return false
		}
		if im.Started && im.Ended != LandingRefused {
			return false
		}
	}
	return true
}

// refused is the exit code of a refusal: nothing was changed by this
// command, but a group with a landed member stays partially landed.
func (l *lander) refused() int {
	g := l.state.Group()
	if g.Landing == LandingPartial {
		l.report(g)
	}
	return ExitRefused
}

// Lists returns the members landed and not landed.
func Lists(g *Group) (landed, notLanded []string) {
	for _, m := range g.Members {
		if g.LandingOf(m.ID) != nil {
			landed = append(landed, m.ID)
		} else {
			notLanded = append(notLanded, m.ID)
		}
	}
	return landed, notLanded
}

// report prints the members landed, each with its branch and the commit
// before its landing, and the members not landed.
func (l *lander) report(g *Group) {
	landed, notLanded := Lists(g)
	l.obs.Say("Landed:")
	if len(landed) == 0 {
		l.obs.Say("  none")
	}
	for _, id := range landed {
		lg := g.LandingOf(id)
		l.obs.Say("  %-12s into %s at %s (before the landing: %s; to undo it yourself, with %s checked out in its repository: git reset --keep %s)",
			id, lg.Branch, short(lg.Commit), short(lg.HeadBefore), lg.Branch, lg.HeadBefore)
	}
	l.obs.Say("Not landed:")
	for _, id := range notLanded {
		l.obs.Say("  %-12s", id)
	}
}

// stop records and reports a landing that stopped with members left.
func (l *lander) stop() (int, error) {
	g := l.state.Group()
	landed, notLanded := Lists(g)
	if err := l.rec.RecordStop(landed, notLanded); err != nil {
		return ExitStopped, err
	}
	l.obs.Say("The landing of group %s stopped.", g.ID)
	l.report(g)
	l.obs.Say("Landing across repositories is not atomic, and gogol does not undo a landing.\n"+
		"When the cause is removed, continue into the same branches with: gogol group land %s%s%s",
		g.ID, ModeFlag(l.intentMode(g)), sandboxFlag(l.intentSandbox(g)))
	return ExitStopped, nil
}

func (l *lander) intentMode(g *Group) string {
	if in := g.OpenIntent(); in != nil {
		return in.Mode
	}
	return l.req.Mode
}

func (l *lander) intentSandbox(g *Group) bool {
	if in := g.OpenIntent(); in != nil {
		return in.NoSandbox
	}
	return l.req.NoSandbox
}

// finishIfLanded ends the landing when every member is landed: landed when
// every landing conforms to the intent, landed outside the intent
// otherwise.
func (l *lander) finishIfLanded() (code int, done bool, err error) {
	g := l.state.Group()
	landed, notLanded := Lists(g)
	if len(notLanded) > 0 {
		return 0, false, nil
	}
	state := LandingLanded
	for _, id := range landed {
		if !g.LandingOf(id).Conforms {
			state = LandingOutside
		}
	}
	if err := l.rec.Finish(state); err != nil {
		return ExitStopped, true, err
	}
	if state == LandingLanded {
		l.obs.Say("Group %s is landed: every member was landed by the landing intent", g.ID)
		for _, id := range landed {
			lg := g.LandingOf(id)
			l.obs.Say("  %-12s into %s: %s..%s (%s)", id, lg.Branch, short(lg.HeadBefore), short(lg.Commit), modeWord(lg.Mode))
		}
		return ExitLanded, true, nil
	}
	l.obs.Say("Group %s is landed outside its intent (%s): every member is landed, and not every landing was made by the group's intent. This is final.", g.ID, LandingOutside)
	in := lastIntent(g)
	for _, id := range landed {
		lg := g.LandingOf(id)
		line := fmt.Sprintf("  %-12s into %s: %s..%s (%s)", id, lg.Branch, short(lg.HeadBefore), short(lg.Commit), modeWord(lg.Mode))
		if len(lg.Overrides) > 0 {
			line += ", overrides: " + strings.Join(lg.Overrides, ", ")
		}
		if !lg.Conforms {
			line += "; outside the intent: " + lg.Why
			if in != nil {
				if im := in.Member(id); im != nil {
					line += fmt.Sprintf(" (intended: %s into %s at %s)", modeWord(in.Mode), im.Branch, short(im.ExpectedHead))
				}
			}
		}
		l.obs.Say("%s", line)
	}
	return ExitStopped, true, nil
}

func lastIntent(g *Group) *Intent {
	if n := len(g.Intents); n > 0 {
		return &g.Intents[n-1]
	}
	return nil
}
