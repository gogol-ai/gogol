//go:build unix

package verify_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/verifyenv"
	"github.com/gogol-ai/gogol/internal/executor/shell"
	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/verify"
)

// The run-level verification of gogol push: a gate session
// without the candidate, under the lock the caller holds.

func (f *fixture) runLevel(req verify.GateRequest) (*verify.RunOutcome, string) {
	f.t.Helper()
	ctx := context.Background()
	s := f.store()
	defer s.Close()
	release, err := rundir.Lock(f.state, f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer release()
	req.RunID, req.Dir = f.id, f.top
	g, err := verify.Gate(ctx, verifyenv.Fill(verify.Deps{Store: s, StateDir: f.state, Shell: &shell.Executor{}, Sandbox: probedSandbox(noSandbox), Version: "test"}), req)
	if err != nil {
		f.t.Fatalf("gate: %v", err)
	}
	src, _ := g.Source()
	out, err := g.RunLevel(ctx)
	if err != nil {
		f.t.Fatalf("run level: %v", err)
	}
	return out, src
}

// comparable is a run.verified payload without what differs between two
// verifications of the same run: the journal head and the logs directory.
func comparable(p map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range p {
		if k != "journal_head" && k != "logs" {
			out[k] = v
		}
	}
	return out
}

func TestRunLevelEqualsVerify(t *testing.T) {
	t.Parallel()
	for name, mk := range map[string]func(t *testing.T) *fixture{
		"branch": func(t *testing.T) *fixture {
			f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
			if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
				t.Fatalf("run: %+v", res)
			}
			return f
		},
		"snapshot": leftoverRun,
	} {
		t.Run(name, func(t *testing.T) {
			f := mk(t)
			rep, _ := f.verify(verify.Request{})
			want, _ := f.lastEvent(runmodel.EventVerified)
			out, src := f.runLevel(verify.GateRequest{})
			got, _ := f.lastEvent(runmodel.EventVerified)
			if out.Result != rep.Result() || out.Result != runmodel.VerifyVerified || !reflect.DeepEqual(out.Counts, rep.Counts()) {
				t.Errorf("outcome %s %v, verify %s %v", out.Result, out.Counts, rep.Result(), rep.Counts())
			}
			if !reflect.DeepEqual(comparable(got), comparable(want)) {
				t.Errorf("event\n%v\nverify's\n%v", got, want)
			}
			if got["target_source"] != name || got["target"] != src || got["mode"] != nil || got["candidate_counts"] != nil {
				t.Errorf("event %v", got)
			}
			if out.EventHash == "" || out.EventHash != f.head() || out.Sandbox != "none" || out.SandboxDisabled {
				t.Errorf("outcome %+v", out)
			}
			var a, b strings.Builder
			rep.Render(&a)
			out.Report.Render(&b)
			if verdict(a.String()) != verdict(b.String()) {
				t.Errorf("report\n%s\nverify's\n%s", b.String(), a.String())
			}
			s := f.store()
			defer s.Close()
			ev, _, _ := s.LastEvent(context.Background(), f.id, runmodel.EventVerified)
			v, err := runmodel.ParseVerified(ev)
			if err != nil || v.TargetSource != name || v.Result != runmodel.VerifyVerified || v.Mode != "" {
				t.Errorf("parsed %+v %v", v, err)
			}
		})
	}
}

func TestRunLevelNotRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	before := f.head()
	out, _ := f.runLevel(verify.GateRequest{ExpectHead: strings.Repeat("a", 64)})
	if out.EventHash != "" || out.Result == runmodel.VerifyVerified || f.head() != before {
		t.Errorf("outcome %+v, head %s (was %s)", out, f.head(), before)
	}
	// The saved head is honoured.
	out, _ = f.runLevel(verify.GateRequest{ExpectHead: before})
	if out.Result != runmodel.VerifyVerified || out.EventHash == "" {
		t.Errorf("with the saved head: %+v", out)
	}
}

func TestRunLevelNoSandbox(t *testing.T) {
	t.Parallel()
	f := newFixture(t, tddWF, map[string]string{"README": "r\n"})
	if res := f.run("", nil); res.Status != runmodel.RunSucceeded {
		t.Fatalf("run: %+v", res)
	}
	out, _ := f.runLevel(verify.GateRequest{NoSandbox: true})
	p, _ := f.lastEvent(runmodel.EventVerified)
	if !out.SandboxDisabled || out.Sandbox != "none" || p["sandbox_disabled"] != true {
		t.Errorf("outcome %+v event %v", out, p)
	}
}
