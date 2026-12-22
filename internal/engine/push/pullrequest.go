package push

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Refusal kinds of the hosting service.
const (
	KindForgeUnknown     = "forge_unknown"
	KindForgeUnavailable = "forge_unavailable"
	KindForgeRepository  = "forge_repository"
)

// Outcomes of the pull-request step, as recorded.
const (
	PROutcomeCreated     = "created"
	PROutcomeAlreadyOpen = "already_open"
)

// PRRequest asks a push to open a pull request.
type PRRequest struct {
	// Forge names the hosting service; "" chooses it by the push URL's host.
	Forge string
	// Base is the base branch; "" for the repository's default branch.
	Base  string
	Draft bool
	// Body builds the description from the push's record.
	Body func(ctx context.Context, p runmodel.Pushed) ([]byte, error)
}

// PRFailure is a failure of the pull-request step after the push was
// recorded (exit code 1): the push stays recorded and no pull request was.
type PRFailure struct{ Err error }

func (f *PRFailure) Error() string { return f.Err.Error() }
func (f *PRFailure) Unwrap() error { return f.Err }

func prFailure(format string, a ...any) error {
	return &PRFailure{Err: fmt.Errorf(format, a...)}
}

// lastPR is the last recorded pull request from the branch at the
// destination.
func (p *pusher) lastPR() (runmodel.PullRequest, bool, error) {
	id, branch := p.dest.ID, p.res.Branch
	evs, err := p.store.Events(p.ctx, p.run.ID)
	if err != nil {
		return runmodel.PullRequest{}, false, err
	}
	for _, pr := range runmodel.PullRequests(evs) {
		if pr.DestinationID == id && pr.Branch == branch {
			return pr, true, nil
		}
	}
	return runmodel.PullRequest{}, false, nil
}

// pullMismatch says how a pull request the service reports, opened or
// found open, differs from the one asked for, "" if it does not. It is
// checked before anything is recorded, whatever forge reported it.
func pullMismatch(pl forge.Pull, branch, base string) string {
	switch {
	case pl.Number <= 0:
		return "it reported no number"
	case pl.URL == "":
		return "it reported no URL"
	case pl.Head != branch:
		return fmt.Sprintf("it is from %s, not %s", nonEmpty(pl.Head, "no branch"), branch)
	case base != "" && pl.Base != base:
		return fmt.Sprintf("it is into %s, not %s", nonEmpty(pl.Base, "no branch"), base)
	}
	return ""
}

// forgeProblem is why the hosting service cannot be used: a refusal
// before anything is published, a PRFailure after.
type forgeProblem struct{ kind, msg string }

// prepareForge chooses the hosting service, checks its client, maps the
// push URL to a repository, and checks that the client is signed in and
// can see that repository.
func (p *pusher) prepareForge() (forge.Forge, forge.Repo, *forgeProblem) {
	ctx, pr, dest := p.ctx, p.req.PR, p.dest
	known := strings.Join(p.forges.Names(), ", ")
	var f forge.Forge
	if pr.Forge != "" {
		var ok bool
		if f, ok = p.forges.Lookup(pr.Forge); !ok {
			return nil, forge.Repo{}, &forgeProblem{KindForgeUnknown, fmt.Sprintf("--forge %s: no such hosting service (known: %s)", pr.Forge, known)}
		}
	} else {
		host, _, ok := forge.SplitURL(dest.URL)
		if !ok {
			return nil, forge.Repo{}, &forgeProblem{KindForgeUnknown, fmt.Sprintf("--open-pr: %s is not on a hosting service", dest.Display)}
		}
		if f, ok = p.forges.ForHost(host); !ok {
			return nil, forge.Repo{}, &forgeProblem{KindForgeUnknown, fmt.Sprintf("--open-pr: no hosting service is known for %s (known: %s); for a self-hosted instance name it with --forge",
				host, known)}
		}
	}
	if err := f.Client(); err != nil {
		return nil, forge.Repo{}, &forgeProblem{KindForgeUnavailable, fmt.Sprintf("--open-pr needs the %s client: %v", f.Name(), err)}
	}
	repo, err := f.Repository(dest.URL)
	if err != nil {
		return nil, forge.Repo{}, &forgeProblem{KindForgeRepository, fmt.Sprintf("--open-pr: %s is not a %s repository (%v)", dest.Display, f.Name(), err)}
	}
	if err := f.Ready(ctx, repo); err != nil {
		return nil, forge.Repo{}, &forgeProblem{KindForgeUnavailable, fmt.Sprintf("--open-pr: %v", err)}
	}
	return f, repo, nil
}

// openPR is the pull-request step: the open pull request from
// the branch at the pushed commit, or a new one from the branch while it is
// at that commit; then run.pr_opened. A pull request whose head is not the
// pushed commit is never recorded.
func (p *pusher) openPR(pushed runmodel.Pushed) error {
	ctx, run, req, res, f, repo := p.ctx, p.run, p.req, &p.res, p.fg, p.repo
	pulls, err := f.OpenPulls(ctx, repo, res.Branch)
	if err != nil {
		return prFailure("%v", err)
	}
	var pick forge.Pull
	outcome := PROutcomeCreated
	if len(pulls) > 0 {
		var fit []forge.Pull
		var others []string
		for _, pl := range pulls {
			if pl.Head == res.Branch && pl.HeadCommit == pushed.Commit && (req.PR.Base == "" || pl.Base == req.PR.Base) {
				fit = append(fit, pl)
				continue
			}
			others = append(others, fmt.Sprintf("#%d into %s at %s", pl.Number, pl.Base, shortSHA(pl.HeadCommit)))
		}
		if len(fit) > 1 {
			// Which one the service lists first is no reason to record it.
			var names []string
			for _, pl := range fit {
				names = append(names, fmt.Sprintf("#%d into %s", pl.Number, pl.Base))
			}
			return prFailure("%s has %d open pull requests from %s at the pushed commit (%s); name the one to record with --base",
				repo, len(fit), res.Branch, strings.Join(names, ", "))
		}
		found := len(fit) == 1
		if found {
			pick = fit[0]
			if bad := pullMismatch(pick, res.Branch, req.PR.Base); bad != "" {
				return prFailure("%s lists an open pull request (#%d, %s) from %s at the pushed commit, but %s; it is not recorded",
					f.Name(), pick.Number, nonEmpty(pick.URL, "no URL"), res.Branch, bad)
			}
		}
		if !found {
			want := "the pushed commit " + shortSHA(pushed.Commit)
			if req.PR.Base != "" {
				want += " into " + req.PR.Base
			}
			return prFailure("%s already has an open pull request from %s (%s), not at %s; gogol does not change a pull request",
				repo, res.Branch, strings.Join(others, ", "), want)
		}
		outcome = PROutcomeAlreadyOpen
	} else {
		if req.PR.Body == nil {
			return prFailure("no description builder is configured")
		}
		// The remote branch now, not as the push left it: the record of the
		// push says nothing about the branch today.
		sha, ok, err := p.remoteHead(ctx)
		switch {
		case err != nil:
			return prFailure("read %s at %s: %v; no pull request was opened", res.Branch, pushed.Destination, err)
		case !ok:
			return prFailure("the branch %s no longer exists at %s; no pull request was opened", res.Branch, pushed.Destination)
		case sha != pushed.Commit:
			return prFailure("the branch %s at %s is now at %s, not at the pushed and verified commit %s; no pull request was opened",
				res.Branch, pushed.Destination, shortSHA(sha), shortSHA(pushed.Commit))
		}
		body, err := req.PR.Body(ctx, pushed)
		if err != nil {
			return prFailure("the description cannot be built: %v", err)
		}
		pick, err = f.Create(ctx, forge.Request{Repo: repo, Head: res.Branch, Base: req.PR.Base, Title: "gogol run " + run.ID, Body: body, Draft: req.PR.Draft})
		if err != nil {
			return prFailure("%v", err)
		}
		// What the service reports is checked before it is recorded: a commit
		// alone does not tell one pull request from another.
		if bad := pullMismatch(pick, res.Branch, req.PR.Base); bad != "" {
			return prFailure("%s opened a pull request (#%d, %s), but %s; it is not recorded, and gogol does not change or close it",
				f.Name(), pick.Number, nonEmpty(pick.URL, "no URL"), bad)
		}
		if pick.HeadCommit != pushed.Commit {
			return prFailure("pull request #%d (%s) was opened, but its head is %s, not the pushed and verified commit %s: the branch moved; it is not recorded, and gogol does not change or close it",
				pick.Number, pick.URL, shortSHA(pick.HeadCommit), shortSHA(pushed.Commit))
		}
	}
	pr := runmodel.PullRequestPayload{DestinationID: pushed.DestinationID, Branch: pushed.Branch, Forge: f.Name(), Repository: repo.String(), Number: pick.Number,
		URL: pick.URL, Base: pick.Base, HeadCommit: pick.HeadCommit, Draft: pick.Draft, Outcome: outcome, PushedEvent: pushed.Hash}
	b, err := json.Marshal(pr)
	if err != nil {
		return err
	}
	var detail map[string]any
	if err := json.Unmarshal(b, &detail); err != nil {
		return err
	}
	if err := p.store.AppendRunEvent(context.WithoutCancel(ctx), run.ID, runmodel.EventPROpened, detail, p.clock.Now()); err != nil {
		return prFailure("pull request #%d (%s) is open but not recorded (%v)", pick.Number, pick.URL, err)
	}
	rec, ok, err := p.lastPR()
	if err != nil || !ok {
		rec = runmodel.PullRequest{DestinationID: pr.DestinationID, Branch: pr.Branch, Forge: pr.Forge, Repository: pr.Repository, Number: pr.Number,
			URL: pr.URL, Base: pr.Base, HeadCommit: pr.HeadCommit, Draft: pr.Draft, Outcome: pr.Outcome, PushedEvent: pr.PushedEvent}
	}
	res.PR = &rec
	return nil
}
