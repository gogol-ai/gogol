package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// The base of a review is the snapshot of the task's earliest attempt with
// a complete manifest.
func TestTaskBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		manifests []int // attempts with a complete snapshot.json
		n, want   int
	}{
		{"attempt 1 complete", []int{1, 2, 3}, 3, 1},
		{"attempt 1 never ran its work", []int{2, 3}, 3, 2},
		{"only the current attempt", []int{4}, 4, 4},
		{"later attempts do not count", []int{1, 5}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngine(gitrepo.Repository{}, t.TempDir())
			for n := 1; n <= tc.n; n++ {
				dir := filepath.Join(e.stateDir, guardDirRel("r", "a", n))
				if err := os.MkdirAll(filepath.Join(dir, "files"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, n := range tc.manifests {
				dir := filepath.Join(e.stateDir, guardDirRel("r", "a", n))
				os.MkdirAll(dir, 0o700)
				body := `{"files":{"a.go":{"hash":"` + string(rune('0'+n)) + `","mode":420}}}`
				if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			k, snap, err := taskBase(e.repo, e.stateDir, "r", "a", tc.n)
			if err != nil || k != tc.want || snap.Files["a.go"].Hash != string(rune('0'+tc.want)) {
				t.Fatalf("taskBase = %d, %+v, %v; want %d", k, snap, err, tc.want)
			}
		})
	}
	if _, _, err := taskBase(gitrepo.Repository{}, t.TempDir(), "r", "a", 2); err == nil {
		t.Error("no snapshot at all must be an error")
	}
}

// A gap after an attempt without end.json is unknown; the count is then
// unknown too.
func TestBetweenAttempts(t *testing.T) {
	t.Parallel()
	e := testEngine(gitrepo.Repository{}, t.TempDir())
	write := func(n int, name, body string) {
		dir := filepath.Join(e.stateDir, guardDirRel("r", "a", n))
		os.MkdirAll(dir, 0o700)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(1, "snapshot.json", `{"files":{"a":{"hash":"1","mode":420}}}`)
	write(1, "end.json", `{"files":{"a":{"hash":"2","mode":420}}}`)
	write(2, "snapshot.json", `{"files":{"a":{"hash":"2","mode":420},"r":{"hash":"x","mode":420}}}`)
	// attempt 3 never ran its work; attempt 2 left no end.json
	write(4, "snapshot.json", `{"files":{}}`)
	gaps := (&reviewer{w: e.worker(), req: executor.Request{RunID: "r"}, t: workflow.Task{ID: "a"}}).betweenAttempts(1, 4)
	if len(gaps) != 2 || gaps[0].After != 1 || gaps[0].Before != 2 || gaps[0].Unknown || len(gaps[0].Changes) != 1 ||
		gaps[0].Changes[0].Path != "r" || gaps[1].After != 2 || gaps[1].Before != 4 || !gaps[1].Unknown {
		t.Fatalf("gaps = %+v", gaps)
	}
	if betweenCount(gaps) != nil {
		t.Error("count must be unknown")
	}
	if c := betweenCount(gaps[:1]); c == nil || *c != 1 {
		t.Errorf("count = %v", c)
	}
}
