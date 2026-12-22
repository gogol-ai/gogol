package engine

// RunnerFacts is what the engine needs to know of the runner of an agent
// task or review, as frozen in its Config. The engine reads nothing else
// of a runner's definition.
type RunnerFacts struct {
	Name string
	// OwnSandbox: the runner confines itself (own_sandbox).
	OwnSandbox bool
	// LiveUsage: the runner reports usage while it runs; LiveModel: each
	// such report names its model.
	LiveUsage, LiveModel bool
	// Model is the model a cost may be estimated for: the one
	// the Config sets, and ModelPassed only when the runner can pass it.
	Model       string
	ModelPassed bool
}

// Runners reads the facts of a frozen runner. The engine's maker gives New
// one (the local adapter decodes the definition preparation stored in
// the Config, package runner).
type Runners interface {
	// Facts are those of the runner in cfg; ok is false when cfg holds no
	// runner that can be read.
	Facts(cfg map[string]string) (f RunnerFacts, ok bool)
}
