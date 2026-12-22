//go:build unix

package groupenv_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/groupenv"
	"github.com/gogol-ai/gogol/internal/cli"
	"github.com/gogol-ai/gogol/internal/group"
)

// A member's command is gogol itself: what the group reads of its exit
// code is what the command line returns.
func TestChildExitCodesAreTheCommandLines(t *testing.T) {
	if groupenv.ExitOK != cli.ExitOK || groupenv.ExitRefused != cli.ExitUsage {
		t.Fatalf("exit codes %d, %d; the command line's are %d, %d", groupenv.ExitOK, groupenv.ExitRefused, cli.ExitOK, cli.ExitUsage)
	}
}

func TestReadOfAMemberWithoutState(t *testing.T) {
	state := t.TempDir()
	ms := groupenv.Members{StateDirFor: func(string) string { return state }}
	dir := t.TempDir()

	st, err := ms.Read(context.Background(), group.Member{ID: "api", Dir: dir}, "r1")
	if err != nil || st.Exists || st.StateDir != state {
		t.Fatalf("nothing has run there: state %+v, err %v", st, err)
	}
	_, err = ms.Read(context.Background(), group.Member{ID: "api", Dir: filepath.Join(dir, "gone")}, "r1")
	if !errors.Is(err, groupenv.ErrNoMemberState) {
		t.Fatalf("a missing directory: err %v", err)
	}
}

func TestLeftoversOfARunThatLeftNothing(t *testing.T) {
	state := t.TempDir()
	ms := groupenv.Members{StateDirFor: func(string) string { return state }}
	m := group.Member{ID: "api", Dir: t.TempDir()}
	if l := ms.Leftovers(context.Background(), m, "g1", "r1"); l != (groupenv.Leftovers{}) || l.String() != "" {
		t.Fatalf("leftovers %+v", l)
	}
	if got, want := ms.SnapshotsDir(m, "g1", "r1"), filepath.Join(state, "group-deps", "g1", "r1"); got != want {
		t.Fatalf("snapshots in %s, want %s", got, want)
	}
}
