package verify

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// listed is an assumption as an event names it.
type listed struct {
	ID, SHA256 string
}

// listedIn reads a list of {id, sha256} under key of an event; ok is false
// when the event has no such key.
func listedIn(e Event, key string) (out []listed, ok bool) {
	raw, ok := e.P[key]
	if !ok {
		return nil, false
	}
	items, _ := raw.([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		l := listed{}
		l.ID, _ = m["id"].(string)
		l.SHA256, _ = m["sha256"].(string)
		out = append(out, l)
	}
	return out, true
}

// decided is one decision of a task.assumptions_decided event.
type decided struct {
	ID, Decision, SHA256, Answer string
}

func decidedIn(e Event) []decided {
	items, _ := e.P["decisions"].([]any)
	var out []decided
	for _, it := range items {
		m, _ := it.(map[string]any)
		d := decided{}
		d.ID, _ = m["id"].(string)
		d.Decision, _ = m["decision"].(string)
		d.SHA256, _ = m["sha256"].(string)
		d.Answer, _ = m["answer"].(string)
		out = append(out, d)
	}
	return out
}

// assumptionsVsJournal cross-checks the assumptions of a Succeeded task
// the trusted workflow puts under assumption approval: how
// it succeeded, and, for every attempt of the task, the stored rows and
// decisions against the journal. A task outside the setting has no item.
//
// The journal is the reference: its chain was verified, the rows of the
// state database are not protected by anything else. The decisions of
// earlier attempts are checked too, because later attempts were sent them.
func assumptionsVsJournal(p *Plan, d Decision, t workflow.Task) []Item {
	if !t.UnderAssumptionApproval() {
		return nil
	}
	c := &assumptionCheck{p: p, d: d, t: t, rows: p.Assumptions[d.Task]}
	c.readListed()
	c.readRulings()
	for _, r := range c.rows {
		c.rowVsJournal(r)
	}
	c.unstored()
	c.decisionAnchors()
	c.howSucceeded()
	return c.out
}

// journalled is an assumption as an attempt's finishing event lists it.
type journalled struct {
	listed
	attempt int
	source  string
}

// ruling is a decision the journal records on an assumption.
type ruling struct {
	decided
	attempt int
	tree    string
	event   int
}

// assumptionCheck is one task's comparison of its assumptions with the
// journal: what the journal records of them, and the items reported so far.
type assumptionCheck struct {
	p    *Plan
	d    Decision
	t    workflow.Task
	rows []runmodel.Assumption

	inJournal map[string]journalled // what each attempt's finishing event lists, by assumption
	rulings   map[string]ruling     // the decisions the journal records, by assumption
	decidedAt map[int]int           // attempt -> index of its task.assumptions_decided

	out []Item
}

func (c *assumptionCheck) bad(what, recorded, now, detail string) {
	c.out = append(c.out, Item{Task: c.d.Task, What: what, Recorded: recorded, Now: now, Kind: KindMismatch, Detail: detail,
		Contrib: Mismatch, Count: CountRecord})
}

// readListed reads what each attempt's finishing event lists.
func (c *assumptionCheck) readListed() {
	c.inJournal = map[string]journalled{}
	for _, e := range c.p.Events {
		if e.Task != c.d.Task || !e.Has("outcome") {
			continue
		}
		n, ok := e.Int("attempt")
		if !ok {
			continue
		}
		for _, k := range []struct{ key, source string }{{"assumptions", runmodel.AssumptionWorker}, {"review_assumptions", runmodel.AssumptionReviewer}} {
			ls, _ := listedIn(e, k.key)
			for _, l := range ls {
				c.inJournal[l.ID] = journalled{listed: l, attempt: n, source: k.source}
			}
		}
	}
}

// readRulings reads the decisions the journal records, reporting one on
// an assumption no attempt's event lists.
func (c *assumptionCheck) readRulings() {
	c.rulings = map[string]ruling{}
	c.decidedAt = map[int]int{}
	for _, e := range c.p.Events {
		if e.Task != c.d.Task || e.Type != "task.assumptions_decided" {
			continue
		}
		n, _ := e.Int("attempt")
		c.decidedAt[n] = e.Index
		for _, dec := range decidedIn(e) {
			if _, known := c.inJournal[dec.ID]; !known {
				c.bad("assumption "+dec.ID, "decided", "not reported", "the journal records a decision on an assumption no attempt's event lists")
				continue
			}
			c.rulings[dec.ID] = ruling{decided: dec, attempt: n, tree: e.Str("tree_sha256"), event: e.Index}
		}
	}
}

// rowVsJournal compares a stored row, whatever its state, with the
// journal: its attempt and source, its text and its decision.
func (c *assumptionCheck) rowVsJournal(r runmodel.Assumption) {
	what := "assumption " + r.ID
	j, ok := c.inJournal[r.ID]
	if !ok {
		c.bad(what, "absent", "stored", "an assumption is stored that no attempt's event lists")
		return
	}
	if j.attempt != r.Attempt || j.source != r.Source {
		c.bad(what, fmt.Sprintf("%s, attempt %d", j.source, j.attempt), fmt.Sprintf("%s, attempt %d", r.Source, r.Attempt),
			"the stored assumption names another attempt or source than the journal")
	}
	// The hash is computed again from the stored texts: the stored
	// one is not trusted, and is itself compared.
	now := runmodel.AssumptionHash(r.Decision, r.Reason, r.Impact)
	if now != j.SHA256 {
		c.bad(what+" text", short12(j.SHA256), short12(now), "the stored text of the assumption does not hash to the SHA-256 its attempt's event records: it was changed after it was reported")
	} else if r.SHA256 != j.SHA256 {
		c.bad(what+" sha256", short12(j.SHA256), short12(r.SHA256), "the stored SHA-256 of the assumption disagrees with its attempt's event")
	}
	c.rowVsRuling(r, j)
}

// rowVsRuling compares a stored row's state and answer with the decision
// the journal records on it.
func (c *assumptionCheck) rowVsRuling(r runmodel.Assumption, j journalled) {
	what := "assumption " + r.ID
	rule, ruled := c.rulings[r.ID]
	switch r.State {
	case runmodel.AssumptionAccepted, runmodel.AssumptionRejected:
		want := "accept"
		if r.State == runmodel.AssumptionRejected {
			want = "reject"
		}
		switch {
		case !ruled:
			c.bad(what+" decision", "none", string(r.State), "the assumption is stored as decided and the journal records no decision on it")
		case rule.Decision != want:
			c.bad(what+" decision", rule.Decision, string(r.State), "the stored decision disagrees with the journal")
		case rule.Answer != r.Answer:
			c.bad(what+" answer", clip(rule.Answer), clip(r.Answer), "the stored answer disagrees with the journal: it was changed after it was given")
		case rule.SHA256 != j.SHA256:
			c.bad(what+" decision", short12(rule.SHA256), short12(j.SHA256), "the decision was recorded for another text than the attempt reported")
		case rule.attempt != r.Attempt:
			c.bad(what+" decision", fmt.Sprintf("attempt %d", rule.attempt), fmt.Sprintf("attempt %d", r.Attempt), "the decision names another attempt than the assumption's")
		}
	default:
		if ruled {
			c.bad(what+" decision", rule.Decision, string(r.State), "the journal records a decision the stored assumption does not show")
		}
	}
}

// unstored reports, in order, each assumption an attempt's event lists
// that is not stored.
func (c *assumptionCheck) unstored() {
	stored := map[string]bool{}
	for _, r := range c.rows {
		stored[r.ID] = true
	}
	var missing []string
	for id := range c.inJournal {
		if !stored[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	for _, id := range missing {
		c.bad("assumption "+id, "reported", "absent", "an attempt's event lists an assumption that is not stored")
	}
}

// decisionAnchors checks that a decision names the anchor of the attempt
// it decides.
func (c *assumptionCheck) decisionAnchors() {
	for n, at := range c.decidedAt {
		a, ok := c.p.attempt(c.d.Task, n)
		switch ev := c.p.Events[at]; {
		case !ok:
			c.bad(fmt.Sprintf("assumptions of attempt %d", n), "decided", "absent", "the journal decides the assumptions of an attempt that is not stored")
		case ev.Str("tree_sha256") != a.TreeSHA256:
			c.bad(fmt.Sprintf("assumptions of attempt %d", n), "tree "+short12(ev.Str("tree_sha256")), "anchor "+short12(a.TreeSHA256),
				"the decisions were recorded for another tree than the attempt's anchor")
		}
	}
}

// howSucceeded checks how the task succeeded: never by approval, and with
// the lists its deciding attempt's event must record.
func (c *assumptionCheck) howSucceeded() {
	d := c.d
	switch {
	case d.Approved:
		c.bad("assumptions", "approved by operator", "assumption approval", "a task under assumption approval is never approved; the journal records an approval")
		return
	case d.Finish < 0:
		return // reported by attemptVsEvents
	}
	fin := c.p.Events[d.Finish]
	worker, hasWorker := listedIn(fin, "assumptions")
	reviewer, hasReviewer := listedIn(fin, "review_assumptions")
	reported := append(slices.Clone(worker), reviewer...)
	if !hasWorker {
		c.bad("assumptions", "no list", "required", "the deciding attempt's event records no assumptions list for a task under assumption approval")
		return
	}
	if c.t.Review != nil && !hasReviewer {
		c.bad("assumptions", "no reviewer list", "required", "the deciding attempt's event records no assumptions list of its reviewer")
		return
	}
	if !d.Accepted {
		c.succeededAtOnce(reported)
		return
	}
	c.succeededByAcceptance(reported)
}

// succeededAtOnce checks a task that succeeded without acceptance:
// nothing was reported, nothing is stored.
func (c *assumptionCheck) succeededAtOnce(reported []listed) {
	if len(reported) > 0 {
		c.bad("assumptions", countText(len(reported))+" reported", "succeeded at once",
			"the attempt reported assumptions and the journal records its success without their acceptance")
		return
	}
	for _, r := range c.rows {
		if r.Attempt == c.d.Attempt {
			return // reported above: stored, not listed
		}
	}
	if len(c.out) > 0 {
		return
	}
	c.out = append(c.out, Item{Task: c.d.Task, What: "assumptions", Recorded: "none reported", Kind: KindOK,
		Detail: "the deciding attempt reported none; stored assumptions match the journal"})
}

// succeededByAcceptance checks that the decision of the deciding attempt
// accepts exactly what its wait lists.
func (c *assumptionCheck) succeededByAcceptance(reported []listed) {
	d := c.d
	if len(reported) == 0 {
		c.bad("assumptions", "none reported", "accepted", "the journal accepts assumptions of an attempt that reported none")
		return
	}
	at, ok := c.decidedAt[d.Attempt]
	if !ok || at > d.Event {
		c.bad("assumptions", "no decision", "accepted", "the journal accepts the assumptions of an attempt without recording the decisions")
		return
	}
	var want, got []string
	for _, l := range reported {
		want = append(want, l.ID)
	}
	for _, dec := range decidedIn(c.p.Events[at]) {
		if dec.Decision != "accept" {
			c.bad("assumption "+dec.ID, dec.Decision, "accepted", "the task succeeded by acceptance and the journal records another decision on this assumption")
		}
		got = append(got, dec.ID)
	}
	sort.Strings(want)
	sort.Strings(got)
	if !slices.Equal(want, got) {
		c.bad("assumptions", strings.Join(got, ","), strings.Join(want, ","), "the recorded decisions are not on exactly the assumptions the attempt reported")
		return
	}
	if len(c.out) > 0 {
		return
	}
	c.out = append(c.out, Item{Task: d.Task, What: "assumptions", Recorded: countText(len(want)) + " accepted", Kind: KindOK,
		Detail: "every reported assumption was accepted on the attempt's anchor; stored texts match the journal"})
}

func countText(n int) string {
	if n == 1 {
		return "1 assumption"
	}
	return fmt.Sprintf("%d assumptions", n)
}

// clip shortens an operator's text for a report line.
func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= 60 {
		return s
	}
	cut := 60
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "..."
}
