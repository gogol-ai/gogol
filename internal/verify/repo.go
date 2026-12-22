package verify

import (
	"context"
	"time"

	"github.com/gogol-ai/gogol/internal/gitmodel"
)

// Repo is what verify does with git: it reads the run's repository, and
// makes the snapshot commit and the temporary worktree it recomputes in.
// Verify reaches git only through it: Deps.Repo names one.
type Repo interface {
	RepoReader
	Worktrees
}

// RepoReader reads a repository: its work trees, commits and trees.
// MergeTree writes objects but no ref.
type RepoReader interface {
	// TopLevel is the top of the work tree containing dir; Prefix dir's
	// path below it.
	TopLevel(ctx context.Context, dir string) (string, error)
	Prefix(ctx context.Context, dir string) (string, error)
	// VerifyWorktree fails unless root is the run's worktree with branch
	// checked out; DirtyNoLock lists its uncommitted paths without taking
	// git's optional locks.
	VerifyWorktree(ctx context.Context, root, branch string) error
	DirtyNoLock(ctx context.Context, root string) ([]string, error)
	Contains(ctx context.Context, dir, sha string) bool
	ResolveCommit(ctx context.Context, dir, rev string) (string, error)
	IsAncestor(ctx context.Context, root, sha, ref string) (bool, error)
	Parents(ctx context.Context, dir, sha string) ([]string, error)
	// FirstParents lists the first-parent ancestors of tip, tip first,
	// down to but not including base.
	FirstParents(ctx context.Context, dir, tip, base string) ([]string, error)
	TreeOf(ctx context.Context, dir, sha string) (string, error)
	HeadTrailers(ctx context.Context, root, ref string) (map[string]string, error)
	Blob(ctx context.Context, dir, sha, path string) ([]byte, error)
	// DiffRaw lists the entries that differ between the trees of commits
	// a and b.
	DiffRaw(ctx context.Context, dir, a, b string) ([]gitmodel.RawChange, error)
	MergeTree(ctx context.Context, top, head, source string) (tree string, conflicts []string, err error)
}

// Worktrees makes what verify leaves in the repository: the snapshot
// commit of the run's uncommitted worktree, which moves no ref,
// and the temporary worktree of a recomputation, which it removes.
type Worktrees interface {
	Snapshot(ctx context.Context, root, tip, subdir, exclude string, msg gitmodel.CommitMessage, at time.Time, index string) (commit, tree string, paths []string, err error)
	// PruneLeftovers removes the temporary worktrees below dir that
	// earlier, killed verifies left.
	PruneLeftovers(ctx context.Context, top, dir string) error
	// AddDetached adds a worktree at path, detached at sha, with nothing
	// checked out; CheckoutClean makes it hold exactly sha; RemoveDetached
	// removes it.
	AddDetached(ctx context.Context, top, path, sha string) error
	CheckoutClean(ctx context.Context, path, sha string) error
	RemoveDetached(ctx context.Context, top, path string) error
}
