//go:build unix

package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ResumeRequest is the body of POST /api/v1/runs/{id}/resume: the decisions
// gogol resume takes, as status --json offers them. It has
// no key for --kill-orphans, which signals processes rather than decides.
type ResumeRequest struct {
	ExpectedJournalHead string                `json:"expected_journal_head"`
	Approve             []string              `json:"approve,omitempty"`
	Reject              []string              `json:"reject,omitempty"`
	Retry               []string              `json:"retry,omitempty"`
	Fail                []string              `json:"fail,omitempty"`
	AcceptChanges       []string              `json:"accept_changes,omitempty"`
	Reason              string                `json:"reason,omitempty"`
	AssumptionDecisions []AssumptionDecisions `json:"assumption_decisions,omitempty"`
	MaxSpendUSD         *float64              `json:"max_spend_usd,omitempty"`
	MaxAgentRuns        *int                  `json:"max_agent_runs,omitempty"`
}

// AssumptionDecisions decide the open assumptions of one task's attempt, as
// an --assumption-decisions file does.
type AssumptionDecisions struct {
	Task      string               `json:"task"`
	Attempt   int                  `json:"attempt"`
	Decisions []AssumptionDecision `json:"decisions"`
}

// AssumptionDecision accepts or rejects one assumption; a rejection gives
// the answer.
type AssumptionDecision struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
	Answer   string `json:"answer,omitempty"`
}

const (
	maxReason     = 4 << 10
	maxAnswer     = 4 << 10
	maxIDsPerList = 256
)

var hexHead = regexp.MustCompile(`^[0-9a-f]{64}$`)

// requestError is a request refused before anything is started: 400 with
// its code.
type requestError struct{ code, msg string }

func (e *requestError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &requestError{"bad_request", fmt.Sprintf(format, args...)}
}

// DecodeResumeRequest reads and checks a request body: one JSON object with
// known keys only, identifiers gogol could have made, a reason of valid
// UTF-8 without NUL and at most 4 KiB, a 64-hex journal head, and at least
// one decision.
func DecodeResumeRequest(body io.Reader) (ResumeRequest, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return ResumeRequest{}, badRequest("the body is over %d bytes", maxBody)
		}
		return ResumeRequest{}, badRequest("read the body: %v", err)
	}
	// Before decoding, which would replace a bad sequence with U+FFFD and
	// let it through.
	if !utf8.Valid(data) {
		return ResumeRequest{}, badRequest("the body is not valid UTF-8")
	}
	// Named before the strict decoding refuses it as an unknown key, so the
	// answer says why it is not offered.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err == nil {
		if _, ok := keys["kill_orphans"]; ok {
			return ResumeRequest{}, badRequest("kill_orphans is not offered: stopping processes is not a decision; run gogol resume --kill-orphans in a terminal")
		}
	}
	if err := checkKeys(data); err != nil {
		return ResumeRequest{}, err
	}
	var req ResumeRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return ResumeRequest{}, badRequest("the body is not a decision: %v", err)
	}
	// Nothing but space after the object: More() would let a stray `}` or
	// `]` through.
	if _, err := dec.Token(); err != io.EOF {
		return ResumeRequest{}, badRequest("the body holds more than one JSON value")
	}
	err = req.check() // before req is copied: it normalizes req
	return req, err
}

func (r *ResumeRequest) check() error {
	r.ExpectedJournalHead = strings.ToLower(r.ExpectedJournalHead)
	if !hexHead.MatchString(r.ExpectedJournalHead) {
		return badRequest("expected_journal_head is required: the 64-digit journal head of the state the decision was taken on")
	}
	n := 0
	for _, l := range []struct {
		key string
		ids []string
	}{{"approve", r.Approve}, {"reject", r.Reject}, {"retry", r.Retry}, {"fail", r.Fail}, {"accept_changes", r.AcceptChanges}} {
		if len(l.ids) > maxIDsPerList {
			return badRequest("%s: at most %d tasks", l.key, maxIDsPerList)
		}
		for _, id := range l.ids {
			if !ValidID(id) {
				return badRequest("%s: %q is not a task id", l.key, id)
			}
		}
		if l.key != "accept_changes" {
			n += len(l.ids)
		}
	}
	if !utf8.ValidString(r.Reason) || strings.ContainsRune(r.Reason, 0) || len(r.Reason) > maxReason {
		return badRequest("reason must be valid UTF-8 without NUL, at most %d bytes", maxReason)
	}
	if len(r.AssumptionDecisions) > maxIDsPerList {
		return badRequest("assumption_decisions: at most %d tasks", maxIDsPerList)
	}
	for i, a := range r.AssumptionDecisions {
		at := fmt.Sprintf("assumption_decisions[%d]", i)
		if !ValidID(a.Task) {
			return badRequest("%s: %q is not a task id", at, a.Task)
		}
		if a.Attempt < 1 {
			return badRequest("%s: attempt must be 1 or more", at)
		}
		if len(a.Decisions) == 0 || len(a.Decisions) > maxIDsPerList {
			return badRequest("%s: one decision for every open assumption, at most %d", at, maxIDsPerList)
		}
		for j, d := range a.Decisions {
			if !ValidID(d.ID) {
				return badRequest("%s.decisions[%d]: %q is not an assumption id", at, j, d.ID)
			}
			if d.Decision != "accept" && d.Decision != "reject" {
				return badRequest("%s.decisions[%d]: decision must be \"accept\" or \"reject\"", at, j)
			}
			if !utf8.ValidString(d.Answer) || strings.ContainsRune(d.Answer, 0) || len(d.Answer) > maxAnswer {
				return badRequest("%s.decisions[%d]: answer must be valid UTF-8 without NUL, at most %d bytes", at, j, maxAnswer)
			}
		}
		n++
	}
	if v := r.MaxSpendUSD; v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0) {
		return badRequest("max_spend_usd must be a positive amount in USD")
	}
	if v := r.MaxAgentRuns; v != nil && *v < 1 {
		return badRequest("max_agent_runs must be 1 or more")
	}
	if r.MaxSpendUSD != nil || r.MaxAgentRuns != nil {
		n++
	}
	if n == 0 {
		return badRequest("no decision: give approve, reject, retry, fail, assumption_decisions or a budget")
	}
	return nil
}

// canonical is the request as it is hashed for the idempotency check: the
// decoded value encoded again, so that spacing and key order do not make
// two equal requests differ.
func (r ResumeRequest) canonical() []byte {
	b, _ := json.Marshal(r)
	return b
}

// ResumeArgs is the argument list of the gogol resume that applies r to run
// runID, after the program name: every value is one argument, in the
// --flag=value form, so none can be read as a flag. Assumption decisions
// name the files AssumptionFiles writes into opDir.
func ResumeArgs(runID, stateDir, opDir string, r ResumeRequest) []string {
	args := []string{"resume", runID, "--state-dir=" + stateDir,
		"--expect-head=" + r.ExpectedJournalHead, "--ack-file=" + filepath.Join(opDir, ackName)}
	for _, l := range []struct {
		flag string
		ids  []string
	}{{"retry", r.Retry}, {"fail", r.Fail}, {"approve", r.Approve}, {"reject", r.Reject}, {"accept-changes", r.AcceptChanges}} {
		for _, id := range l.ids {
			args = append(args, "--"+l.flag+"="+id)
		}
	}
	for i := range r.AssumptionDecisions {
		args = append(args, "--assumption-decisions="+filepath.Join(opDir, assumptionFile(i)))
	}
	if r.MaxSpendUSD != nil {
		args = append(args, "--max-spend-usd="+strconv.FormatFloat(*r.MaxSpendUSD, 'f', -1, 64))
	}
	if r.MaxAgentRuns != nil {
		args = append(args, "--max-agent-runs="+strconv.Itoa(*r.MaxAgentRuns))
	}
	if r.Reason != "" {
		args = append(args, "--reason="+r.Reason)
	}
	return args
}

func assumptionFile(i int) string { return fmt.Sprintf("assumptions-%d.yaml", i+1) }

// writeAssumptionFiles writes each assumption decision as the YAML file
// gogol resume --assumption-decisions reads, readable by its owner only.
func writeAssumptionFiles(opDir string, r ResumeRequest) error {
	type item struct {
		ID       string `yaml:"id"`
		Decision string `yaml:"decision"`
		Answer   string `yaml:"answer,omitempty"`
	}
	for i, a := range r.AssumptionDecisions {
		f := struct {
			Task      string `yaml:"task"`
			Attempt   int    `yaml:"attempt"`
			Decisions []item `yaml:"decisions"`
		}{Task: a.Task, Attempt: a.Attempt}
		for _, d := range a.Decisions {
			f.Decisions = append(f.Decisions, item{ID: d.ID, Decision: d.Decision, Answer: d.Answer})
		}
		b, err := yaml.Marshal(f)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(opDir, assumptionFile(i)), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// requestKeys are the keys of a request, at any depth, as they are
// spelled: encoding/json would also match them in another case.
var requestKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, v := range []any{ResumeRequest{}, AssumptionDecisions{}, AssumptionDecision{}} {
		t := reflect.TypeOf(v)
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			keys[name] = true
		}
	}
	return keys
}()

// checkKeys refuses what encoding/json would let through silently: a key
// given twice in one object (the last one would win) and a key spelled in
// another case. Which key belongs where is left to the strict decoding,
// and a syntax error too.
func checkKeys(data []byte) error {
	type frame struct {
		object bool
		atKey  bool // in an object, the next string is a key
		keys   map[string]bool
	}
	var stack []frame
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil // the end, or a syntax error the decoding reports
		}
		var top *frame
		if len(stack) > 0 {
			top = &stack[len(stack)-1]
		}
		switch tok {
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
			continue
		}
		if top != nil && top.object && top.atKey {
			k := tok.(string)
			if top.keys[k] {
				return badRequest("the body gives the key %q twice in one object", k)
			}
			if !requestKeys[k] {
				return badRequest("%q is not a key of a decision (keys are lower case, as documented)", k)
			}
			top.keys[k] = true
			top.atKey = false
			continue
		}
		// A value: its object, if any, expects a key next.
		if top != nil && top.object {
			top.atKey = true
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, frame{object: true, atKey: true, keys: map[string]bool{}})
		case json.Delim('['):
			stack = append(stack, frame{})
		}
	}
}
