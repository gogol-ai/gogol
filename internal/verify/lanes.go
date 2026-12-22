package verify

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// integration is what the journal records of a merged lane's integration: its
// lane.created, lane.ready, lane.merge_intent and
// lane.merged events (indexes into the events, -1 when absent) and the
// stored lane row of its generation, nil when there is none.
type integration struct {
	created, ready, intent, merged int
	generation                     int
	row                            *runmodel.LaneRecord
}

// integrationOf reads d's integration; d is a lane's merge.
func integrationOf(p *Plan, d Decision) integration {
	evs := p.Events
	in := integration{created: -1, ready: d.Finish, intent: laneEvent(evs, d.Task, runmodel.EventLaneIntent, d.Merge), merged: d.Merge}
	in.generation, _ = evs[d.Merge].Int("generation")
	for k := d.Merge - 1; k >= 0; k-- {
		if g, _ := evs[k].Int("generation"); evs[k].Task == d.Task && evs[k].Type == runmodel.EventLaneCreated && g == in.generation {
			in.created = k
			break
		}
	}
	for i := range p.Lanes {
		if l := &p.Lanes[i]; l.TaskID == d.Task && l.Generation == in.generation {
			in.row = l
		}
	}
	return in
}

// base is the lane's base, as its intent names it.
func (in integration) base(evs []Event) string {
	if in.intent < 0 {
		return ""
	}
	return evs[in.intent].Str("base")
}

// laneBase is GOGOL_LANE_BASE for d's checks at its lane commit: the
// lane's base, "" when d is not a lane's merge.
func (v *verifier) laneBase(d Decision) string {
	if !d.Lane() {
		return ""
	}
	return integrationOf(v.p, d).base(v.p.Events)
}

// point is the commit d left on the run's branch: a merged lane's
// candidate, else its recorded run commit.
func (v *verifier) point(d Decision) string {
	if d.Lane() {
		return v.p.Events[d.Merge].Str("candidate")
	}
	return v.commitOf(d)
}

// LaneRecords cross-checks each merged lane's integration:
// lane.ready, lane.merge_intent, lane.merged and the stored lane row agree
// on the attempt, the tips, the candidate, the tree hash and the
// candidate's checks, and the checks the intent names are the task's
// trusted checks, every one of them passed.
func LaneRecords(p *Plan, trusted *workflow.Workflow, decisions []Decision, only string) []Item {
	var out []Item
	for _, d := range decisions {
		if !d.Lane() || (only != "" && only != d.Task) || p.States[d.Task] != runmodel.Succeeded {
			continue
		}
		bad := func(what, recorded, now, detail string) {
			out = append(out, Item{Task: d.Task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
				Contrib: Mismatch, Count: CountRecord})
		}
		in := integrationOf(p, d)
		evs := p.Events
		if in.ready < 0 || in.intent < 0 {
			missing := runmodel.EventLaneReady
			if in.ready >= 0 {
				missing = runmodel.EventLaneIntent
			}
			bad("lane "+missing, "absent", "merged", "the journal records the lane's merge without its "+missing)
			continue
		}
		ready, intent, merged := evs[in.ready], evs[in.intent], evs[in.merged]
		// The journal with itself.
		const vs = "the lane's events disagree"
		same := func(what string, a, b Event, ka, kb string) {
			if x, y := a.Str(ka), b.Str(kb); x != y {
				bad("lane "+what, a.Type+" "+short12(x), b.Type+" "+short12(y), vs)
			}
		}
		if n, _ := intent.Int("attempt"); n != d.Attempt {
			bad("lane attempt", strconv.Itoa(d.Attempt), strconv.Itoa(n), "the intent names another attempt than the one that made the lane ready")
		}
		if g, _ := intent.Int("generation"); g != in.generation {
			bad("lane generation", strconv.Itoa(in.generation), strconv.Itoa(g), vs)
		}
		if g, _ := ready.Int("generation"); g != in.generation {
			bad("lane generation", "lane.ready "+strconv.Itoa(g), "lane.merged "+strconv.Itoa(in.generation), vs)
		}
		same("lane tip", ready, intent, "lane_tip", "lane_tip")
		same("candidate", intent, merged, "candidate", "candidate")
		same("tree", intent, merged, "tree_sha256", "tree_sha256")
		// The chain: the lane was made, then made ready by an attempt of
		// its own, then intended, then merged.
		if in.created < 0 {
			bad("lane lane.created", "absent", fmt.Sprintf("generation %d merged", in.generation), "the journal records no lane.created of the merged generation")
		} else {
			created := evs[in.created]
			same("base", created, intent, "base", "base")
			same("branch", created, intent, "branch", "branch")
			if first, _ := created.Int("attempt"); first > d.Attempt {
				bad("lane attempt", fmt.Sprintf("lane made at attempt %d", first), fmt.Sprintf("ready at attempt %d", d.Attempt), "the attempt that made the lane ready came before the lane was made")
			}
			if in.created > in.ready {
				bad("lane order", runmodel.EventLaneCreated, "after "+runmodel.EventLaneReady, "the lane was made ready before it was made")
			}
		}
		if in.ready > in.intent {
			bad("lane order", runmodel.EventLaneReady, "after "+runmodel.EventLaneIntent, "the merge was intended before the lane was ready")
		}
		// The journal with the stored row.
		row := in.row
		if row == nil {
			bad("lane record", "merged", "absent", fmt.Sprintf("no stored lane of generation %d", in.generation))
		} else {
			const rv = "the stored lane disagrees with its journal events"
			cmp := func(what, recorded, now string) {
				if recorded != now {
					bad("lane "+what, short12(recorded), short12(now), rv)
				}
			}
			if row.State != runmodel.LaneMerged {
				bad("lane state", string(runmodel.LaneMerged), string(row.State), rv)
			}
			cmp("attempt", strconv.Itoa(d.Attempt), strconv.Itoa(row.Attempt))
			cmp("lane tip", intent.Str("lane_tip"), row.LaneTip)
			cmp("expected tip", intent.Str("merge_into"), row.MergeInto)
			cmp("base", intent.Str("base"), row.Base)
			cmp("candidate", merged.Str("candidate"), row.Candidate)
			cmp("tree", merged.Str("tree_sha256"), row.TreeSHA256)
			ev := intent.Checks()
			for i := 0; i < max(len(ev), len(row.Checks)); i++ {
				switch {
				case i >= len(row.Checks):
					bad("lane check "+ev[i].Name, checkText(ev[i].Outcome, ev[i].Exit), "absent", "the intent records a candidate check that is not stored")
				case i >= len(ev):
					bad("lane check "+row.Checks[i].Name, "absent", checkText(row.Checks[i].Outcome, row.Checks[i].ExitCode), "a stored candidate check is not in the intent")
				case ev[i].Name != row.Checks[i].Name || ev[i].Outcome != row.Checks[i].Outcome || !sameExit(ev[i].Exit, row.Checks[i].ExitCode):
					bad("lane check "+row.Checks[i].Name, ev[i].Name+" "+checkText(ev[i].Outcome, ev[i].Exit),
						checkText(row.Checks[i].Outcome, row.Checks[i].ExitCode), rv)
				}
			}
		}
		// The intent with the trusted definitions: the candidate was
		// checked with the task's checks, and all of them passed.
		t, ok := trusted.Task(d.Task)
		if !ok {
			continue
		}
		var names []string
		for _, c := range intent.Checks() {
			names = append(names, c.Name)
			switch {
			case !hasCheck(t, c.Name):
				bad("lane check "+c.Name, checkText(c.Outcome, c.Exit), "absent", "the intent names a check the trusted workflow does not define")
			case c.Outcome != string(executor.OutcomeSucceeded):
				bad("lane check "+c.Name, checkText(c.Outcome, c.Exit), "succeeded", "the lane was merged although its candidate check did not pass")
			}
		}
		var want []string
		for _, c := range t.Checks {
			want = append(want, c.Name)
			if !slices.Contains(names, c.Name) {
				bad("lane check "+c.Name, "absent", "defined", "the trusted workflow defines this check and the intent does not name it: the candidate was not checked with it")
			}
		}
		// The checks run on the candidate are the trusted checks, each
		// once, in their order.
		if !slices.Equal(names, want) {
			bad("lane checks", list(names), list(want), "the intent's candidate checks are not the trusted checks in their order")
		}
	}
	return out
}

// checkIntegrations re-checks each merged lane's integration from git: the
// candidate's parents, the lane's commits in its tip's
// history, the candidates in the target's first-parent history in merge
// order, each candidate's tree re-hashed, and the task's trusted checks
// re-run on it with GOGOL_LANE_BASE set to the expected run tip. In the
// fast case the candidate is the lane's tip, the expected tip is the
// lane's base, and the first-parent history passes from one to the other.
func (v *verifier) checkIntegrations(ctx context.Context) error {
	if v.run.Worktree == nil {
		return nil
	}
	var fp []string
	if v.targetSource != "at" {
		var err error
		if fp, err = v.git.FirstParents(ctx, v.top, v.target, v.run.Worktree.BaseCommit); err != nil {
			return err
		}
	}
	// pos is a commit's place in the first-parent history, counted from
	// the base, which is 0: later commits have larger places.
	pos := func(c string) int {
		if i := slices.Index(fp, c); i >= 0 {
			return len(fp) - i
		}
		if c == v.run.Worktree.BaseCommit {
			return 0
		}
		return -1
	}
	prev := 0
	for _, d := range v.decisions {
		if !d.Lane() || v.p.States[d.Task] != runmodel.Succeeded {
			continue
		}
		in := integrationOf(v.p, d)
		if in.intent < 0 {
			continue // reported by the records
		}
		m := mergeOf(v.p, d, in)
		at := pos(m.cand)
		prev = v.mergeOrder(m, at, prev)
		if !v.inTask(d.Task) {
			continue
		}
		if err := v.checkIntegration(ctx, m, at); err != nil {
			return err
		}
	}
	return nil
}

// laneMerge is what the journal records of one merged lane's
// integration: its lane.merge_intent and lane.merged, and the commits
// they name.
type laneMerge struct {
	d                         Decision
	in                        integration
	intent                    Event
	cand, laneTip, into, base string
	what                      string // the report's name of the candidate
}

// mergeOf reads d's merge; in is its integration, which has an intent.
func mergeOf(p *Plan, d Decision, in integration) *laneMerge {
	intent := p.Events[in.intent]
	m := &laneMerge{d: d, in: in, intent: intent, cand: p.Events[d.Merge].Str("candidate"),
		laneTip: intent.Str("lane_tip"), into: intent.Str("merge_into"), base: intent.Str("base")}
	m.what = "candidate " + short12(m.cand)
	return m
}

// badCandidate reports a mismatch of m's candidate.
func (v *verifier) badCandidate(m *laneMerge, detail string) {
	v.rep.Add(Item{Task: m.d.Task, What: m.what, Kind: KindMismatch, Detail: detail, Contrib: Mismatch, Count: CountTree})
}

// mergeOrder checks that m's candidate, at place at, comes in the
// target's first-parent history after the integration before it, at prev,
// and returns the place a later integration must come after.
func (v *verifier) mergeOrder(m *laneMerge, at, prev int) int {
	// A lane whose attempt changed nothing is integrated as its tip,
	// which is the run's tip it expected: nothing moves, so its place
	// is that tip's, at or after the integration before it.
	noop := m.cand == m.laneTip && m.cand == m.into
	// It still takes its place: a later integration must come after it.
	if at >= 0 && (at < prev || (!noop && at == prev)) {
		v.badCandidate(m, "the merges are not in the target's first-parent history in the order the journal records them")
	}
	if at > prev {
		prev = at
	}
	return prev
}

// checkIntegration re-checks one merged lane's integration from git; at
// is its candidate's place in the target's first-parent history.
func (v *verifier) checkIntegration(ctx context.Context, m *laneMerge, at int) error {
	if !v.git.Contains(ctx, v.top, m.cand) {
		v.badCandidate(m, "the candidate does not exist in the repository")
		return nil
	}
	if v.targetSource != "at" && at < 0 {
		v.badCandidate(m, "not in the target's first-parent history ("+short12(v.target)+"): the run's branch was rewritten")
	}
	var err error
	if m.cand == m.laneTip {
		err = v.fastIntegration(ctx, m)
	} else {
		err = v.mergedIntegration(ctx, m)
	}
	if err != nil {
		return err
	}
	v.laneHistory(ctx, m)
	s, err := v.candidateTree(ctx, m)
	if err != nil {
		return err
	}
	return v.mergeChecks(ctx, m, s)
}

// fastIntegration checks a candidate that is the lane's tip itself: the
// run's tip was the lane's base, and the first-parent history goes from
// it to the tip.
func (v *verifier) fastIntegration(ctx context.Context, m *laneMerge) error {
	if m.into != m.base {
		v.badCandidate(m, fmt.Sprintf("a fast integration whose expected run tip %s is not the lane's base %s", short12(m.into), short12(m.base)))
	}
	lfp, err := v.git.FirstParents(ctx, v.top, m.cand, "")
	if err != nil {
		return err
	}
	if !slices.Contains(lfp, m.into) {
		v.badCandidate(m, "the first-parent history of the lane's tip does not reach the expected run tip "+short12(m.into))
	}
	return nil
}

// mergedIntegration checks a candidate that merges the expected run tip
// and the lane's tip: its parents, and its tree against the merge made
// again.
func (v *verifier) mergedIntegration(ctx context.Context, m *laneMerge) error {
	into, laneTip := m.into, m.laneTip
	parents, err := v.git.Parents(ctx, v.top, m.cand)
	if err != nil {
		return err
	}
	if !slices.Equal(parents, []string{into, laneTip}) {
		v.badCandidate(m, fmt.Sprintf("its parents are %v, not the expected run tip %s and the lane's tip %s", shortAll(parents), short12(into), short12(laneTip)))
	}
	// Parents say nothing of the content: the merge is made again,
	// and its tree must be the candidate's, object for object.
	merged, conflicts, err := v.git.MergeTree(ctx, v.top, into, laneTip)
	switch {
	case err != nil:
		v.badCandidate(m, fmt.Sprintf("the merge of the expected run tip %s and the lane's tip %s cannot be made again: %v", short12(into), short12(laneTip), err))
	case len(conflicts) > 0:
		v.badCandidate(m, fmt.Sprintf("the expected run tip %s and the lane's tip %s conflict (%s): the candidate is not their merge", short12(into), short12(laneTip), gitmodel.List(conflicts, 10)))
	default:
		tree, err := v.git.TreeOf(ctx, v.top, m.cand)
		if err != nil {
			return err
		}
		if tree != merged {
			v.badCandidate(m, fmt.Sprintf("its tree %s is not the merge of the expected run tip %s and the lane's tip %s, made again (%s)", short12(tree), short12(into), short12(laneTip), short12(merged)))
		}
	}
	return nil
}

// laneHistory checks that the lane's tip descends from its base, and that
// the lane's commits of this generation lie in its tip's history.
func (v *verifier) laneHistory(ctx context.Context, m *laneMerge) {
	d, laneTip := m.d, m.laneTip
	// The lane was made at its base: its tip descends from it.
	if ok, err := v.git.IsAncestor(ctx, v.top, m.base, laneTip); err != nil || !ok {
		v.badCandidate(m, fmt.Sprintf("the lane's tip %s does not descend from the lane's base %s", short12(laneTip), short12(m.base)))
	}
	start := 1
	if m.in.created >= 0 {
		start, _ = v.p.Events[m.in.created].Int("attempt")
	}
	for _, a := range v.p.Attempts[d.Task] {
		if a.N < start || a.N > d.Attempt || a.CommitSHA == "" {
			continue
		}
		if ok, err := v.git.IsAncestor(ctx, v.top, a.CommitSHA, laneTip); err != nil || !ok {
			v.rep.Add(Item{Task: d.Task, What: "commit " + short12(a.CommitSHA), Kind: KindMismatch, Contrib: Mismatch, Count: CountTree,
				Detail: fmt.Sprintf("attempt %d: not in the history of the lane's tip %s", a.N, short12(laneTip))})
		}
	}
}

// candidateTree re-hashes the candidate's tree and compares it with the
// merged tree; it returns the candidate's snapshot.
func (v *verifier) candidateTree(ctx context.Context, m *laneMerge) (*snapshot.Snapshot, error) {
	s, err := v.hash(ctx, m.cand)
	if err != nil {
		return nil, err
	}
	tree := v.p.Events[m.d.Merge].Str("tree_sha256")
	it := Item{Task: m.d.Task, What: m.what, Recorded: "tree " + short12(tree), Now: "tree " + short12(s.Hash())}
	if s.Hash() == tree {
		it.Kind = KindReproduced
	} else {
		it.Kind, it.Contrib, it.Count = KindMismatch, Mismatch, CountTree
		it.Detail = "the candidate's tree does not hash to the merged tree"
	}
	v.rep.Add(it)
	return s, nil
}

// mergeChecks re-runs the task's trusted checks on the candidate, whose
// snapshot is s.
func (v *verifier) mergeChecks(ctx context.Context, m *laneMerge, s *snapshot.Snapshot) error {
	d, cand := m.d, m.cand
	t, ok := v.trusted.Task(d.Task)
	if !ok || len(t.Checks) == 0 {
		return nil
	}
	a, ok := v.p.attempt(d.Task, d.Attempt)
	if !ok {
		return nil
	}
	var rows []runmodel.CheckRecord
	for _, c := range m.intent.Checks() {
		rows = append(rows, runmodel.CheckRecord{Name: c.Name, Outcome: executor.Outcome(c.Outcome), ExitCode: c.Exit})
	}
	if err := v.clean(ctx, cand); err != nil {
		return err
	}
	for _, c := range t.Checks {
		if err := v.rerun(ctx, t, a, rows, c, cand, rerunAs{merge: true, laneBase: m.into, lane: d.Task}); err != nil {
			return err
		}
		if err := v.checkLeftCandidate(ctx, m, s, c.Name); err != nil {
			return err
		}
	}
	return nil
}

// checkLeftCandidate checks that a merge check left the candidate's tree
// as it was: a check judges the tree it ran on, which must still be the
// candidate's, as the run's own merge requires, and the next check starts
// from the candidate again.
func (v *verifier) checkLeftCandidate(ctx context.Context, m *laneMerge, s *snapshot.Snapshot, check string) error {
	after, err := v.scan(ctx)
	if err != nil {
		return fmt.Errorf("hash the candidate %s after check %s: %w", short12(m.cand), check, err)
	}
	if after.Hash() == s.Hash() {
		return nil
	}
	var paths []string
	for _, ch := range snapshot.Changes(s, after) {
		paths = append(paths, ch.Path)
	}
	v.rep.Add(Item{Task: m.d.Task, What: "merge check " + check, Recorded: "tree " + short12(s.Hash()), Now: "tree " + short12(after.Hash()),
		Kind: KindMismatch, Contrib: Mismatch, Count: CountTree,
		Detail: fmt.Sprintf("candidate %s: the check changed the candidate's tree (%s): its result does not judge the candidate", short12(m.cand), gitmodel.List(paths, 10))})
	return v.clean(ctx, m.cand)
}

func shortAll(s []string) []string {
	out := make([]string, len(s))
	for i, c := range s {
		out[i] = short12(c)
	}
	return out
}
