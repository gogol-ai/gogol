// Package gitmodel is the vocabulary of git that the engine and the git
// adapter share: the names of gogol's branches and lanes, the messages and
// trailers of the commits gogol makes, and the records git is read into
// (a checkout, a branch, a lane, a push destination). It runs nothing and
// imports no other package of gogol, so that the engine can name what it
// asks of git without depending on the code that runs git (package
// worktree).
package gitmodel

// Locks are git's lock files gogol holds in a worktree; Release removes
// those that still hold gogol's content.
type Locks interface {
	Release() error
}
