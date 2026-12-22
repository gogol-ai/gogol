package runmodel

import (
	"encoding/json"
	"errors"
	"time"
)

// PullRequest is a run's pull request as recorded.
type PullRequest struct {
	DestinationID string
	Branch        string
	Forge         string
	Repository    string
	Number        int
	URL           string
	Base          string
	HeadCommit    string
	Draft         bool
	Outcome       string
	PushedEvent   string // the hash of the run.pushed event it follows
	At            time.Time
	Hash          string
}

// PullRequestPayload is the run.pr_opened event's payload.
type PullRequestPayload struct {
	DestinationID string `json:"destination_id"`
	Branch        string `json:"branch"`
	Forge         string `json:"forge"`
	Repository    string `json:"repository"`
	Number        int    `json:"number"`
	URL           string `json:"url"`
	Base          string `json:"base"`
	HeadCommit    string `json:"head_commit"`
	Draft         bool   `json:"draft"`
	Outcome       string `json:"outcome"`
	PushedEvent   string `json:"pushed_event"`
}

// ParsePullRequest reads a run.pr_opened event.
func ParsePullRequest(ev EventRecord) (PullRequest, error) {
	var p PullRequestPayload
	if err := json.Unmarshal([]byte(ev.Payload), &p); err != nil {
		return PullRequest{}, err
	}
	if p.DestinationID == "" || p.Branch == "" || p.Number == 0 {
		return PullRequest{}, errors.New("run.pr_opened: destination, branch or number missing")
	}
	return PullRequest{DestinationID: p.DestinationID, Branch: p.Branch, Forge: p.Forge, Repository: p.Repository, Number: p.Number,
		URL: p.URL, Base: p.Base, HeadCommit: p.HeadCommit, Draft: p.Draft, Outcome: p.Outcome, PushedEvent: p.PushedEvent,
		At: ev.At, Hash: ev.Hash}, nil
}

// PullRequests lists a run's recorded pull requests, the last event of
// each (destination, branch), in the order of those events.
func PullRequests(evs []EventRecord) []PullRequest {
	last := map[[2]string]int{}
	var all []PullRequest
	for _, ev := range evs {
		if ev.Type != EventPROpened {
			continue
		}
		p, err := ParsePullRequest(ev)
		if err != nil {
			continue
		}
		k := [2]string{p.DestinationID, p.Branch}
		if i, ok := last[k]; ok {
			all[i] = PullRequest{}
		}
		last[k] = len(all)
		all = append(all, p)
	}
	var out []PullRequest
	for _, p := range all {
		if p.DestinationID != "" {
			out = append(out, p)
		}
	}
	return out
}
