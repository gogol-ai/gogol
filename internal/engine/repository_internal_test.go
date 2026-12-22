//go:build unix

package engine

import (
	"strings"
	"testing"
)

// New chooses no collaborator: one that is missing stops it at once, by
// name, and the ones it is given are the engine's.
func TestNewNeedsEveryCollaborator(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		drop func(*Collaborators)
	}{
		{"Repository", func(c *Collaborators) { c.Repository = nil }},
		{"Forges", func(c *Collaborators) { c.Forges = nil }},
		{"Processes", func(c *Collaborators) { c.Processes = nil }},
		{"Setup", func(c *Collaborators) { c.Setup = nil }},
		{"Runners", func(c *Collaborators) { c.Runners = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := localCollaborators()
			tc.drop(&c)
			defer func() {
				if msg, _ := recover().(string); !strings.Contains(msg, "Collaborators."+tc.name) {
					t.Fatalf("New with no %s: recovered %q", tc.name, msg)
				}
			}()
			New(nil, Executors{}, t.TempDir(), nil, c)
		})
	}
	repo := &struct{ Repository }{}
	e := testEngine(repo, t.TempDir())
	if e.repo != Repository(repo) {
		t.Fatalf("repo = %T, want the one New was given", e.repo)
	}
	if e.procs != localCollaborators().Processes {
		t.Fatalf("procs = %T, want the one New was given", e.procs)
	}
}
