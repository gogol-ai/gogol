package runmodel

import (
	"encoding/json"
	"errors"
	"time"
)

// PushedPayload is the run.pushed event's payload.
type PushedPayload struct {
	DestinationID string         `json:"destination_id"`
	Destination   string         `json:"destination"`
	Remote        string         `json:"remote"`
	Branch        string         `json:"branch"`
	Commit        string         `json:"commit"`
	Outcome       string         `json:"outcome"`
	LandCommit    string         `json:"land_commit,omitempty"`
	LandCommitNew *bool          `json:"land_commit_new,omitempty"`
	Anchor        *PushedAnchor  `json:"anchor,omitempty"`
	Verified      PushedVerified `json:"verified"`
}

type PushedAnchor struct {
	Task       string `json:"task"`
	Attempt    int    `json:"attempt"`
	TreeSHA256 string `json:"tree_sha256"`
}

type PushedVerified struct {
	Result          string         `json:"result"`
	Counts          map[string]int `json:"counts"`
	Sandbox         string         `json:"sandbox,omitempty"`
	SandboxDisabled bool           `json:"sandbox_disabled,omitempty"`
	Event           string         `json:"event"`
}

// Pushed is a run's push as recorded.
type Pushed struct {
	DestinationID string
	Destination   string
	Remote        string
	Branch        string
	Commit        string
	Outcome       string
	LandCommit    string
	LandCommitNew bool
	Anchor        *AnchorRef // Tree, Task and Attempt; nil without one
	Verified      PushedVerification
	At            time.Time
	Hash          string // the event's chain hash
}

// PushedVerification is the verification a push rests on, as recorded.
type PushedVerification struct {
	Result          string
	Counts          map[string]int
	Sandbox         string
	SandboxDisabled bool
	// Event is the hash of its run.verified event.
	Event string
}

// ParsePushed reads a run.pushed event.
func ParsePushed(ev EventRecord) (Pushed, error) {
	var p PushedPayload
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return Pushed{}, err
	}
	if p.DestinationID == "" || p.Branch == "" || p.Commit == "" {
		return Pushed{}, errors.New("run.pushed: destination, branch or commit missing")
	}
	out := Pushed{DestinationID: p.DestinationID, Destination: p.Destination, Remote: p.Remote, Branch: p.Branch, Commit: p.Commit,
		Outcome: p.Outcome, LandCommit: p.LandCommit, LandCommitNew: p.LandCommitNew != nil && *p.LandCommitNew, At: ev.At, Hash: ev.Hash,
		Verified: PushedVerification{Result: p.Verified.Result, Counts: p.Verified.Counts, Sandbox: p.Verified.Sandbox,
			SandboxDisabled: p.Verified.SandboxDisabled, Event: p.Verified.Event}}
	if a := p.Anchor; a != nil {
		out.Anchor = &AnchorRef{Task: a.Task, Attempt: a.Attempt, Tree: a.TreeSHA256}
	}
	return out, nil
}

// Pushes lists a run's recorded pushes, the last event of each
// (destination, branch), in the order of those events.
func Pushes(evs []EventRecord) []Pushed {
	last := map[[2]string]int{}
	var all []Pushed
	for _, ev := range evs {
		if ev.Type != EventPushed {
			continue
		}
		p, err := ParsePushed(ev)
		if err != nil {
			continue
		}
		k := [2]string{p.DestinationID, p.Branch}
		if i, ok := last[k]; ok {
			all[i] = Pushed{} // superseded
		}
		last[k] = len(all)
		all = append(all, p)
	}
	var out []Pushed
	for _, p := range all {
		if p.DestinationID != "" {
			out = append(out, p)
		}
	}
	return out
}
