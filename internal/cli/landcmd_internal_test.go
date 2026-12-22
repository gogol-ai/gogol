//go:build unix

package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine/land"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// noChain is a run whose journal has no entries.
type noChain struct{}

func (noChain) ChainEntries(context.Context, string) ([]journal.Entry, error) { return nil, nil }

// The outcomes of a landing that the end-to-end tests do not reach print
// exactly these lines and exit with these codes.
func TestReportLandOutcomes(t *testing.T) {
	t.Parallel()
	const id = "20261221-120000-abcdef"
	head := strings.Repeat("1", 40)
	commit := strings.Repeat("2", 40)
	tip := strings.Repeat("3", 40)
	jl := journalLine("Journal:", 0, 0, "") + "\n"
	tail := "The worktree and branch remain; when you no longer need them: gogol worktree remove " + id + "\n"
	for name, tc := range map[string]struct {
		res            land.Result
		err            error
		code           int
		stdout, stderr string
	}{
		"already contained by fast-forward": {
			res:    land.Result{AlreadyContained: true, Mode: runmodel.LandModeFF, Branch: "main", HeadBefore: head},
			stdout: "Run " + id + " was already contained in main at 1111111; recorded the landing, nothing was moved\n" + jl + tail,
		},
		"already contained by squash": {
			res:    land.Result{AlreadyContained: true, Mode: runmodel.LandModeSquash, Branch: "main", HeadBefore: head, Commit: commit},
			stdout: "Run " + id + " was already contained in main at 1111111 (squash commit 2222222 of the run); recorded the landing, nothing was moved and no gate ran\n" + jl + tail,
		},
		"check of a contained run prints no gate line": {
			res: land.Result{Checked: true, AlreadyContained: true, Mode: runmodel.LandModeMerge, Branch: "main", HeadBefore: head,
				Gate: &land.GateResult{}},
			stdout: "Check: run " + id + " is already contained in main at 1111111; a landing would record it and move nothing\n" +
				"Nothing was landed: no commit was made and no branch, index or file was changed by gogol; a landing runs its own checks\n" + jl,
		},
		"check by fast-forward with leftovers and an override": {
			res: land.Result{Checked: true, Mode: runmodel.LandModeFF, Branch: "main", HeadBefore: head, Tip: tip, WouldCommit: 2,
				Overridden: true},
			stdout: "Check: run " + id + " would land into main by fast-forward: 1111111..3333333, after committing leftover changes (2 paths) on " + worktree.Branch(id) + "\n" +
				"The gate did not pass; the landing would override it with --accept-unverified\n" +
				"Nothing was landed: no commit was made and no branch, index or file was changed by gogol; a landing runs its own checks\n" + jl,
		},
		"refusal without a gate": {
			err:    &land.Refusal{Kind: "other", Msg: "not succeeded"},
			code:   ExitUsage,
			stderr: "gogol: land " + id + " refused: not succeeded\n",
		},
		"failure": {
			err:    errors.New("boom"),
			code:   ExitFailure,
			stderr: "gogol: land " + id + ": boom\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			e := &env{stdout: &stdout, stderr: &stderr}
			code := e.reportLand(context.Background(), noChain{}, land.Request{RunID: id}, tc.res, tc.err)
			if code != tc.code || stdout.String() != tc.stdout || stderr.String() != tc.stderr {
				t.Fatalf("code %d, want %d\nstdout:\n%q\nwant:\n%q\nstderr:\n%q\nwant:\n%q", code, tc.code, stdout.String(), tc.stdout, stderr.String(), tc.stderr)
			}
		})
	}
}

// Each usage error of gogol land prints its own message and the usage
// line, and the first error in the order the flags are checked wins.
func TestLandUsageErrors(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		args []string
		msg  string
	}{
		{[]string{"--expect-head", "3f9a", "--squash", "--merge"}, "--expect-head needs the full 64-digit hash as printed by run, resume, land, journal or verify"},
		{[]string{"--squash", "--merge", "--accept-changes"}, "--squash and --merge exclude each other"},
		{[]string{"--accept-changes"}, "--accept-changes needs --reason: the journal records why the changes were accepted"},
		{[]string{"--accept-changes", "--into", "main@abc"}, "--accept-changes needs --reason: the journal records why the changes were accepted"},
		{[]string{"--into", "main@abc123", "--require-tree", "sub"}, "--into needs BRANCH or BRANCH@COMMIT, with COMMIT a full commit hash (git rev-parse HEAD)"},
		{[]string{"--require-tree", "sub", "--require-snapshot", "sub"}, `--require-tree "sub": needs DIR=HASH`},
		{[]string{"--require-tree", "=" + hash}, `--require-tree "=` + hash + `": needs DIR=HASH`},
		{[]string{"--require-tree", "sub=abc123"}, `--require-tree "sub=abc123": HASH must be the full 64-digit tree hash`},
		{[]string{"--require-tree", "sub=" + hash, "--require-snapshot", "sub=abc123"}, `--require-snapshot "sub=abc123": HASH must be the full 64-digit tree hash of the snapshot`},
	} {
		var stdout, stderr bytes.Buffer
		e := &env{stdout: &stdout, stderr: &stderr}
		code := e.land(context.Background(), append([]string{"20261221-120000-abcdef"}, tc.args...))
		want := "gogol: " + tc.msg + "\nusage: gogol " + landUsage + "\n"
		if code != ExitUsage || stdout.Len() != 0 || stderr.String() != want {
			t.Errorf("%v: code %d stdout %q\nstderr:\n%q\nwant:\n%q", tc.args, code, stdout.String(), stderr.String(), want)
		}
	}
}
