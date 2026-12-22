//go:build unix

package verify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// checkJournal is step 3: the chain, and the saved head.
func (v *verifier) checkJournal() {
	r := journal.Verify(v.p.Entries)
	v.journalOK = true
	line := ""
	switch {
	case r.Break != nil:
		v.journalOK = false
		line = "broken at " + r.Break.String()
		v.rep.Add(Item{What: "journal", Kind: KindMismatch, Detail: "broken at " + r.Break.String(), Contrib: Mismatch, Count: CountRecord})
	case r.Unchained():
		line = fmt.Sprintf("not chained, %d events (recorded before journal chaining)", r.Total)
		v.rep.Add(Item{What: "journal", Kind: KindCannotVerify, Detail: "no event is chained; the records are cross-checked against unchained events",
			Contrib: Unverifiable})
	default:
		v.journalHead = r.Head
		line = fmt.Sprintf("ok, %d events, head %s", r.Total, r.Head)
	}
	switch {
	case v.req.ExpectHead != "":
		pos, found := r.Find(v.req.ExpectHead)
		switch {
		case !found:
			v.journalOK = false
			line += " (saved head not found)"
			v.rep.Add(Item{What: "journal", Recorded: short12(v.req.ExpectHead), Kind: KindMismatch,
				Detail:  "saved head not found in the journal: it was rewritten or truncated after the head was saved",
				Contrib: Mismatch, Count: CountRecord})
		case pos == r.Total:
			v.expectMatched = true
			line += " (saved head matches)"
		default:
			v.expectMatched = true
			line += fmt.Sprintf(" (saved head is event %d of %d)", pos, r.Total)
		}
	case r.Break == nil:
		v.rep.Note("no saved head given (--expect-head): a consistent rewrite of the whole state would not be detected by the journal check")
	}
	v.rep.Header = append(v.rep.Header, "Journal:   "+line)
}

// created is the run.created event's payload.
func (v *verifier) created() Event {
	for _, e := range v.p.Events {
		if e.Type == "run.created" {
			return e
		}
	}
	return Event{P: map[string]any{}}
}

// resolveSource is step 4: --workflow, else the recorded file
// in the base commit, else a refusal.
func (v *verifier) resolveSource(ctx context.Context) error {
	wt := v.run.Worktree
	if wt != nil || v.req.At != "" {
		top, err := v.git.TopLevel(ctx, v.req.Dir)
		if err != nil {
			return refusef("run gogol verify in a checkout of the run's repository: %v", err)
		}
		v.top = top
		if wt != nil && !v.git.Contains(ctx, top, wt.BaseCommit) {
			return refusef("the checkout %s does not contain the run's base commit %s; run gogol verify in a checkout of the run's repository", top, wt.BaseCommit)
		}
	}
	var data []byte
	var label string
	switch c := v.created(); {
	case v.req.Workflow != "":
		b, err := os.ReadFile(v.req.Workflow)
		if err != nil {
			return refusef("read the workflow: %v", err)
		}
		data = b
		sum := sha256.Sum256(b)
		abs, _ := filepath.Abs(v.req.Workflow)
		v.source = map[string]any{"kind": "file", "path": abs, "sha256": hex.EncodeToString(sum[:])}
		label = fmt.Sprintf("%s (sha256 %s)", v.req.Workflow, short12(hex.EncodeToString(sum[:])))
	case wt != nil && c.Str("workflow_file") != "":
		path, want := c.Str("workflow_file"), c.Str("workflow_file_sha256")
		b, err := v.git.Blob(ctx, v.top, wt.BaseCommit, path)
		if err != nil {
			return refusef("the workflow file %s is not in the run's base commit %s (it was not committed when the run started); give --workflow FILE", path, short12(wt.BaseCommit))
		}
		sum := sha256.Sum256(b)
		got := hex.EncodeToString(sum[:])
		if got != want {
			return refusef("the workflow file the run read was not the committed one (%s at %s has sha256 %s, the run read %s); give --workflow FILE",
				path, short12(wt.BaseCommit), short12(got), short12(want))
		}
		data = b
		v.source = map[string]any{"kind": "base", "path": path, "base_commit": wt.BaseCommit, "sha256": got}
		label = fmt.Sprintf("%s at base %s (sha256 %s)", path, short12(wt.BaseCommit), short12(got))
	default:
		return refusef("no trusted workflow: the run did not record a workflow file committed in its base commit; give --workflow FILE")
	}
	w, err := workflowfile.Parse(bytes.NewReader(data))
	if err != nil {
		return refusef("the trusted workflow is not valid: %v", err)
	}
	v.trusted = w
	for _, t := range w.Tasks {
		v.rep.Order = append(v.rep.Order, t.ID)
	}
	v.rep.Header = append(v.rep.Header, "Workflow:  "+label)
	return nil
}
