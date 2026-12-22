package engine

// localCollaborators are the collaborators that reach this machine, as the
// CLI names them (package adapters/local). That package imports the
// engine, so a test file of package engine cannot: localadapters_test.go,
// of package engine_test, sets this before any test runs.
var localCollaborators func() Collaborators

// testRunners are the Runners of this machine.
func testRunners() Runners { return localCollaborators().Runners }

// testEngine is an engine without a store or executors, for a test of one
// of its parts: repo is its Repository and the other collaborators are
// those of this machine, so no path of a part meets a nil one.
func testEngine(repo Repository, stateDir string) *Engine {
	c := localCollaborators()
	c.Repository = repo
	return New(nil, Executors{}, stateDir, nil, c)
}
