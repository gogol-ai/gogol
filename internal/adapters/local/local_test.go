package local

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/setup"
)

// The engine journals a setup's result as the adapter reports it, and
// reads the journal with its own constants: every result of package setup
// is translated to the engine's of the same spelling, and one the engine
// does not know is an error result that names it.
func TestSetupResultsAreTheEngines(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		setup  string
		engine engine.SetupOutcome
	}{
		{setup.OK, engine.SetupOK}, {setup.Failed, engine.SetupFailed}, {setup.Timeout, engine.SetupTimeout},
		{setup.Changed, engine.SetupChanged}, {setup.Refused, engine.SetupRefused},
		{setup.Cancelled, engine.SetupCancelled}, {setup.Error, engine.SetupError},
		{setup.Interrupted, engine.SetupInterrupted},
	} {
		got, err := setupOutcome(p.setup)
		if err != nil || got != p.engine {
			t.Errorf("setupOutcome(%q) = %q, %v; want %q", p.setup, got, err, p.engine)
		}
		if string(got) != p.setup {
			t.Errorf("setup says %q, the engine journals %q", p.setup, got)
		}
	}
	got, err := setupOutcome("exploded")
	if got != engine.SetupError || err == nil || !strings.Contains(err.Error(), `"exploded"`) {
		t.Errorf("setupOutcome of an unknown result = %q, %v; want %q and an error naming it", got, err, engine.SetupError)
	}
}

// Every status of package proc has the engine's status of the same name.
func TestProcessStatusesAreTheEngines(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		proc   proc.Status
		engine engine.ProcessStatus
	}{{proc.Gone, engine.ProcessGone}, {proc.Ours, engine.ProcessOurs}, {proc.Unverified, engine.ProcessUnverified}} {
		if p.proc.String() != p.engine.String() {
			t.Errorf("proc says %v, the engine %v", p.proc, p.engine)
		}
	}
}

// A start the adapter's Begin did not make carries no base to compare the
// checkout against: Run refuses it without running the command.
func TestSetupRunRefusesForeignStart(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	res := CheckoutSetup().Run(context.Background(), engine.SetupRequest{Now: func() time.Time { return at }}, engine.SetupStart{})
	if res.Outcome != engine.SetupError || !res.NotStarted || res.Error == "" {
		t.Fatalf("Run with a foreign start = %+v, want an error result for a command not started", res)
	}
	if !res.Started.Equal(at) || !res.Finished.Equal(at) {
		t.Fatalf("Run with a foreign start: started %v, finished %v, want %v", res.Started, res.Finished, at)
	}
}
