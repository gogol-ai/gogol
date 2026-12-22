package engine

import (
	"context"

	"github.com/gogol-ai/gogol/internal/engine/push"
)

// pushHook is called by tests at named points of Push.
var pushHook func(stage string)

func pushAt(stage string) {
	if pushHook != nil {
		pushHook(stage)
	}
}

// Push pushes a run (package push).
func (e *Engine) Push(ctx context.Context, req push.Request) (push.Result, error) {
	return push.Run(ctx, push.Config{
		Store:     e.store,
		Repo:      e.repo,
		Forges:    e.forges,
		Tree:      e.runTree(),
		StateDir:  e.stateDir,
		Clock:     e.clock,
		Ownership: e.ownership,
		At:        pushAt,
	}, req)
}
