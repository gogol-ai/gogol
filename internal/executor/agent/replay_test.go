//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/procrun"
)

// fakeReplayer serves one recorded stdout: written to the log and through
// the sink, as the cassette replayer does, with the given process end.
type fakeReplayer struct {
	stdout      string
	exit        int
	outcome     executor.Outcome
	recordedEnd time.Time
	prompt      string
}

func (f *fakeReplayer) Replay(_ context.Context, req executor.Request, prompt string, cmd procrun.Command) Replayed {
	f.prompt = prompt
	os.MkdirAll(filepath.Dir(req.StdoutPath), 0o755)
	os.WriteFile(req.StdoutPath, []byte(f.stdout), 0o644)
	os.WriteFile(req.StderrPath, nil, 0o644)
	if cmd.StdoutSink != nil {
		cmd.StdoutSink.Write([]byte(f.stdout))
	}
	now := time.Now()
	exit := f.exit
	return Replayed{Cassette: "0123456789abcdef", RecordedEnd: f.recordedEnd,
		Result: executor.Result{Outcome: f.outcome, ExitCode: &exit, StartedAt: now, FinishedAt: now}}
}

// A replayed stream is read exactly as the live one: same reply, class and
// reset; no process starts (req.Started is not called), the notes say so,
// and the reset keeps its recorded distance from the end.
func TestReplayedStreamReadsAsLive(t *testing.T) {
	stream := `{"type":"limit","info":{"status":"rejected","reset":600}}` + "\n" + `{"type":"result","result":"limit","is_error":true,"status":429}` + "\n"
	live := execute(t, context.Background(), rateLimitRunner(fakeAgent(t, "cat >/dev/null; printf '%s' '"+stream+"'; exit 1"), "seconds"), "p", nil, nil)

	recordedEnd := time.Now().Add(-48 * time.Hour)
	fr := &fakeReplayer{stdout: stream, exit: 1, outcome: executor.OutcomeFailed, recordedEnd: recordedEnd}
	started := false
	o := executeReq(t, context.Background(), rateLimitRunner("/nonexistent/agent", "seconds"), "p", nil, &Executor{Replay: fr},
		func(r *executor.Request) { r.Started = func(executor.Process) error { started = true; return nil } })
	if started {
		t.Error("req.Started was called for a replayed attempt")
	}
	if fr.prompt != "p" {
		t.Errorf("prompt = %q", fr.prompt)
	}
	if o.res.Outcome != live.res.Outcome || o.res.ErrorClass != live.res.ErrorClass || o.res.Agent.Reply != live.res.Agent.Reply || o.res.ErrorClass != executor.ClassRateLimited {
		t.Fatalf("replayed %+v, live %+v", o.res, live.res)
	}
	// The reset is 600 seconds after the recorded end, two days ago: it is
	// shifted to 600 seconds after the replayed end.
	want := o.res.FinishedAt.Add(10 * time.Minute)
	if o.res.ResetAt == nil || o.res.ResetAt.Sub(want).Abs() > time.Second {
		t.Errorf("reset = %v, want %v", o.res.ResetAt, want)
	}
	if n := o.files[KindNote]; !strings.Contains(n, "replayed from cassette 0123456789ab: no agent process ran") {
		t.Errorf("notes = %q", n)
	}
}
