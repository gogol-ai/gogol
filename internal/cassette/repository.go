package cassette

import (
	"context"

	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// Repository is what an export reads of git and of the run's trees: the
// objects of the run's commits, the live worktree and the records gogol
// saved of it. The package runs no git and scans no tree itself; who calls
// Export names the implementation.
type Repository interface {
	Commits
	Links
	// TopLevel is the top of the work tree dir is in.
	TopLevel(ctx context.Context, dir string) (string, error)
	// TreeFiles lists the files of commit below prefix, by path.
	TreeFiles(ctx context.Context, dir, commit, prefix string) (map[string]gitmodel.TreeFile, error)
	// ReadBlobs calls fn with the content of each blob.
	ReadBlobs(ctx context.Context, dir string, ids []string, fn func(id string, data []byte) error) error
	// Scan records the working tree at workDir.
	Scan(ctx context.Context, workDir, stateDir string) (*snapshot.Snapshot, error)
	// LoadSnapshot reads a saved record of a tree; LoadSnapshotDir the
	// one of a snapshot directory.
	LoadSnapshot(path string) (*snapshot.Snapshot, error)
	LoadSnapshotDir(dir string) (*snapshot.Snapshot, error)
}

// Commits resolves revisions, for the tree a recorded commit holds.
type Commits interface {
	RevParse(ctx context.Context, dir, rev string) (string, error)
}

// Links tells whether a path can be written where it seems to be:
// LinkedParent returns the first parent of p below workDir that is a
// symbolic link or a file, "" when every parent is a real directory.
type Links interface {
	LinkedParent(workDir, p string) (string, error)
}
