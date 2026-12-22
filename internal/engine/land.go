package engine

import (
	"context"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/hook"
)

// landHook is called by tests at named points of Land.
var landHook func(stage string)

func landAt(stage string) {
	if landHook != nil {
		landHook(stage)
	}
	hook.AtMember("land:" + stage)
}

// Land lands a run (package land).
func (e *Engine) Land(ctx context.Context, req land.Request) (land.Result, error) {
	return land.Run(ctx, land.Config{
		Store:     e.store,
		Repo:      e.repo,
		Tree:      e.runTree(),
		StateDir:  e.stateDir,
		Clock:     e.clock,
		Ownership: e.ownership,
		At:        landAt,
	}, req)
}
