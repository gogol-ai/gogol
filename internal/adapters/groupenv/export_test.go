//go:build unix

package groupenv

// The exit codes the adapter tells apart, for the test that holds them to
// the command line's.
const (
	ExitOK      = exitOK
	ExitRefused = exitRefused
)
