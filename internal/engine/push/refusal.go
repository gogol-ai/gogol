package push

import (
	"errors"
	"fmt"

	"github.com/gogol-ai/gogol/internal/engine/runtree"
	"github.com/gogol-ai/gogol/internal/gitmodel"
)

// ErrRefused wraps every refusal of a push: nothing was committed or
// sent (exit code 2).
var ErrRefused = errors.New("push refused")

// Kinds of Refusal.
const (
	KindJournal             = "journal"
	KindJournalHead         = "journal_head"
	KindRepository          = "repository"
	KindRemoteUnknown       = gitmodel.DestRemoteUnknown
	KindRemoteURLs          = gitmodel.DestRemoteURLs
	KindRemoteMirror        = gitmodel.DestRemoteMirror
	KindRemoteShadowed      = gitmodel.DestRemoteShadowed
	KindRemoteRewritten     = gitmodel.DestRemoteRewritten
	KindRemoteSelf          = gitmodel.DestRemoteSelf
	KindGitVersion          = "git_version"
	KindBranchInvalid       = "branch_invalid"
	KindRunStatus           = runtree.RunStatus
	KindRunOwned            = "run_owned"
	KindNoWorktree          = runtree.NoWorktree
	KindWorktreeInvalid     = runtree.WorktreeInvalid
	KindReplayed            = "replayed"
	KindTreeChanged         = runtree.TreeChanged
	KindNoAnchor            = runtree.NoAnchor
	KindRemoteBranch        = "remote_branch"
	KindUnverified          = "unverified"
	KindVerifyUnavailable   = "verify_unavailable"
	KindChangedDuringVerify = "changed_during_verify"
	KindInterrupted         = "interrupted"
)

// Refusal is a typed refusal of a push.
type Refusal struct {
	Kind string
	Msg  string
}

func (r *Refusal) Error() string { return r.Msg }
func (r *Refusal) Unwrap() error { return ErrRefused }

func refuse(kind, format string, a ...any) error {
	return &Refusal{Kind: kind, Msg: fmt.Sprintf(format, a...)}
}

// pushAgain is the command to run again.
func pushAgain(req Request) string {
	s := "gogol push " + req.RunID + " --remote " + req.Remote
	if req.Branch != "" {
		s += " --branch " + req.Branch
	}
	if req.PR != nil {
		s += " --open-pr"
	}
	return s
}

// treeRefusal refuses a tree that differs from the final anchor, or a run
// without one.
func (p *pusher) treeRefusal(cmp runtree.Comparison) error {
	kind, what := p.tree.ChangeRefusal(p.run, cmp)
	return refuse(kind, "%sNothing was verified or pushed. gogol pushes only the tree the run's evidence judged; to publish this tree without gogol's record: git push", what)
}

// remoteBranchRefusal: the destination has the branch at another commit,
// or at all when leftovers are to be committed.
func (p *pusher) remoteBranchRefusal(there, ours string, leftovers bool) error {
	res, dest := p.res, p.dest
	what := "the run's commit " + ours
	if leftovers {
		what = "a new land commit of the run's leftovers"
	}
	return refuse(KindRemoteBranch, "%s already has a branch %s at %s, and gogol pushes %s; gogol never updates a remote branch: nothing was committed or pushed. "+
		"Choose another name with --branch, or delete the remote branch yourself",
		res.Remote+" ("+dest.Display+")", res.Branch, there, what)
}
