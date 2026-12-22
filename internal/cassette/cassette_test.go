package cassette

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sampleFiles are the files of a valid cassette with one replayable agent
// attempt whose recording.json is rec.
func sampleFiles(rec string) map[string][]byte {
	return map[string][]byte{
		WorkflowName:                  []byte(`{"name":"wf"}`),
		"attempts/a.1/recording.json": []byte(rec),
		"attempts/a.1/prompt.md":      []byte("p"),
		"attempts/a.1/stdout.log":     []byte("out\n"),
		"attempts/a.1/stderr.log":     nil,
		"attempts/a.1/delta.json":     []byte("[]"),
	}
}

func writeSample(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cas")
	m := &Manifest{Format: Format, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc",
		Recordings: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}}}
	id, err := Write(dir, m, sampleFiles(`{"task":"a","attempt":1,"replayable":true,"end":{"kind":"exit","exit_code":0},"prompt_sha256":"`+sha256Hex([]byte("p"))+`","delta_paths":0}`))
	if err != nil {
		t.Fatal(err)
	}
	return dir, id
}

// The id is the SHA-256 of the manifest, stable across opens; any listed
// file changed after export makes Open refuse, naming it.
func TestOpenChecksEveryFile(t *testing.T) {
	dir, id := writeSample(t)
	c, err := Open(dir)
	if err != nil || c.ID != id {
		t.Fatalf("open: %v, id %s want %s", err, c.ID, id)
	}
	if c2, _ := Open(dir); c2.ID != c.ID {
		t.Fatal("id not stable")
	}
	if _, ok := c.Ref(Key{Task: "a", Attempt: 1}); !ok {
		t.Fatal("recording not found")
	}
	os.WriteFile(filepath.Join(dir, "attempts", "a.1", "stdout.log"), []byte("edited\n"), 0o644)
	_, err = Open(dir)
	var inv *InvalidError
	if !errors.As(err, &inv) || !strings.Contains(err.Error(), "attempts/a.1/stdout.log") || !strings.Contains(err.Error(), "changed after export") {
		t.Fatalf("edited file: %v", err)
	}
}

func TestOpenRefusesUnknownFormat(t *testing.T) {
	dir, _ := writeSample(t)
	p := filepath.Join(dir, ManifestName)
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), `"format": 1`, `"format": 5`, 1)), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "format 5, this gogol reads formats 1, 2, 3 and 4") {
		t.Fatalf("format: %v", err)
	}
	// Format 3 only with metering data of the live spend stop.
	os.WriteFile(p, []byte(strings.Replace(string(b), `"format": 1`, `"format": 3`, 1)), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "no recording holds metering data") {
		t.Fatalf("bare format 3: %v", err)
	}
	// Format 2 only with an injection or a hand edit, and those only in 2.
	os.WriteFile(p, []byte(strings.Replace(string(b), `"format": 1`, `"format": 2`, 1)), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "names neither an injected fault nor a hand edit") {
		t.Fatalf("bare format 2: %v", err)
	}
	os.WriteFile(p, []byte(strings.Replace(string(b), `"format": 1`, `"format": 1, "edited": true`, 1)), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "need format 2") {
		t.Fatalf("edited format 1: %v", err)
	}
	os.WriteFile(p, []byte(strings.Replace(string(b), `"format": 1`, `"format": 2, "edited": true`, 1)), 0o644)
	if _, err := Open(dir); err != nil {
		t.Fatalf("edited format 2: %v", err)
	}
	// A manifest naming a path outside the cassette.
	os.WriteFile(p, []byte(`{"format":1,"files":{"../x":"00"}}`), 0o644)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "not a file of a cassette") {
		t.Fatalf("path: %v", err)
	}
}

// prevReleaseFormats are the formats the release before the live spend
// stop reads: it refuses a cassette of any other.
var prevReleaseFormats = []int{1, 2}

// A cassette that holds metering data of the live spend stop (a spend
// stop, meter notes, an excess, whatever its end) has format 3, or 4 when
// derived; the previous release refuses both. One without keeps 1 or 2.
func TestMeteredFormat(t *testing.T) {
	ok := `"prompt_sha256":"` + sha256Hex([]byte("p")) + `","delta_paths":0`
	for _, tc := range []struct {
		name, end string
		edited    bool
		format    int
		refused   string
	}{
		{"exit", `{"kind":"exit","exit_code":0}`, false, Format, ""},
		{"spend stop", `{"kind":"spend_stop","spend_stop":{"limit":"task","limit_usd":0.5,"estimate_usd":0.52}}`, false, FormatMetered, ""},
		{"timeout with excess", `{"kind":"timeout","live_meter":{"excess_usd":1.2}}`, false, FormatMetered, ""},
		{"exit with notes", `{"kind":"exit","exit_code":0,"live_meter":{"unpriced_models":["m-x"]}}`, false, FormatMetered, ""},
		{"edited spend stop", `{"kind":"spend_stop","spend_stop":{"limit":"task","limit_usd":0.5,"estimate_usd":0.52}}`, true, FormatMeteredDerived, ""},
		{"metering data in format 1", `{"kind":"timeout","live_meter":{"excess_usd":1.2}}`, false, Format, "needs format 3"},
		{"metering data in format 2", `{"kind":"timeout","live_meter":{"excess_usd":1.2}}`, true, FormatDerived, "needs format 4"},
		{"spend stop without its stop", `{"kind":"spend_stop"}`, false, FormatMetered, "records no stop"},
		{"stop with another end", `{"kind":"timeout","spend_stop":{"limit":"task","limit_usd":0.5,"estimate_usd":0.52}}`, false, FormatMetered, "with the end \"timeout\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "cas")
			m := &Manifest{Format: tc.format, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc", Edited: tc.edited,
				Recordings: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}}}
			if _, err := Write(dir, m, sampleFiles(`{"task":"a","attempt":1,"replayable":true,"end":`+tc.end+`,`+ok+`}`)); err != nil {
				t.Fatal(err)
			}
			c, err := Open(dir)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("open: %v, want %q", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, _, metered := knownFormat(c.Manifest.Format)
			if old := slices.Contains(prevReleaseFormats, c.Manifest.Format); old == metered {
				t.Fatalf("format %d: read by the previous release %v, metered %v", c.Manifest.Format, old, metered)
			}
		})
	}
	if !slices.Equal(Formats, []int{1, 2, 3, 4}) {
		t.Fatalf("formats %v", Formats)
	}
}

// A write that fails leaves nothing at the target; a non-empty target is
// refused before anything is written; an empty one is replaced.
func TestWriteFailureLeavesNothing(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "cas")
	writeHook = func() error { return errors.New("disk full") }
	defer func() { writeHook = nil }()
	if _, err := Write(dir, &Manifest{Format: Format}, map[string][]byte{WorkflowName: []byte("{}")}); err == nil {
		t.Fatal("write did not fail")
	}
	if ents, _ := os.ReadDir(parent); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
	writeHook = nil
	os.MkdirAll(dir, 0o755)
	if _, err := Write(dir, &Manifest{Format: Format}, map[string][]byte{WorkflowName: []byte("{}")}); err != nil {
		t.Fatalf("empty target: %v", err)
	}
	if _, err := Write(dir, &Manifest{Format: Format}, map[string][]byte{WorkflowName: []byte("{}")}); !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("non-empty target: %v", err)
	}
}

func TestPlaceholdersRoundTrip(t *testing.T) {
	home := t.TempDir()
	v := Values{Worktree: home + "/state/worktrees/r-1", State: home + "/state", Repo: home + "/repo", Home: home, Run: "r-1"}
	p, err := NewPlaceholders(v)
	if err != nil {
		t.Fatal(err)
	}
	in := `{"cwd":"` + v.Worktree + `/x","log":"` + v.State + `/runs/r-1/a","repo":"` + v.Repo + `","h":"` + home + `/.claude"}`
	out := string(p.Scrub([]byte(in)))
	for _, want := range []string{PhWorktree + "/x", PhState + "/runs/" + PhRun + "/a", `"` + PhRepo + `"`, PhHome + "/.claude"} {
		if !strings.Contains(out, want) {
			t.Errorf("scrubbed %s lacks %s", out, want)
		}
	}
	if strings.Contains(out, home) {
		t.Errorf("value left in %s", out)
	}
	if back := string(p.Restore([]byte(out))); back != in {
		t.Errorf("restored %s\nwant %s", back, in)
	}
	// Restored into another run's values.
	v2 := Values{Worktree: "/w2", State: "/s2", Repo: "/r2", Home: "/h2", Run: "r-2"}
	p2, _ := NewPlaceholders(v2)
	if got := string(p2.Restore([]byte(out))); !strings.Contains(got, `"/w2/x"`) || !strings.Contains(got, "/s2/runs/r-2/a") {
		t.Errorf("restored into another run: %s", got)
	}
	for _, bad := range []string{`/a"b`, `/a\b`, "/a\nb", "/a<b", "/a&b"} {
		var u *UnsafeValueError
		if _, err := NewPlaceholders(Values{Worktree: bad}); !errors.As(err, &u) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestFirstDifference(t *testing.T) {
	if n := firstDifference("a\nb\nc", "a\nb\nd"); n != 3 {
		t.Errorf("line %d", n)
	}
	if n := firstDifference("a\n", "a\nb"); n != 2 {
		t.Errorf("line %d", n)
	}
}

// writeWith writes a cassette with the one replayable attempt a.1 whose
// recording.json is rec, and opens it.
func writeWith(t *testing.T, rec string, extra map[string][]byte, refs ...RecordingRef) error {
	t.Helper()
	files := sampleFiles(rec)
	for k, v := range extra {
		files[k] = v
	}
	if refs == nil {
		refs = []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}}
	}
	dir := filepath.Join(t.TempDir(), "cas")
	if _, err := Write(dir, &Manifest{Format: Format, Recordings: refs}, files); err != nil {
		t.Fatal(err)
	}
	_, err := Open(dir)
	return err
}

// A cassette whose hashes are right but whose recordings are not sound is
// refused by Open, with an InvalidError (exit code 2), not at replay time.
func TestOpenRefusesUnsoundRecordings(t *testing.T) {
	ph := `"prompt_sha256":"` + sha256Hex([]byte("p")) + `"`
	head := `"task":"a","attempt":1,"replayable":true,`
	for name, tc := range map[string]struct {
		rec   string
		extra map[string][]byte
		refs  []RecordingRef
		want  string
	}{
		"exit without a code": {rec: `{` + head + `"end":{"kind":"exit"},` + ph + `}`, want: "records no exit code"},
		"no end":              {rec: `{` + head + ph + `}`, want: "records no end"},
		"unknown end":         {rec: `{` + head + `"end":{"kind":"vanished"},` + ph + `}`, want: `unknown end "vanished"`},
		"no prompt hash":      {rec: `{` + head + `"end":{"kind":"timeout"}}`, want: "no valid prompt sha256"},
		"other attempt":       {rec: `{"task":"a","attempt":2,"replayable":true,"end":{"kind":"timeout"},` + ph + `}`, want: "records task a attempt 2"},
		"replayable differs":  {rec: `{"task":"a","attempt":1,"replayable":false,"end":{"kind":"timeout"},` + ph + `}`, want: "replayable=true in the manifest"},
		"duplicate key": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "is recorded twice",
			refs: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}, {Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}}},
		"wrong directory": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "expected \"attempts/a.1\"",
			refs: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/b.1", Replayable: true}}},
		"unclean delta path": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "not a clean relative path",
			extra: map[string][]byte{"attempts/a.1/delta.json": []byte(`[{"path":"../x","after":{"hash":"` + sha256Hex(nil) + `","mode":420}}]`)}},
		"missing blob": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "is not in the cassette",
			extra: map[string][]byte{"attempts/a.1/delta.json": []byte(`[{"path":"x","after":{"hash":"` + sha256Hex([]byte("nope")) + `","mode":420}}]`)}},
		"blob name is a path": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "no valid content hash",
			extra: map[string][]byte{"attempts/a.1/delta.json": []byte(`[{"path":"x","after":{"hash":"../../x","mode":420}}]`)}},
		"duplicate delta path": {rec: `{` + head + `"end":{"kind":"timeout"},` + ph + `}`, want: "names x twice",
			extra: map[string][]byte{"attempts/a.1/delta.json": []byte(`[{"path":"x","after":{"link":"y"}},{"path":"x","after":{"link":"z"}}]`)}},
	} {
		err := writeWith(t, tc.rec, tc.extra, tc.refs...)
		var inv *InvalidError
		if !errors.As(err, &inv) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an InvalidError containing %q", name, err, tc.want)
		}
	}
	// A sound recording is accepted.
	if err := writeWith(t, `{`+head+`"end":{"kind":"exit","exit_code":1},`+ph+`}`, nil); err != nil {
		t.Errorf("sound recording: %v", err)
	}
}

// An exported manifest carries none of the fields of injection, so export
// writes the same bytes as before injection existed.
func TestExportManifestHasNoDerivedFields(t *testing.T) {
	dir, _ := writeSample(t)
	b, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"injections", "edited", "injected", "after_injection", "wait_seconds", "rollback_trees_unknown"} {
		if strings.Contains(string(b), `"`+k+`"`) {
			t.Errorf("manifest has %q:\n%s", k, b)
		}
	}
	if !strings.Contains(string(b), `"format": 1`) {
		t.Errorf("format:\n%s", b)
	}
}
