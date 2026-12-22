//go:build unix

package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// status lines of an unsandboxed verification and gate, from
// recorded events only.

type eventStore map[string]string // type -> payload

func (s eventStore) LastEvent(_ context.Context, _, typ string) (runmodel.EventRecord, bool, error) {
	p, ok := s[typ]
	return runmodel.EventRecord{Type: typ, Payload: p, At: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}, ok, nil
}

func TestVerifiedLineSandbox(t *testing.T) {
	t.Parallel()
	run := runmodel.RunRecord{ID: "r"}
	const base = `{"result":"verified","target":"3f2a9c1d0b7e55","target_source":"branch","counts":{"reproduced":5}`
	for _, c := range []struct {
		payload, suffix string
	}{
		{base + `,"sandbox":"none","sandbox_disabled":true}`, ", checks ran unconfined (--no-sandbox)"},
		{base + `,"sandbox":"none"}`, ", checks ran unconfined (no sandbox available)"},
		{base + `,"sandbox":"seatbelt"}`, ""},
		{base + `}`, ""}, // no target: no check ran, nothing recorded
	} {
		got := verifiedLine(context.Background(), eventStore{runmodel.EventVerified: c.payload}, run)
		want := "Verified: verified at 3f2a9c1d0b7e (5 reproduced), " + fmtTime(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)) + c.suffix
		if got != want {
			t.Errorf("%s:\n got %q\nwant %q", c.payload, got, want)
		}
	}
	// Mismatch and gate lines keep their prefixes.
	got := verifiedLine(context.Background(), eventStore{runmodel.EventVerified: `{"result":"mismatch","target":"3f2a9c1d0b7e55","target_source":"candidate",` +
		`"counts":{"diverged":1},"candidate_counts":{"reproduced":1},"sandbox":"none","sandbox_disabled":true}`}, run)
	if !strings.HasPrefix(got, "Verified: mismatch at 3f2a9c1d0b7e (land gate candidate) (1 diverged; candidate: 1 reproduced), ") ||
		!strings.HasSuffix(got, ", checks ran unconfined (--no-sandbox)") {
		t.Errorf("gate line %q", got)
	}
}

func TestLandedLineSandbox(t *testing.T) {
	t.Parallel()
	run := runmodel.RunRecord{ID: "r", Status: runmodel.RunSucceeded, Worktree: &runmodel.Worktree{Branch: "gogol/r"}}
	const base = `{"mode":"squash","branch":"main","commit":"9c1d0b7aaaa","land_commit":"1a2b3c4dddd","already_contained":false,"gate":{"result":"verified","overridden":%s%s}}`
	for _, c := range []struct {
		overridden, gate, want string
	}{
		{"false", `,"sandbox":"none","sandbox_disabled":true`, "(squash, gate verified, gate unsandboxed, land commit 1a2b3c4)"},
		{"true", `,"sandbox":"none","sandbox_disabled":true`, "(squash, gate overridden, gate unsandboxed, land commit 1a2b3c4)"},
		{"false", `,"sandbox":"none"`, "(squash, gate verified, gate unsandboxed: no sandbox available, land commit 1a2b3c4)"},
		{"false", `,"sandbox":"seatbelt"`, "(squash, gate verified, land commit 1a2b3c4)"},
		{"false", ``, "(squash, gate verified, land commit 1a2b3c4)"}, // a record of an older binary
	} {
		p := strings.Replace(strings.Replace(base, "%s", c.overridden, 1), "%s", c.gate, 1)
		got := landedLine(context.Background(), eventStore{runmodel.EventLanded: p}, run)
		if !strings.HasPrefix(got, "Landed:   into main at 9c1d0b7 "+c.want+", ") {
			t.Errorf("%s:\n got %q\nwant %q", p, got, c.want)
		}
	}
}
