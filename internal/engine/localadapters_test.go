package engine_test

import (
	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/forge"
)

// The engine's own test files reach this machine's collaborators through
// what this sets: package adapters/local imports the engine, so only a
// test file of package engine_test can import it.
func init() { engine.SetLocalCollaborators(localCollaborators) }

// localCollaborators are this machine's, with no hosting service: a test
// that needs one gives its engine its own (UseForges).
func localCollaborators() engine.Collaborators { return local.Collaborators(forge.NewRegistry()) }
