//go:build unix

package engine_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
)

// A cancelled run without always_run tasks journals exactly what it did
// before trigger rules existed: the same events, in the same
// order, with the same details apart from times.
func TestCancelledRunEventsUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ex := fakeExec(func(c context.Context, r executor.Request) executor.Result {
		if r.TaskID == "b" {
			cancel()
			<-c.Done()
			time.Sleep(50 * time.Millisecond) // the sweep comes first
			return executor.Result{Outcome: executor.OutcomeCancelled}
		}
		return ok()
	})
	w := wf(t, 1, "id: a", "id: b, depends_on: [a]", "id: c, depends_on: [b]", "id: d, max_attempts: 2")
	id := engine.NewRunID(time.Now())
	if _, err := e.engine(ex).Run(ctx, id, w, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	evs, err := e.db.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range evs {
		// A judgement's hash covers its time: only its presence is pinned.
		got = append(got, ev.TaskID+" "+ev.Type+" "+recordSum.ReplaceAllString(ev.Payload, `"record_sha256":"…"`))
	}
	want := []string{
		` run.created {"sha256":"b9dc8bbf682f77024df885a8dcad9bbb9debf33b02fb4ffe74afa0868d580c18","workflow":"t"}`,
		` run.protocol {"judgement":1}`,
		`a task.running {"attempt":1,"from":"pending","to":"running"}`,
		`a task.judged {"attempt":1,"judged_outcome":"succeeded","record_sha256":"…"}`,
		`a task.succeeded {"attempt":1,"from":"running","outcome":"succeeded","record_sha256":"…","to":"succeeded","verdict":"pass"}`,
		`b task.running {"attempt":1,"from":"pending","to":"running"}`,
		`c task.cancelled {"from":"pending","to":"cancelled"}`,
		`d task.cancelled {"from":"pending","to":"cancelled"}`,
		`b task.judged {"attempt":1,"judged_outcome":"cancelled","record_sha256":"…"}`,
		`b task.cancelled {"attempt":1,"from":"running","outcome":"cancelled","record_sha256":"…","to":"cancelled"}`,
		" run.cancelled {}",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var recordSum = regexp.MustCompile(`"record_sha256":"[0-9a-f]{64}"`)
