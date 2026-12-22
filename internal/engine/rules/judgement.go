package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// JudgementVersion is the version of the judgement document this binary
// writes and reads.
const JudgementVersion = 1

// Judgement is the sealed record of what a returned attempt's evidence was:
// everything the finish decides from, and nothing it
// decided. It is stored as written; its SHA-256 is the record_sha256 of
// its task.judged event.
type Judgement struct {
	Version int    `json:"version"`
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	// JudgedAt is the coordinator's clock when the result arrived: the
	// time decisions that depend on elapsed time are made at.
	JudgedAt time.Time `json:"judged_at"`
	// Result is the process result, without the agent's reply (its
	// verdict is in Evidence).
	Result      executor.Result `json:"result"`
	GrantUnused bool            `json:"grant_unused,omitempty"`
	Evidence    JudgedEvidence  `json:"evidence"`
	Anchor      JudgedAnchor    `json:"anchor"`
}

// JudgedEvidence is the evidence of an attempt, as the worker collected
// it; the fields of verification the finish reads.
type JudgedEvidence struct {
	Verdict           runmodel.Verdict           `json:"verdict,omitempty"`
	Reason            string                     `json:"reason,omitempty"`
	Checks            []runmodel.CheckRecord     `json:"checks,omitempty"`
	Violations        []snapshot.Violation       `json:"violations,omitempty"`
	Unmet             bool                       `json:"unmet,omitempty"`
	ResultCheck       *runmodel.ResultCheck      `json:"result_check,omitempty"`
	Outputs           *runmodel.AttemptOutputs   `json:"outputs,omitempty"`
	Review            *runmodel.ReviewRecord     `json:"review,omitempty"`
	ReviewHuman       bool                       `json:"review_human,omitempty"`
	Rollback          *runmodel.RollbackRecord   `json:"rollback,omitempty"`
	Assumptions       *runmodel.AssumptionReport `json:"assumptions,omitempty"`
	ReviewAssumptions *runmodel.AssumptionReport `json:"review_assumptions,omitempty"`
	AssumptionsCheck  *runmodel.AssumptionsCheck `json:"assumptions_check,omitempty"`
	WaitAssumptions   bool                       `json:"wait_assumptions,omitempty"`
	PreviousMissing   string                     `json:"previous_missing,omitempty"`
}

// JudgedAnchor is the attempt's anchor: the tree its evidence was given
// on and, for a commit to publish, where it goes. Commit is the prepared
// commit P (equal to Parent O when Unchanged); Root and Branch the
// worktree and branch it is published on; Lane and Generation name a
// lane's.
type JudgedAnchor struct {
	Tree       string `json:"tree,omitempty"`
	Root       string `json:"root,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Parent     string `json:"parent,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Unchanged  bool   `json:"unchanged,omitempty"`
	Lane       string `json:"lane,omitempty"`
	Generation int    `json:"generation,omitempty"`
}

// Publishes reports whether the judgement has a commit step: a prepared
// commit, or an unchanged tree on a branch.
func (a JudgedAnchor) Publishes() bool { return a.Branch != "" && a.Commit != "" }

// Seal encodes the judgement as it is stored and returns the bytes and
// their SHA-256, the record_sha256 of its event. The bytes are never
// encoded again: a reader hashes what was stored.
func (j Judgement) Seal() (record string, sum string, err error) {
	b, err := json.Marshal(j)
	if err != nil {
		return "", "", fmt.Errorf("encode the judgement of task %s attempt %d: %w", j.Task, j.Attempt, err)
	}
	return string(b), RecordSHA256(string(b)), nil
}

// RecordSHA256 is the hash of a stored judgement.
func RecordSHA256(record string) string {
	h := sha256.Sum256([]byte(record))
	return hex.EncodeToString(h[:])
}

// ParseJudgement reads a stored judgement; a version this binary does not
// know is an error.
func ParseJudgement(record string) (Judgement, error) {
	var j Judgement
	if err := json.Unmarshal([]byte(record), &j); err != nil {
		return Judgement{}, fmt.Errorf("read judgement: %w", err)
	}
	if j.Version != JudgementVersion {
		return Judgement{}, fmt.Errorf("judgement version %d is not supported (this binary reads %d)", j.Version, JudgementVersion)
	}
	return j, nil
}
