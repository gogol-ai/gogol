//go:build unix

package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// load reads the run's records.
func load(ctx context.Context, d Deps, run runmodel.RunRecord, dir string) (*Plan, error) {
	p := &Plan{Run: run, States: map[string]runmodel.TaskState{}, Attempts: map[string][]runmodel.AttemptRecord{},
		Checks: map[int64][]runmodel.CheckRecord{}, Inputs: map[int64][]InputCopy{}, Manifests: map[string][]*snapshot.Snapshot{},
		Assumptions: map[string][]runmodel.Assumption{}}
	if w, err := DecodeSnapshot(run.Snapshot); err != nil {
		p.SnapshotErr = err.Error()
	} else {
		p.Snapshot = w
	}
	tasks, err := d.Store.TaskRuns(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		p.States[t.TaskID] = t.State
		atts, err := d.Store.Attempts(ctx, run.ID, t.TaskID)
		if err != nil {
			return nil, err
		}
		p.Attempts[t.TaskID] = atts
		if p.Assumptions[t.TaskID], err = d.Store.Assumptions(ctx, run.ID, t.TaskID); err != nil {
			return nil, err
		}
		for _, a := range atts {
			if p.Checks[a.ID], err = d.Store.Checks(ctx, a.ID); err != nil {
				return nil, err
			}
		}
	}
	if p.Entries, err = d.Store.ChainEntries(ctx, run.ID); err != nil {
		return nil, err
	}
	if p.Lanes, err = d.Store.Lanes(ctx, run.ID); err != nil {
		return nil, err
	}
	p.Events = EventsOf(p.Entries)
	for _, dec := range Decisions(p.Events) {
		a, ok := p.attempt(dec.Task, dec.Attempt)
		if !ok {
			continue
		}
		for _, rel := range []string{
			filepath.Join("runs", run.ID, "anchors", fmt.Sprintf("%s.%d.json", dec.Task, a.N)),
			filepath.Join("runs", run.ID, "review", fmt.Sprintf("%s.%d", dec.Task, a.N), "tree.json"),
		} {
			if m, err := d.Trees.LoadSnapshot(filepath.Join(d.StateDir, rel)); err == nil {
				p.Manifests[manifestKey(dec.Task, a.N)] = append(p.Manifests[manifestKey(dec.Task, a.N)], m)
			}
		}
		ins, err := loadInputs(ctx, d, p, dec.Task, a, dir)
		if err != nil {
			return nil, err
		}
		p.Inputs[a.ID] = ins
	}
	if wt := run.Worktree; wt != nil {
		if _, err := os.Stat(wt.Root); err == nil {
			if dirty, err := d.Repo.DirtyNoLock(ctx, wt.Root); err == nil {
				p.Dirty, p.DirtyKnown = dirty, true
			}
		}
	}
	return p, nil
}

func manifestKey(task string, n int) string { return fmt.Sprintf("%s.%d", task, n) }

// loadInputs copies the stored inputs of an attempt into verify's
// directory and hashes the copies.
func loadInputs(ctx context.Context, d Deps, p *Plan, task string, a runmodel.AttemptRecord, dir string) ([]InputCopy, error) {
	recs, err := d.Store.Inputs(ctx, a.ID)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	refs := map[string]workflow.InputRef{}
	if p.Snapshot != nil {
		if t, ok := p.Snapshot.Task(task); ok {
			if rs, err := p.Snapshot.ParseInputs(t); err == nil {
				for _, r := range rs {
					refs[r.Name] = r
				}
			}
		}
	}
	var out []InputCopy
	for _, in := range recs {
		c := InputCopy{Name: in.Name, Producer: in.ProducerTask, ProducerAttempt: in.ProducerAttempt}
		outs, err := d.Store.Outputs(ctx, in.ProducerAttemptID)
		if err != nil {
			return nil, err
		}
		ref, known := refs[in.Name]
		var rec *runmodel.OutputRecord
		for i := range outs {
			o := outs[i]
			if known && ((ref.Result && o.Kind == runmodel.OutputResult) || (!ref.Result && o.Kind == runmodel.OutputFile && o.Name == ref.FileName)) {
				rec = &outs[i]
			}
		}
		if rec == nil {
			c.Err = "no captured output matches the input"
			out = append(out, c)
			continue
		}
		c.Kind, c.Recorded, c.Size = rec.Kind, rec.SHA256, rec.Size
		b, err := os.ReadFile(filepath.Join(d.StateDir, rec.Path))
		if err != nil {
			c.Err = err.Error()
			out = append(out, c)
			continue
		}
		sum := sha256.Sum256(b)
		c.Now = hex.EncodeToString(sum[:])
		c.Path = filepath.Join(dir, "inputs", task, in.Name)
		if err = os.MkdirAll(filepath.Dir(c.Path), 0o700); err == nil {
			err = os.WriteFile(c.Path, b, 0o400)
		}
		if err != nil {
			c.Err = err.Error()
		}
		out = append(out, c)
	}
	return out, nil
}
