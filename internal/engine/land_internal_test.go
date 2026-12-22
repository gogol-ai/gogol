//go:build unix

package engine

import (
	"testing"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The tree an operator accepted replaces the judged one only for an
// approval: another decision's attempt keeps its own tree whatever its
// record names.
func TestFinalAnchorOfAcceptedTree(t *testing.T) {
	t.Parallel()
	atts := map[string][]runmodel.AttemptRecord{"a": {{N: 1, TreeSHA256: "judged", ApprovedTreeSHA256: "accepted"}}}
	for typ, want := range map[string]string{
		"task.approved":             "accepted",
		"task.assumptions_accepted": "judged",
		"task.succeeded":            "judged",
		"task.needs_human":          "judged",
	} {
		evs := []runmodel.EventRecord{{TaskID: "a", Type: "task.needs_human", Payload: `{"attempt":1}`}, {TaskID: "a", Type: typ, Payload: `{}`}}
		if typ == "task.succeeded" || typ == "task.needs_human" {
			evs = evs[1:]
			evs[0].Payload = `{"attempt":1}`
		}
		if ref := runmodel.FinalAnchorOf(evs, atts); ref == nil || ref.Tree != want {
			t.Errorf("%s: anchor %+v, want tree %s", typ, ref, want)
		}
	}
}
