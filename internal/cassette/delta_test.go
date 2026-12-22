package cassette

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/snapshot"
)

// deltaCassette writes a cassette whose recording a.1 has the given delta
// and blobs, and returns a Replayer of it.
func deltaCassette(t *testing.T, entries []DeltaEntry, blobs ...string) *Replayer {
	t.Helper()
	raw, _ := json.Marshal(entries)
	files := map[string][]byte{WorkflowName: []byte("{}"), "attempts/a.1/" + deltaName: raw}
	for _, b := range blobs {
		files[blobsDir+"/"+sha256Hex([]byte(b))] = []byte(b)
	}
	dir := filepath.Join(t.TempDir(), "cas")
	if _, err := Write(dir, &Manifest{Format: Format, Recordings: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}}}, files); err != nil {
		t.Fatal(err)
	}
	c, err := open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	return &Replayer{c: c, stateDir: filepath.Join(t.TempDir(), "state"), links: gitrepo.New()}
}

func entry(content string) *snapshot.Entry {
	return &snapshot.Entry{Hash: sha256Hex([]byte(content)), Mode: 0o644}
}

func TestApplyDelta(t *testing.T) {
	ref := RecordingRef{Task: "a", Attempt: 1, Dir: "attempts/a.1"}
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "old.txt"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(work, "gone.txt"), []byte("gone"), 0o644)
	r := deltaCassette(t, []DeltaEntry{
		{Path: "old.txt", Before: entry("old"), After: entry("new")},
		{Path: "gone.txt", Before: entry("gone")},
		{Path: "sub/added.txt", After: entry("added")},
		{Path: "link", After: &snapshot.Entry{Link: "old.txt", Mode: linkMode()}},
	}, "new", "added")
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); msg != "" {
		t.Fatal(msg)
	}
	for p, want := range map[string]string{"old.txt": "new", "sub/added.txt": "added"} {
		if b, _ := os.ReadFile(filepath.Join(work, p)); string(b) != want {
			t.Errorf("%s = %q", p, b)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "gone.txt")); !os.IsNotExist(err) {
		t.Error("gone.txt not removed")
	}
	if l, _ := os.Readlink(filepath.Join(work, "link")); l != "old.txt" {
		t.Errorf("link = %q", l)
	}
	// Applied again, the tree before differs: nothing is written.
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); !strings.Contains(msg, "the tree before task a attempt 1 differs from the recording: old.txt, gone.txt") {
		t.Errorf("second apply: %q", msg)
	}
}

func TestApplyDeltaRefusesUnsafePaths(t *testing.T) {
	ref := RecordingRef{Task: "a", Attempt: 1, Dir: "attempts/a.1"}
	outside := t.TempDir()
	for _, tc := range []struct{ path, want string }{
		{"../x", "not a clean relative path"},
		{"/etc/x", "not a clean relative path"},
		{".git/hooks/pre-commit", "inside .git"},
		{"via/x", "passes through via"},
	} {
		work := t.TempDir()
		os.Symlink(outside, filepath.Join(work, "via"))
		r := deltaCassette(t, []DeltaEntry{{Path: tc.path, After: entry("x")}}, "x")
		if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: %q", tc.path, msg)
		}
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("written outside: %v", ents)
	}
}

// The temporary name of a written file is unique: a file of the tree that
// looks like the old fixed name is left alone.
func TestApplyDeltaKeepsLookalikeFiles(t *testing.T) {
	ref := RecordingRef{Task: "a", Attempt: 1, Dir: "attempts/a.1"}
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "config.json"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(work, "config.json.gogol-replay"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(work, "link.gogol-replay"), []byte("mine too"), 0o644)
	r := deltaCassette(t, []DeltaEntry{
		{Path: "config.json", Before: entry("old"), After: entry("new")},
		{Path: "link", After: &snapshot.Entry{Link: "config.json", Mode: linkMode()}},
	}, "new")
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); msg != "" {
		t.Fatal(msg)
	}
	for p, want := range map[string]string{"config.json": "new", "config.json.gogol-replay": "mine", "link.gogol-replay": "mine too"} {
		if b, _ := os.ReadFile(filepath.Join(work, p)); string(b) != want {
			t.Errorf("%s = %q, want %q", p, b, want)
		}
	}
	es, _ := os.ReadDir(work)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".gogol-replay-") {
			t.Errorf("temporary %s left behind", e.Name())
		}
	}
}

// A file becomes a directory and back inside one delta.
func TestApplyDeltaFileAndDirectorySwap(t *testing.T) {
	ref := RecordingRef{Task: "a", Attempt: 1, Dir: "attempts/a.1"}

	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "config"), []byte("flat"), 0o644)
	r := deltaCassette(t, []DeltaEntry{
		{Path: "config", Before: entry("flat")},
		{Path: "config/default.yaml", After: entry("nested")},
	}, "nested")
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); msg != "" {
		t.Fatalf("file to directory: %s", msg)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "config", "default.yaml")); string(b) != "nested" {
		t.Errorf("config/default.yaml = %q", b)
	}

	work = t.TempDir()
	os.MkdirAll(filepath.Join(work, "config", "deep"), 0o755)
	os.WriteFile(filepath.Join(work, "config", "default.yaml"), []byte("nested"), 0o644)
	os.WriteFile(filepath.Join(work, "config", "deep", "x"), []byte("x"), 0o644)
	r = deltaCassette(t, []DeltaEntry{
		{Path: "config/default.yaml", Before: entry("nested")},
		{Path: "config/deep/x", Before: entry("x")},
		{Path: "config", After: entry("flat")},
	}, "flat")
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); msg != "" {
		t.Fatalf("directory to file: %s", msg)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "config")); string(b) != "flat" {
		t.Errorf("config = %q", b)
	}

	// A directory with a file the delta does not remove stays in the way.
	work = t.TempDir()
	os.MkdirAll(filepath.Join(work, "config"), 0o755)
	os.WriteFile(filepath.Join(work, "config", "keep"), []byte("keep"), 0o644)
	r = deltaCassette(t, []DeltaEntry{{Path: "config", After: entry("flat")}}, "flat")
	if msg := r.applyDelta(executor.Request{WorkDir: work}, ref); msg == "" {
		t.Fatal("a directory that holds a file the delta keeps was replaced")
	}
	if b, _ := os.ReadFile(filepath.Join(work, "config", "keep")); string(b) != "keep" {
		t.Errorf("config/keep = %q", b)
	}
}
