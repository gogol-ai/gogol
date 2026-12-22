package cassette

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// The end a cassette keeps of a check's log: whole when it fits, else at
// most MaxCheckOutput bytes from a line start, or the last MaxCheckOutput
// bytes of a line that is longer than that.
func TestTailOutput(t *testing.T) {
	small := []byte("one\ntwo\n")
	if got, cut := tailOutput(small); cut || !bytes.Equal(got, small) {
		t.Errorf("small: cut %v, %q", cut, got)
	}
	if got, cut := tailOutput(nil); cut || len(got) != 0 {
		t.Errorf("empty: cut %v, %q", cut, got)
	}
	exact := bytes.Repeat([]byte("x"), MaxCheckOutput)
	if got, cut := tailOutput(exact); cut || len(got) != MaxCheckOutput {
		t.Errorf("at the limit: cut %v, %d bytes", cut, len(got))
	}
	// 1 MiB of lines of 100 bytes.
	line := append(bytes.Repeat([]byte("y"), 99), '\n')
	long := bytes.Repeat(line, (1<<20)/100)
	got, cut := tailOutput(long)
	if !cut || len(got) > MaxCheckOutput || len(got)%100 != 0 || !bytes.HasSuffix(long, got) || got[0] != 'y' {
		t.Errorf("lines: cut %v, %d bytes, starts %q", cut, len(got), got[:1])
	}
	if len(got) < MaxCheckOutput-100 {
		t.Errorf("lines: kept only %d bytes", len(got))
	}
	// One line of 1 MiB after a short one: its last MaxCheckOutput bytes.
	one := append([]byte("head\n"), bytes.Repeat([]byte("z"), 1<<20)...)
	got, cut = tailOutput(one)
	if !cut || len(got) != MaxCheckOutput || !bytes.HasSuffix(one, got) {
		t.Errorf("one line: cut %v, %d bytes", cut, len(got))
	}
	// A line start exactly at the cut is kept as it is.
	at := append(append([]byte("first\n"), bytes.Repeat([]byte("w"), MaxCheckOutput-1)...), '\n')
	got, cut = tailOutput(at)
	if !cut || len(got) != MaxCheckOutput || got[0] != 'w' {
		t.Errorf("line start at the cut: cut %v, %d bytes", cut, len(got))
	}
}

// writeChecked writes the sample cassette with the expected checks of
// attempt a.1 and the given extra files, and returns its directory.
func writeChecked(t *testing.T, checks []ExpectedCheck, extra map[string][]byte) string {
	t.Helper()
	files := sampleFiles(`{"task":"a","attempt":1,"replayable":true,"end":{"kind":"exit","exit_code":0},"prompt_sha256":"` + sha256Hex([]byte("p")) + `","delta_paths":0}`)
	for k, v := range extra {
		files[k] = v
	}
	dir := filepath.Join(t.TempDir(), "cas")
	m := &Manifest{Format: Format, SourceRun: "r1", Workflow: "wf", BaseCommit: "abc",
		Recordings: []RecordingRef{{Task: "a", Attempt: 1, Dir: "attempts/a.1", Replayable: true}},
		Expected: Expected{Status: "succeeded", Attempts: []ExpectedAttempt{
			{Task: "a", Attempt: 1, Agent: true, Outcome: "succeeded", Checks: checks}}}}
	if _, err := Write(dir, m, files); err != nil {
		t.Fatal(err)
	}
	return dir
}

func blue() []ExpectedCheck {
	return []ExpectedCheck{{Name: "blue", Outcome: "failed", ExitCode: intPtr(1), Command: "grep -qx blue colour.txt"}}
}

// Check data is verified when the cassette is opened: a cassette with it
// and one without it open; a file under checks/ that is not the output of
// an expected check, that the manifest does not list, that is a link or
// too large, a cut mark without its file and an unsafe check name are
// refused.
func TestOpenChecksCheckData(t *testing.T) {
	out, errf := "checks/a.1/blue/stdout.log", "checks/a.1/blue/stderr.log"
	good := map[string][]byte{out: []byte("the check expects blue\n"), errf: nil}
	if _, err := Open(writeChecked(t, blue(), good)); err != nil {
		t.Fatalf("with check data: %v", err)
	}
	if _, err := Open(writeChecked(t, []ExpectedCheck{{Name: "blue", Outcome: "failed", ExitCode: intPtr(1)}}, nil)); err != nil {
		t.Fatalf("without check data: %v", err)
	}
	cut := blue()
	cut[0].StdoutCut = true
	if _, err := Open(writeChecked(t, cut, good)); err != nil {
		t.Fatalf("cut with its file: %v", err)
	}

	for _, tc := range []struct {
		name   string
		checks []ExpectedCheck
		files  map[string][]byte
		want   string
	}{
		{"attempt the cassette does not expect", blue(), map[string][]byte{"checks/a.7/blue/stdout.log": []byte("x")}, "checks/a.7/blue/stdout.log is the output of no check"},
		{"check the attempt does not have", blue(), map[string][]byte{"checks/a.1/red/stdout.log": []byte("x")}, "checks/a.1/red/stdout.log is the output of no check"},
		{"file outside the layout", blue(), map[string][]byte{"checks/a.1/blue/notes.txt": []byte("x")}, "checks/a.1/blue/notes.txt is not a check output of the cassette layout"},
		{"file at the top of checks", blue(), map[string][]byte{"checks/stdout.log": []byte("x")}, "checks/stdout.log is not a check output of the cassette layout"},
		{"cut without output", cut, map[string][]byte{errf: nil}, "the check blue is marked as cut on stdout, but the cassette has no " + out},
		{"unsafe check name", []ExpectedCheck{{Name: "../workflow", Outcome: "failed"}}, nil, `the check name "../workflow" is not a valid name`},
		{"oversized", blue(), map[string][]byte{out: bytes.Repeat([]byte("x"), MaxCheckOutput+1)}, out + " is 65537 bytes; a check output is at most 65536"},
	} {
		_, err := Open(writeChecked(t, tc.checks, tc.files))
		if _, ok := err.(*InvalidError); !ok || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}

	// On disk, not in the manifest.
	dir := writeChecked(t, blue(), map[string][]byte{out: []byte("x\n")})
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(errf)), []byte("left behind\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), errf+" is not listed in the manifest") {
		t.Errorf("unlisted file: %v", err)
	}
	// A link to a file with the listed content.
	dir = writeChecked(t, blue(), map[string][]byte{out: []byte("x\n")})
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.log")
	os.WriteFile(elsewhere, []byte("x\n"), 0o644)
	p := filepath.Join(dir, filepath.FromSlash(out))
	os.Remove(p)
	if err := os.Symlink(elsewhere, p); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), out+" is not a regular file") {
		t.Errorf("link: %v", err)
	}
	// A directory of check output that is a link.
	dir = writeChecked(t, blue(), map[string][]byte{out: []byte("x\n")})
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(filepath.Join(dir, "checks", "a.1"), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, filepath.Join(dir, "checks", "a.1")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "checks/a.1 is not a regular file") {
		t.Errorf("linked directory: %v", err)
	}
}

// A check output edited by hand is refused until the cassette is re-hashed,
// and accepted after: its path does not depend on its content.
func TestRehashEditedCheckOutput(t *testing.T) {
	out := "checks/a.1/blue/stdout.log"
	dir := writeChecked(t, blue(), map[string][]byte{out: []byte("failed on build-7.corp\n")})
	p := filepath.Join(dir, filepath.FromSlash(out))
	if err := os.WriteFile(p, []byte("failed on a host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), out+" was changed after export") {
		t.Fatalf("edited: %v", err)
	}
	res, err := Rehash(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changes) != 1 || res.Changes[0] != "changed "+out {
		t.Errorf("changes: %v", res.Changes)
	}
	c, err := Open(dir)
	if err != nil || !c.Manifest.Edited {
		t.Fatalf("after rehash: %v", err)
	}
	if b, _ := c.Read(out); string(b) != "failed on a host\n" {
		t.Errorf("content: %q", b)
	}
	// A file that is no check output is still outside the layout.
	os.WriteFile(filepath.Join(dir, "checks", "a.1", "blue", "notes.txt"), []byte("x"), 0o644)
	if _, err := Rehash(dir); err == nil || !strings.Contains(err.Error(), "outside the cassette layout") {
		t.Errorf("rehash of a stray file: %v", err)
	}
}

// withChecks rewrites cassette c with check data: edit changes the manifest
// and adds files.
func withChecks(t *testing.T, c *Cassette, edit func(m *Manifest, files map[string][]byte)) *Cassette {
	t.Helper()
	files := map[string][]byte{}
	for name := range c.Manifest.Files {
		b, err := c.Read(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	m := c.Manifest
	edit(&m, files)
	dir := filepath.Join(t.TempDir(), "checked")
	if _, err := Write(dir, &m, files); err != nil {
		t.Fatal(err)
	}
	out, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// checkedSource is a cassette of task a with two attempts, each with a
// check "blue" whose stdout is marked as cut, and task b after it.
func checkedSource(t *testing.T) *Cassette {
	src := injectSource(t, nil, sampleTask{id: "a", runner: "claude", n: 2}, sampleTask{id: "b", runner: "claude", deps: []string{"a"}, n: 1})
	return withChecks(t, src, func(m *Manifest, files map[string][]byte) {
		for i := range m.Expected.Attempts {
			x := &m.Expected.Attempts[i]
			if x.Task != "a" {
				continue
			}
			x.Checks = []ExpectedCheck{{Name: "blue", Outcome: "succeeded", ExitCode: intPtr(0), Command: "grep blue colour.txt", StdoutCut: true}}
			files[checkFile("a", x.Attempt, "blue", streamStdout)] = []byte("output of attempt " + string(rune('0'+x.Attempt)) + "\n")
			files[checkFile("a", x.Attempt, "blue", streamStderr)] = nil
		}
	})
}

func checkFilesOf(c *Cassette) []string {
	var out []string
	for name := range c.Manifest.Files {
		if strings.HasPrefix(name, checksDir+"/") {
			out = append(out, name)
		}
	}
	return out
}

// An insert moves the check data of the attempts it renumbers with them,
// byte for byte, and gives the injected attempt none.
func TestInjectInsertMovesCheckData(t *testing.T) {
	src := checkedSource(t)
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 2, Mode: ModeInsert, Kind: FaultRateLimit, ResetsIn: 40 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	moved, ok := expectedAttempt(c.Manifest.Expected, "a", 3)
	if !ok || len(moved.Checks) != 1 {
		t.Fatalf("attempt 3: %+v", moved)
	}
	if ch := moved.Checks[0]; ch.Command != "grep blue colour.txt" || !ch.StdoutCut || ch.StderrCut {
		t.Errorf("moved check: %+v", ch)
	}
	if b, err := c.Read("checks/a.3/blue/stdout.log"); err != nil || string(b) != "output of attempt 2\n" {
		t.Errorf("moved stdout: %q, %v", b, err)
	}
	if b, err := c.Read("checks/a.3/blue/stderr.log"); err != nil || len(b) != 0 {
		t.Errorf("moved stderr: %q, %v", b, err)
	}
	if b, err := c.Read("checks/a.1/blue/stdout.log"); err != nil || string(b) != "output of attempt 1\n" {
		t.Errorf("attempt 1 stdout: %q, %v", b, err)
	}
	injected, ok := expectedAttempt(c.Manifest.Expected, "a", 2)
	if !ok || injected.Injected != FaultRateLimit || len(injected.Checks) != 0 {
		t.Errorf("injected attempt: %+v", injected)
	}
	for _, name := range checkFilesOf(c) {
		if strings.HasPrefix(name, "checks/a.2/") {
			t.Errorf("the injected attempt has check output: %s", name)
		}
	}
	if n := len(checkFilesOf(c)); n != 4 {
		t.Errorf("%d check files, want 4: %v", n, checkFilesOf(c))
	}
}

// A replace with a fault gogol made removes the replaced attempt's check
// output; a replace with a bad line keeps it with its command and cut mark.
func TestInjectReplaceCheckData(t *testing.T) {
	src := checkedSource(t)
	c, err := inject(t, src, InjectOptions{Task: "a", Attempt: 1, Mode: ModeReplace, Kind: FaultCut, Exit: intPtr(0)})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range checkFilesOf(c) {
		if strings.HasPrefix(name, "checks/a.1/") {
			t.Errorf("the replaced attempt's check output is still there: %s", name)
		}
	}
	for name := range c.Manifest.Files {
		if b, _ := c.Read(name); bytes.Contains(b, []byte("output of attempt 1")) {
			t.Errorf("%s holds the replaced attempt's check output", name)
		}
	}
	if x, _ := expectedAttempt(c.Manifest.Expected, "a", 1); len(x.Checks) != 0 {
		t.Errorf("replaced attempt expects checks: %+v", x.Checks)
	}
	if b, err := c.Read("checks/a.2/blue/stdout.log"); err != nil || string(b) != "output of attempt 2\n" {
		t.Errorf("attempt 2 stdout: %q, %v", b, err)
	}

	c, err = inject(t, src, InjectOptions{Task: "a", Attempt: 2, Mode: ModeReplace, Kind: FaultBadLine})
	if err != nil {
		t.Fatal(err)
	}
	x, _ := expectedAttempt(c.Manifest.Expected, "a", 2)
	if x.Injected != FaultBadLine || len(x.Checks) != 1 || x.Checks[0].Command != "grep blue colour.txt" || !x.Checks[0].StdoutCut {
		t.Errorf("bad-line attempt: %+v", x)
	}
	if b, err := c.Read("checks/a.2/blue/stdout.log"); err != nil || string(b) != "output of attempt 2\n" {
		t.Errorf("bad-line stdout: %q, %v", b, err)
	}
	if b, err := c.Read("checks/a.2/blue/stderr.log"); err != nil || len(b) != 0 {
		t.Errorf("bad-line stderr: %q, %v", b, err)
	}
}

// checkStore is a fakeStore whose attempts have checks.
type checkStore struct {
	fakeStore
	checks map[int64][]runmodel.CheckRecord
}

func (s checkStore) Checks(_ context.Context, id int64) ([]runmodel.CheckRecord, error) {
	return s.checks[id], nil
}

// compareChecks compares attempt a.1 with the recorded checks rec (whose
// output files are recFiles, by "check/stream") against the replayed checks
// rep (whose logs are repLogs, by "check/stream"; a missing key leaves the
// log unwritten). It returns the comparison and the state directory.
func compareChecks(t *testing.T, rec []ExpectedCheck, recFiles map[string]string, rep []runmodel.CheckRecord, repLogs map[string]string) (*Comparison, string) {
	t.Helper()
	extra := map[string][]byte{}
	for k, v := range recFiles {
		check, stream, _ := strings.Cut(k, "/")
		extra[checkFile("a", 1, check, stream)] = []byte(v)
	}
	c, err := Open(writeChecked(t, rec, extra))
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	worktree := filepath.Join(state, "worktrees", "r")
	for i := range rep {
		rep[i].N = i + 1
		rep[i].StdoutPath = filepath.Join("runs", "r", "logs", rep[i].Name+".stdout.log")
		rep[i].StderrPath = filepath.Join("runs", "r", "logs", rep[i].Name+".stderr.log")
		for stream, rel := range map[string]string{streamStdout: rep[i].StdoutPath, streamStderr: rep[i].StderrPath} {
			text, ok := repLogs[rep[i].Name+"/"+stream]
			if !ok {
				continue
			}
			p := filepath.Join(state, rel)
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(strings.ReplaceAll(text, "WORKTREE", worktree)), 0o644)
		}
		rep[i].Command = strings.ReplaceAll(rep[i].Command, "WORKTREE", worktree)
	}
	ph, err := NewPlaceholders(Values{Worktree: worktree, State: state, Repo: filepath.Join(state, "repo"), Home: filepath.Join(state, "home"), Run: "20261216-101010-abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	s := checkStore{fakeStore{run: runmodel.RunRecord{ID: "r", Status: runmodel.RunSucceeded},
		atts: []runmodel.AttemptRecord{{ID: 1, N: 1, Outcome: executor.OutcomeSucceeded}}}, map[int64][]runmodel.CheckRecord{1: rep}}
	cmp, err := Compare(context.Background(), s, c, "r", t.TempDir(), gitrepo.New(), &Replayer{c: c, ph: ph, stateDir: state, used: map[Key]bool{{Task: "a", Attempt: 1}: true}})
	if err != nil {
		t.Fatal(err)
	}
	return cmp, state
}

func lines(cmp *Comparison) string { return strings.Join(cmp.Lines(), "\n") }

func mustHave(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("lacks %q:\n%s", p, text)
		}
	}
}

func mustLack(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(text, p) {
			t.Errorf("holds %q:\n%s", p, text)
		}
	}
}

func ok(name, cmd string) ExpectedCheck {
	return ExpectedCheck{Name: name, Outcome: "succeeded", ExitCode: intPtr(0), Command: cmd}
}

func ran(name, cmd string, exit int) runmodel.CheckRecord {
	o := executor.OutcomeSucceeded
	if exit != 0 {
		o = executor.OutcomeFailed
	}
	return runmodel.CheckRecord{Name: name, Command: cmd, Outcome: o, ExitCode: intPtr(exit)}
}

// A check that passed in the recording and fails in the replay is shown
// with its command, both results, the end of both outputs and where they
// are; a check that did not diverge is not shown; the count of facts is
// that of the differing fact alone.
func TestCompareDivergedCheck(t *testing.T) {
	cmp, state := compareChecks(t,
		[]ExpectedCheck{ok("fmt", "gofmt -l ."), ok("unit", "go test ./...")},
		map[string]string{"fmt/stdout": "", "fmt/stderr": "", "unit/stdout": "ok  \tpkg\t0.1s\n", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("fmt", "gofmt -l .", 0), ran("unit", "go test ./...", 1)},
		map[string]string{"fmt/stdout": "", "fmt/stderr": "", "unit/stdout": "--- FAIL: TestX\nFAIL\n", "unit/stderr": ""})
	if len(cmp.Differences) != 1 {
		t.Fatalf("differences: %v", cmp.Differences)
	}
	text := lines(cmp)
	mustHave(t, text,
		"Replay: 1 fact differs from the recording",
		"a attempt 1: checks fmt succeeded (exit 0), unit succeeded (exit 0) recorded, fmt succeeded (exit 0), unit failed (exit 1) replayed",
		"check unit: go test ./...",
		"recorded succeeded (exit 0), replayed failed (exit 1)",
		"recorded stdout (last 1 of 1 line; checks/a.1/unit/stdout.log):",
		"| ok  \tpkg\t0.1s",
		"replayed stdout (last 2 of 2 lines; "+filepath.Join(state, "runs", "r", "logs", "unit.stdout.log")+"):",
		"| --- FAIL: TestX")
	mustLack(t, text, "check fmt", "gofmt", "stderr")
}

// Each stream of each side is shown as its end, as empty, or as not
// available; a cassette without check data gets the replayed side and one
// line saying the recording holds none.
func TestCompareEmptyMissingAndUnrecorded(t *testing.T) {
	// The recorded stdout was empty; the replay prints an error there.
	cmp, _ := compareChecks(t,
		[]ExpectedCheck{ok("unit", "run")}, map[string]string{"unit/stdout": "", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "run", 1)}, map[string]string{"unit/stdout": "boom\n", "unit/stderr": ""})
	text := lines(cmp)
	mustHave(t, text, "recorded stdout: empty (checks/a.1/unit/stdout.log)", "replayed stdout (last 1 of 1 line;", "| boom")
	mustLack(t, text, "stderr", "holds no")

	// Only the stderr of the recording is gone; the replayed stdout log is
	// missing.
	cmp, state := compareChecks(t,
		[]ExpectedCheck{ok("unit", "run")}, map[string]string{"unit/stdout": "fine\n"},
		[]runmodel.CheckRecord{ran("unit", "run", 1)}, map[string]string{"unit/stderr": "bad\n"})
	text = lines(cmp)
	mustHave(t, text,
		"recorded stdout (last 1 of 1 line; checks/a.1/unit/stdout.log):",
		"replayed stdout: the replayed log is missing ("+filepath.Join(state, "runs", "r", "logs", "unit.stdout.log")+")",
		"recorded stderr: the recording holds no stderr of this check",
		"replayed stderr (last 1 of 1 line;", "| bad")

	// A cassette exported before check output was recorded.
	cmp, _ = compareChecks(t,
		[]ExpectedCheck{{Name: "unit", Outcome: "succeeded", ExitCode: intPtr(0)}}, nil,
		[]runmodel.CheckRecord{ran("unit", "go test ./...", 1)}, map[string]string{"unit/stdout": "FAIL\n", "unit/stderr": ""})
	text = lines(cmp)
	mustHave(t, text, "check unit: go test ./...", "recorded output: the recording holds no output of this check", "replayed stdout (last 1 of 1 line;", "| FAIL")
	mustLack(t, text, "recorded stdout", "stderr")
}

// What is printed of a stream is bounded and cannot drive a terminal; the
// replayed side gets the placeholders of the recording.
func TestCompareBoundedAndEscaped(t *testing.T) {
	long := strings.Repeat("x", MaxCheckOutput-1) + "\n"
	many := strings.Repeat("line\n", 50)
	cmp, _ := compareChecks(t,
		[]ExpectedCheck{ok("unit", "cat @@GOGOL_WORKTREE@@/out")},
		map[string]string{"unit/stdout": long, "unit/stderr": "in @@GOGOL_WORKTREE@@/a\n"},
		[]runmodel.CheckRecord{ran("unit", "cat WORKTREE/out", 1)},
		map[string]string{"unit/stdout": many, "unit/stderr": "in WORKTREE/a \x1b[31mred\x1b[0m\x07\n"})
	text := lines(cmp)
	mustHave(t, text,
		"check unit: cat @@GOGOL_WORKTREE@@/out",
		"recorded stdout (last 1 of 1 line, cut to its last 4096 bytes; checks/a.1/unit/stdout.log):",
		"replayed stdout (last 20 of 50 lines;",
		"| in @@GOGOL_WORKTREE@@/a",
		`| in @@GOGOL_WORKTREE@@/a \x1b[31mred\x1b[0m\x07`)
	mustLack(t, text, "\x1b", "\x07", "recorded command", "replayed command")
	for _, l := range cmp.Lines() {
		if len(l) > shownBytes+64 {
			t.Errorf("a line of %d bytes", len(l))
		}
	}
	if n := strings.Count(text, "| line"); n != shownLines {
		t.Errorf("%d replayed lines shown, want %d", n, shownLines)
	}

	// A cut recording says so; a control character in a command is escaped.
	rec := ok("unit", "printf 'a\x1bb'")
	rec.StdoutCut = true
	cmp, _ = compareChecks(t, []ExpectedCheck{rec}, map[string]string{"unit/stdout": "tail\n", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "printf 'a\x1bb'", 1)}, map[string]string{"unit/stdout": "", "unit/stderr": ""})
	text = lines(cmp)
	mustHave(t, text, `check unit: printf 'a\x1bb'`, "of which the cassette holds only the end; checks/a.1/unit/stdout.log", "replayed stdout: empty")
	mustLack(t, text, "\x1b")
}

// Commands that differ are both printed; a scrubbed recorded command is
// said to be scrubbed; a check on one side only is named.
func TestCompareCommandsAndOneSidedChecks(t *testing.T) {
	cmp, _ := compareChecks(t,
		[]ExpectedCheck{ok("unit", "grep -qx ok out")}, map[string]string{"unit/stdout": "", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "grep -qx done out", 1)}, map[string]string{"unit/stdout": "", "unit/stderr": ""})
	text := lines(cmp)
	mustHave(t, text, "check unit:\n", "recorded command: grep -qx ok out", "replayed command: grep -qx done out",
		"replayed output: empty (", "unit.stdout.log, ", "unit.stderr.log)")
	mustLack(t, text, "scrubbed", "recorded stdout", "replayed stdout", "recorded stderr")

	cmp, _ = compareChecks(t,
		[]ExpectedCheck{ok("unit", "curl "+PhScrubbed)}, map[string]string{"unit/stdout": "", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "curl build-7.corp", 1)}, map[string]string{"unit/stdout": "", "unit/stderr": ""})
	mustHave(t, lines(cmp), "recorded command: curl "+PhScrubbed, "replayed command: curl build-7.corp", "the recorded command was scrubbed (--scrub), so the two cannot be compared")

	// The replay stopped at the first failing check: "unit" did not run.
	cmp, _ = compareChecks(t,
		[]ExpectedCheck{ok("fmt", "gofmt -l ."), ok("unit", "go test ./...")},
		map[string]string{"fmt/stdout": "", "fmt/stderr": "", "unit/stdout": "ok\n", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("fmt", "gofmt -l .", 1)}, map[string]string{"fmt/stdout": "a.go\n", "fmt/stderr": ""})
	text = lines(cmp)
	mustHave(t, text, "check fmt: gofmt -l .", "| a.go", "check unit: go test ./...", "recorded succeeded (exit 0), not run in the replay", "| ok")

	// A check the recording does not have.
	cmp, _ = compareChecks(t,
		[]ExpectedCheck{ok("fmt", "gofmt -l .")}, map[string]string{"fmt/stdout": "", "fmt/stderr": ""},
		[]runmodel.CheckRecord{ran("fmt", "gofmt -l .", 0), ran("lint", "lint .", 0)},
		map[string]string{"fmt/stdout": "", "fmt/stderr": "", "lint/stdout": "clean\n", "lint/stderr": ""})
	text = lines(cmp)
	mustHave(t, text, "check lint: lint .", "not in the recording, replayed succeeded (exit 0)", "| clean")
	mustLack(t, text, "check fmt")
}

// The recorded checks with the recorded results in another order are a
// difference, named as an order, with no command or output.
func TestCompareChecksInAnotherOrder(t *testing.T) {
	cmp, _ := compareChecks(t,
		[]ExpectedCheck{ok("fmt", "gofmt -l ."), ok("unit", "go test ./...")},
		map[string]string{"fmt/stdout": "f\n", "fmt/stderr": "", "unit/stdout": "u\n", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "go test ./...", 0), ran("fmt", "gofmt -l .", 0)},
		map[string]string{"fmt/stdout": "f\n", "fmt/stderr": "", "unit/stdout": "u\n", "unit/stderr": ""})
	if cmp.Matches || len(cmp.Differences) != 1 {
		t.Fatalf("matches %v, differences %v", cmp.Matches, cmp.Differences)
	}
	text := lines(cmp)
	mustHave(t, text,
		"a attempt 1: checks fmt succeeded (exit 0), unit succeeded (exit 0) recorded, unit succeeded (exit 0), fmt succeeded (exit 0) replayed",
		"the checks ran in another order; no check's result differs")
	mustLack(t, text, "check fmt", "check unit", "stdout", "gofmt")
}

// Output and command are not compared: a check with the recorded result is
// no difference whatever it printed.
func TestCompareIgnoresOutputOfMatchingChecks(t *testing.T) {
	cmp, _ := compareChecks(t,
		[]ExpectedCheck{ok("unit", "go test ./...")}, map[string]string{"unit/stdout": "ok  \tpkg\t0.1s\n", "unit/stderr": ""},
		[]runmodel.CheckRecord{ran("unit", "go test -count=1 ./...", 0)}, map[string]string{"unit/stdout": "ok  \tpkg\t7.9s\n", "unit/stderr": "warning\n"})
	if !cmp.Matches || len(cmp.Differences) != 0 || len(cmp.Details) != 0 {
		t.Fatalf("matches %v, differences %v, details %v\n%s", cmp.Matches, cmp.Differences, cmp.Details, lines(cmp))
	}
}

func TestEscape(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttab":   "plain\ttab",
		"a\x1b[0mb":    `a\x1b[0mb`,
		"cr\rlf\n":     `cr\x0dlf\x0a`,
		"del\x7f":      `del\x7f`,
		"bad\xff":      `bad\xff`,
		"c1\u009b":     `c1\u009b`,
		"юникод ✓ ok":  "юникод ✓ ok",
		"nul\x00byte":  `nul\x00byte`,
		"bell\x07done": `bell\x07done`,
	} {
		if got := escape(in); got != want {
			t.Errorf("escape(%q) = %q, want %q", in, got, want)
		}
	}
}

// A task id and a check name may hold dots, as a workflow allows: such a
// cassette opens, an insert moves its check data, and a hand edit is
// re-hashed. A cassette without check output whose check has such a name
// opens as it did before check output was recorded.
func TestCheckDataOfDottedNames(t *testing.T) {
	src := injectSource(t, nil, sampleTask{id: "unit.v2", runner: "claude", n: 2}, sampleTask{id: "b", runner: "claude", deps: []string{"unit.v2"}, n: 1})
	old := withChecks(t, src, func(m *Manifest, files map[string][]byte) {
		for i := range m.Expected.Attempts {
			m.Expected.Attempts[i].Checks = []ExpectedCheck{{Name: "go.vet", Outcome: "succeeded", ExitCode: intPtr(0)}}
		}
	})
	if n := len(checkFilesOf(old)); n != 0 {
		t.Fatalf("a cassette without check output has %d check files", n)
	}
	c := withChecks(t, src, func(m *Manifest, files map[string][]byte) {
		for i := range m.Expected.Attempts {
			x := &m.Expected.Attempts[i]
			if x.Task != "unit.v2" {
				continue
			}
			x.Checks = []ExpectedCheck{{Name: "go.vet", Outcome: "succeeded", ExitCode: intPtr(0), Command: "go vet ./..."}}
			files[checkFile(x.Task, x.Attempt, "go.vet", streamStdout)] = []byte("attempt " + string(rune('0'+x.Attempt)) + "\n")
		}
	})
	out, err := inject(t, c, InjectOptions{Task: "unit.v2", Attempt: 2, Mode: ModeInsert, Kind: FaultRateLimit, ResetsIn: 40 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := out.Read("checks/unit.v2.3/go.vet/stdout.log"); err != nil || string(b) != "attempt 2\n" {
		t.Errorf("moved: %q, %v", b, err)
	}
	if _, listed := out.Manifest.Files["checks/unit.v2.2/go.vet/stdout.log"]; listed {
		t.Error("the injected attempt has check output")
	}
	p := filepath.Join(out.Dir, "checks", "unit.v2.1", "go.vet", "stdout.log")
	if err := os.WriteFile(p, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Rehash(out.Dir); err != nil {
		t.Fatalf("rehash: %v", err)
	}
	if again, err := Open(out.Dir); err != nil {
		t.Fatalf("after rehash: %v", err)
	} else if b, _ := again.Read("checks/unit.v2.1/go.vet/stdout.log"); string(b) != "edited\n" {
		t.Errorf("edited: %q", b)
	}
}

// What is put in a file's place is refused before it is read: a pipe would
// block the open, a device never ends, and a file larger than the limit is
// not loaded. The same holds for a file of a recording.
func TestOpenDoesNotReadSpecialFiles(t *testing.T) {
	out := "checks/a.1/blue/stdout.log"
	replace := func(t *testing.T, name string, with func(p string) error) string {
		t.Helper()
		dir := writeChecked(t, blue(), map[string][]byte{out: []byte("x\n")})
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := with(p); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	fifo := func(p string) error { return syscall.Mkfifo(p, 0o644) }
	zero := func(p string) error { return os.Symlink("/dev/zero", p) }
	huge := func(p string) error {
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Truncate(1 << 40) // sparse: nothing is written
	}
	for _, tc := range []struct {
		name, file string
		with       func(string) error
		want       string
	}{
		{"pipe as check output", out, fifo, out + " is not a regular file"},
		{"link to a device as check output", out, zero, out + " is not a regular file"},
		{"huge check output", out, huge, out + " is 1099511627776 bytes; a check output is at most 65536"},
		{"pipe as a stream", "attempts/a.1/stdout.log", fifo, "attempts/a.1/stdout.log: not a regular file"},
		{"link to a device as a stream", "attempts/a.1/stdout.log", zero, "attempts/a.1/stdout.log: not a regular file"},
		{"pipe as the manifest", ManifestName, fifo, ManifestName + ": not a regular file"},
		{"link to a device as the manifest", ManifestName, zero, ManifestName + ": not a regular file"},
	} {
		dir := replace(t, tc.file, tc.with)
		done := make(chan error, 1)
		go func() { _, err := Open(dir); done <- err }()
		select {
		case err := <-done:
			if _, ok := err.(*InvalidError); !ok || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: Open did not return", tc.name)
		}
	}
	// rehash refuses a check output over the limit without reading it.
	dir := replace(t, out, huge)
	if _, err := Rehash(dir); err == nil || !strings.Contains(err.Error(), out+" is 1099511627776 bytes; a check output is at most 65536") {
		t.Errorf("rehash of a huge check output: %v", err)
	}
	dir = replace(t, out, fifo)
	if _, err := Rehash(dir); err == nil || !strings.Contains(err.Error(), out+" is not a regular file") {
		t.Errorf("rehash of a pipe: %v", err)
	}
	// rehash does not wait for or read a manifest that is no regular file.
	for name, with := range map[string]func(string) error{"pipe": fifo, "link to a device": zero} {
		dir := replace(t, ManifestName, with)
		done := make(chan error, 1)
		go func() { _, err := Rehash(dir); done <- err }()
		select {
		case err := <-done:
			if _, ok := err.(*RefusedError); !ok || !strings.Contains(err.Error(), ManifestName+": not a regular file") {
				t.Errorf("rehash with a %s as the manifest: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("rehash with a %s as the manifest did not return", name)
		}
	}
}
