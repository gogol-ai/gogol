package runmodel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Assumption approval: the decisions an agent reports having
// taken on its own, stored per attempt, and the operator's decisions on
// them, which stay with the task.

// Who reported an assumption.
const (
	AssumptionWorker   = "worker"
	AssumptionReviewer = "reviewer"
)

// AssumptionState is the state of a stored assumption.
type AssumptionState string

const (
	// AssumptionOpen: its attempt waits for the operator's decision on it.
	AssumptionOpen AssumptionState = "open"
	// AssumptionAccepted and AssumptionRejected are the operator's decisions.
	AssumptionAccepted AssumptionState = "accepted"
	AssumptionRejected AssumptionState = "rejected"
	// AssumptionUndecided: the wait ended by a retry or a rejection of the
	// task, without a decision on the assumption.
	AssumptionUndecided AssumptionState = "undecided"
	// AssumptionRecord: its attempt did not reach the wait (a fail or human
	// verdict, a failed check, a review that did not pass), so it never
	// needed a decision.
	AssumptionRecord AssumptionState = "record"
)

// Decided reports whether the operator decided the assumption.
func (s AssumptionState) Decided() bool { return s == AssumptionAccepted || s == AssumptionRejected }

// Causes of a wait for a person, stored with the attempt that waits and in
// its task.needs_human event. An attempt stored before causes existed has
// none.
const (
	WaitAgent       = "agent"       // the verdict was human
	WaitNoVerdict   = "no_verdict"  // the verdict was missing or invalid
	WaitReview      = "review"      // the review asked for a person or gave no verdict
	WaitAssumptions = "assumptions" // reported assumptions need a decision
)

// Assumption is one stored assumption of an attempt.
type Assumption struct {
	RunID  string
	TaskID string
	// ID is the engine's name for it, unique within the task: "a<attempt>.<n>"
	// for the worker's n-th entry, "r<attempt>.<n>" for the reviewer's.
	ID       string
	Attempt  int
	Source   string
	Position int // 1-based, in the order reported
	Decision string
	Reason   string
	Impact   string
	// SHA256 is AssumptionHash of the three texts as they were reported.
	// Verification computes it again from the stored texts.
	SHA256 string
	State  AssumptionState
	// Answer is the operator's answer to a rejection.
	Answer    string
	DecidedAt *time.Time
}

// AssumptionID names the n-th entry (1-based) of source in attempt.
func AssumptionID(source string, attempt, n int) string {
	prefix := "a"
	if source == AssumptionReviewer {
		prefix = "r"
	}
	return fmt.Sprintf("%s%d.%d", prefix, attempt, n)
}

// AssumptionHash is the SHA-256, in hex, of the canonical JSON of an
// assumption's three texts. The journal records it for every stored
// assumption, so an edit of the stored text is found.
func AssumptionHash(decision, reason, impact string) string {
	b, _ := json.Marshal(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
		Impact   string `json:"impact"`
	}{decision, reason, impact})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// AssumptionReport is the assumptions list read from a verdict line: the
// entries, possibly none. A nil *AssumptionReport means that no valid list
// was read (none was expected, or it was missing or invalid).
type AssumptionReport struct {
	Entries []AssumptionEntry
}

// Assumptions are the report's entries as the assumptions source reported
// in attempt: named, numbered and hashed, without a run, a task or a state.
func (r AssumptionReport) Assumptions(source string, attempt int) []Assumption {
	out := make([]Assumption, 0, len(r.Entries))
	for i, e := range r.Entries {
		out = append(out, Assumption{ID: AssumptionID(source, attempt, i+1), Attempt: attempt, Source: source, Position: i + 1,
			Decision: e.Decision, Reason: e.Reason, Impact: e.Impact, SHA256: AssumptionHash(e.Decision, e.Reason, e.Impact)})
	}
	return out
}

// AssumptionEntry is one entry of a reported list.
type AssumptionEntry struct {
	Decision string
	Reason   string
	Impact   string
}

// Kinds of AssumptionsCheck.
const (
	AssumptionsMissing = "missing"       // the verdict line has no assumptions key
	AssumptionsNotList = "not_a_list"    // its value is not a JSON array
	AssumptionsTooMany = "too_many"      // more than MaxAssumptions entries
	AssumptionsEntry   = "invalid_entry" // an entry is not as required
)

// AssumptionsCheck is what the validation of a pass verdict's assumptions
// list found when it failed (class schema_unmet). It is stored
// with the attempt, apart from the result check's record, and is what the
// feedback and status state.
type AssumptionsCheck struct {
	Kind string `json:"kind"`
	// Entry is the 1-based position of the invalid entry; Field its field
	// (empty when the entry is not an object); Problem what is wrong with
	// it ("missing", "not_a_string", "empty", "too_long", "nul",
	// "not_an_object").
	Entry   int    `json:"entry,omitempty"`
	Field   string `json:"field,omitempty"`
	Problem string `json:"problem,omitempty"`
	// Count is the number of entries of a list that has too many.
	Count int `json:"count,omitempty"`
}

// Reason describes the finding in one line.
func (c AssumptionsCheck) Reason() string {
	switch c.Kind {
	case AssumptionsMissing:
		return "the verdict line reports no assumptions list (\"assumptions\": [] when there are none)"
	case AssumptionsNotList:
		return "assumptions on the verdict line is not a list"
	case AssumptionsTooMany:
		return fmt.Sprintf("the assumptions list has %d entries, more than %d", c.Count, MaxAssumptions)
	case AssumptionsEntry:
		switch c.Problem {
		case "not_an_object":
			return fmt.Sprintf("entry %d of the assumptions list is not an object", c.Entry)
		case "missing":
			return fmt.Sprintf("entry %d of the assumptions list has no %q", c.Entry, c.Field)
		case "not_a_string":
			return fmt.Sprintf("%q of entry %d of the assumptions list is not a string", c.Field, c.Entry)
		case "empty":
			return fmt.Sprintf("%q of entry %d of the assumptions list is empty", c.Field, c.Entry)
		case "too_long":
			return fmt.Sprintf("%q of entry %d of the assumptions list is longer than %d bytes", c.Field, c.Entry, MaxAssumptionField)
		case "nul":
			return fmt.Sprintf("%q of entry %d of the assumptions list holds a NUL character", c.Field, c.Entry)
		}
	}
	return "the assumptions list is invalid"
}

// Limits of a reported list.
const (
	MaxAssumptions     = 20
	MaxAssumptionField = 2000
)

// assumptionFields are the fields of an entry, in the order they are
// checked and stored.
var assumptionFields = [...]string{"decision", "reason", "impact"}

// AssumptionDecision is the operator's decision on one assumption.
type AssumptionDecision struct {
	ID     string
	Accept bool
	Answer string // of a rejection
}

// AssumptionDecisions is one task's part of the batch a resume applies: the
// decisions on the assumptions of its waiting attempt,
// the detail of the task.assumptions_decided event, and the transition the
// decisions cause. The store applies the whole batch in one transaction.
type AssumptionDecisions struct {
	Decisions []AssumptionDecision
	Decided   map[string]any
	Then      Transition
}

// DecidedState is the state a waiting task goes to by the operator's
// decisions on its assumptions: it succeeds when every one was
// accepted, and runs again otherwise.
func DecidedState(decisions []AssumptionDecision) TaskState {
	for _, d := range decisions {
		if !d.Accept {
			return Pending
		}
	}
	return Succeeded
}

// ReadAssumptions validates the "assumptions" value of a verdict line (raw
// as ParseVerdictLine returned it): a JSON array of at most MaxAssumptions
// objects, each with the non-empty strings decision, reason and impact of at most
// MaxAssumptionField bytes and without NUL. Other keys of an entry are dropped; the texts
// are stored without surrounding white space. It returns the report, or
// the first thing that is wrong.
func ReadAssumptions(raw json.RawMessage) (*AssumptionReport, *AssumptionsCheck) {
	if raw == nil {
		return nil, &AssumptionsCheck{Kind: AssumptionsMissing}
	}
	var list []json.RawMessage
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '[' || json.Unmarshal(raw, &list) != nil {
		return nil, &AssumptionsCheck{Kind: AssumptionsNotList}
	}
	if len(list) > MaxAssumptions {
		return nil, &AssumptionsCheck{Kind: AssumptionsTooMany, Count: len(list)}
	}
	rep := &AssumptionReport{Entries: []AssumptionEntry{}}
	for i, item := range list {
		bad := func(field, problem string) (*AssumptionReport, *AssumptionsCheck) {
			return nil, &AssumptionsCheck{Kind: AssumptionsEntry, Entry: i + 1, Field: field, Problem: problem}
		}
		var obj map[string]json.RawMessage
		if t := bytes.TrimSpace(item); len(t) == 0 || t[0] != '{' || json.Unmarshal(item, &obj) != nil {
			return bad("", "not_an_object")
		}
		var texts [3]string
		for j, field := range assumptionFields {
			v, ok := obj[field]
			if !ok {
				return bad(field, "missing")
			}
			var text string
			if t := bytes.TrimSpace(v); len(t) == 0 || t[0] != '"' || json.Unmarshal(v, &text) != nil {
				return bad(field, "not_a_string")
			}
			text = strings.TrimSpace(text)
			switch {
			case text == "":
				return bad(field, "empty")
			case len(text) > MaxAssumptionField:
				return bad(field, "too_long")
			case strings.ContainsRune(text, 0):
				// The text is sent to later attempts, and a prompt may be
				// an argument, which cannot carry NUL.
				return bad(field, "nul")
			}
			texts[j] = text
		}
		rep.Entries = append(rep.Entries, AssumptionEntry{Decision: texts[0], Reason: texts[1], Impact: texts[2]})
	}
	return rep, nil
}
