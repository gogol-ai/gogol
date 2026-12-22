//go:build unix

package procrun

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
)

func TestIdempotencyKeyValue(t *testing.T) {
	if got, want := IdempotencyKey("r1", "build"), "gogol-9ef80a9005831a01cf10f316c3e395fa"; got != want {
		t.Errorf("IdempotencyKey(r1, build) = %q, want %q", got, want)
	}
	k := IdempotencyKey("r1", "build")
	for _, other := range []string{IdempotencyKey("r2", "build"), IdempotencyKey("r1", "test"),
		IdempotencyKey("r1b", "uild"), IdempotencyKey("r", "1build")} {
		if other == k {
			t.Errorf("a different run or task gave the same key %q", k)
		}
	}
	if len(k) != len("gogol-")+32 {
		t.Errorf("key %q has length %d", k, len(k))
	}
}

// envOf runs env with req and returns its lines.
func envOf(t *testing.T, req executor.Request) []string {
	t.Helper()
	res := Run(context.Background(), req, Command{Argv: []string{"/usr/bin/env"}})
	if res.Outcome != executor.OutcomeSucceeded {
		t.Fatalf("outcome %s (%s)", res.Outcome, res.Error)
	}
	out, _ := os.ReadFile(req.StdoutPath)
	return strings.Split(string(out), "\n")
}

func keyLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, EnvIdempotencyKey+"=") {
			out = append(out, l)
		}
	}
	return out
}

func TestIdempotencyKeyEnvironment(t *testing.T) {
	want := EnvIdempotencyKey + "=" + IdempotencyKey("r1", "build")
	for _, c := range []struct {
		name               string
		attempt, iteration int
		environ            []string
	}{
		{"first attempt", 1, 1, nil},
		{"retry", 2, 1, nil},
		{"next iteration", 3, 2, nil},
		{"empty env allowlist", 1, 1, []string{}},
		{"outer key replaced", 1, 1, []string{"PATH=/usr/bin:/bin", EnvIdempotencyKey + "=outer"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := request(t)
			req.RunID, req.TaskID, req.Attempt, req.Iteration, req.Environ = "r1", "build", c.attempt, c.iteration, c.environ
			if got := keyLines(envOf(t, req)); len(got) != 1 || got[0] != want {
				t.Errorf("key entries %q, want [%q]", got, want)
			}
		})
	}
}

func TestNoIdempotencyKeyWithoutTask(t *testing.T) {
	for _, ids := range [][2]string{{"r1", ""}, {"", "build"}} {
		req := request(t)
		req.RunID, req.TaskID = ids[0], ids[1]
		req.Environ = []string{"PATH=/usr/bin:/bin", EnvIdempotencyKey + "=outer"}
		if got := keyLines(envOf(t, req)); len(got) != 0 {
			t.Errorf("run %q task %q: key entries %q, want none", ids[0], ids[1], got)
		}
	}
}

// A program that is not the task's, such as a notification about it, gets
// no key with OmitIdempotencyKey, not even an inherited one.
func TestOmitIdempotencyKey(t *testing.T) {
	req := request(t)
	req.RunID, req.TaskID, req.OmitIdempotencyKey = "r1", "build", true
	req.Environ = []string{"PATH=/usr/bin:/bin", EnvIdempotencyKey + "=outer"}
	if got := keyLines(envOf(t, req)); len(got) != 0 {
		t.Errorf("key entries %q, want none", got)
	}
}
