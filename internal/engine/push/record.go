package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// pushedDetail builds the run.pushed payload; a verification without an
// event hash is refused.
func pushedDetail(p runmodel.PushedPayload) (map[string]any, error) {
	if p.Verified.Event == "" {
		return nil, errors.New("run.pushed: the verification's event is not named")
	}
	if p.DestinationID == "" || p.Commit == "" || p.Branch == "" || p.Outcome == "" {
		return nil, errors.New("run.pushed: destination, branch, commit and outcome are required")
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var detail map[string]any
	err = json.Unmarshal(b, &detail)
	return detail, err
}

// lastPush is the last recorded push of the branch to the destination.
func (p *pusher) lastPush() (runmodel.Pushed, bool, error) {
	id, branch := p.dest.ID, p.res.Branch
	evs, err := p.store.Events(p.ctx, p.run.ID)
	if err != nil {
		return runmodel.Pushed{}, false, err
	}
	for _, pushed := range runmodel.Pushes(evs) {
		if pushed.DestinationID == id && pushed.Branch == branch {
			return pushed, true, nil
		}
	}
	return runmodel.Pushed{}, false, nil
}

// record appends run.pushed (step 13); a failure says the run was pushed
// but not recorded.
func (p *pusher) record() error {
	p.at("before-record")
	req, res, anchor, v := p.req, p.res, p.anchor, p.verdict
	pl := runmodel.PushedPayload{DestinationID: res.Destination.ID, Destination: res.Destination.Display, Remote: res.Remote, Branch: res.Branch,
		Commit: res.Commit, Outcome: res.Outcome, LandCommit: res.LandCommit,
		Verified: runmodel.PushedVerified{Result: v.Result, Counts: v.Counts, Sandbox: v.Sandbox, SandboxDisabled: v.SandboxDisabled, Event: v.EventHash}}
	if res.LandCommit != "" {
		pl.LandCommitNew = &res.LandCommitNew
	}
	if anchor != nil {
		pl.Anchor = &runmodel.PushedAnchor{Task: anchor.Task, Attempt: anchor.Attempt, TreeSHA256: anchor.Tree}
	}
	detail, err := pushedDetail(pl)
	if err == nil {
		err = p.store.AppendRunEvent(context.WithoutCancel(p.ctx), p.run.ID, runmodel.EventPushed, detail, p.clock.Now())
	}
	if err != nil {
		return fmt.Errorf("pushed to %s %s at %s but not recorded (%v); run the same command again: %s",
			res.Remote, res.Branch, shortSHA(res.Commit), err, pushAgain(req))
	}
	return nil
}
