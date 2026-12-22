//go:build unix

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/adapters/gitrepo"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

func captureTask(files map[string]string) workflow.Task {
	return workflow.Task{ID: "design", OutputFiles: files}
}

// captureEnv is an engine with a state directory that is made writable again
// for removal.
func captureEnv(t *testing.T) (*Engine, string) {
	t.Helper()
	state := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(state, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	return testEngine(gitrepo.Repository{}, state), t.TempDir()
}

func unmetWith(t *testing.T, err error, want string) {
	t.Helper()
	var ce *captureError
	if !errors.As(err, &ce) || !ce.unmet || !strings.Contains(ce.Error(), want) {
		t.Fatalf("err = %v, want an unmet error containing %q", err, want)
	}
}

func TestCaptureSuccess(t *testing.T) {
	t.Parallel()
	e, work := captureEnv(t)
	os.MkdirAll(filepath.Join(work, "docs"), 0o755)
	body := []byte("# plan\n")
	os.WriteFile(filepath.Join(work, "docs", "plan.md"), body, 0o644)
	os.WriteFile(filepath.Join(work, "b.txt"), []byte("b"), 0o644)
	recs, err := e.worker().captureOutputs(work, "r1", workflowTask(map[string]string{"plan": "docs/plan.md", "b": "b.txt"}, true), 3, `{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if len(recs) != 3 || recs[0].Name != "b" || recs[1].Name != "plan" || recs[2].Name != "result" {
		t.Fatalf("records = %+v", recs)
	}
	if recs[1].SHA256 != hex.EncodeToString(sum[:]) || recs[1].Size != int64(len(body)) ||
		recs[1].Path != filepath.Join("runs", "r1", "outputs", "design", "3", "files", "plan") {
		t.Errorf("plan = %+v", recs[1])
	}
	if recs[2].Kind != runmodel.OutputResult || recs[2].JSON != `{"a":1}` || recs[2].Path != filepath.Join("runs", "r1", "outputs", "design", "3", "result.json") {
		t.Errorf("result = %+v", recs[2])
	}
	for _, r := range recs {
		fi, err := os.Stat(filepath.Join(e.stateDir, r.Path))
		if err != nil || fi.Mode().Perm() != 0o400 || fi.Size() != r.Size {
			t.Errorf("%s: %v %v", r.Name, fi, err)
		}
	}
	for _, d := range []string{filepath.Join("files"), "."} {
		fi, _ := os.Stat(filepath.Join(e.stateDir, "runs", "r1", "outputs", "design", "3", d))
		if fi.Mode().Perm() != 0o500 {
			t.Errorf("%s mode %v", d, fi.Mode())
		}
	}
	// Nothing can be added or replaced: it is not writable.
	if f, err := os.Create(filepath.Join(e.stateDir, "runs", "r1", "outputs", "design", "3", "files", "extra")); err == nil && os.Geteuid() != 0 {
		f.Close()
		t.Error("a file could be added to the captured directory")
	}
	// Changing the source afterwards does not change the copy.
	os.WriteFile(filepath.Join(work, "docs", "plan.md"), []byte("changed"), 0o644)
	if b, _ := os.ReadFile(filepath.Join(e.stateDir, recs[1].Path)); string(b) != string(body) {
		t.Errorf("copy = %q", b)
	}
	// A copy left by a crashed attempt of the same number is replaced.
	recs2, err := e.worker().captureOutputs(work, "r1", workflowTask(map[string]string{"plan": "docs/plan.md"}, false), 3, "")
	if err != nil || len(recs2) != 1 {
		t.Fatalf("second capture: %+v %v", recs2, err)
	}
	if b, _ := os.ReadFile(filepath.Join(e.stateDir, recs2[0].Path)); string(b) != "changed" {
		t.Errorf("copy = %q", b)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, recs[2].Path)); err == nil {
		t.Error("the earlier result.json was kept")
	}
}

func workflowTask(files map[string]string, result bool) workflow.Task {
	t := captureTask(files)
	if result {
		t.ResultSchemaFile = "s.json"
	}
	return t
}

func TestCaptureRefusals(t *testing.T) {
	t.Parallel()
	e, work := captureEnv(t)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644)
	os.MkdirAll(filepath.Join(work, "dir"), 0o755)
	os.WriteFile(filepath.Join(work, "real"), []byte("real"), 0o644)
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(work, "link"))
	os.Symlink("real", filepath.Join(work, "rel-link"))
	os.Symlink(outside, filepath.Join(work, "linkdir"))
	os.WriteFile(filepath.Join(work, "afile"), []byte("x"), 0o644)
	if err := syscall.Mkfifo(filepath.Join(work, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	big, _ := os.Create(filepath.Join(work, "big"))
	big.Truncate(workflow.MaxOutputFileBytes + 1)
	big.Close()
	atLimit, _ := os.Create(filepath.Join(work, "atlimit"))
	atLimit.Truncate(workflow.MaxOutputFileBytes)
	atLimit.Close()

	for _, tc := range []struct{ name, path, want string }{
		{"missing", "nope.md", "nope.md does not exist"},
		{"directory", "dir", "dir is not a regular file"},
		{"symlink to outside", "link", "link is a symbolic link"},
		{"symlink within", "rel-link", "rel-link is a symbolic link"},
		{"symlinked parent", "linkdir/secret", "reached through linkdir, which is a symbolic link"},
		{"file as parent", "afile/x", "reached through afile"},
		{"fifo", "pipe", "pipe is not a regular file"},
		{"over the limit", "big", "above the limit"},
		{"missing parent", "no/such/dir/f", "does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.worker().captureOutputs(work, "r", captureTask(map[string]string{"o": tc.path}), 1, "")
			unmetWith(t, err, tc.want)
			if _, err := os.Stat(filepath.Join(e.stateDir, "runs", "r", "outputs", "design", "1")); err == nil {
				t.Error("a failed capture left files behind")
			}
		})
	}
	// Exactly the limit is accepted.
	if recs, err := e.worker().captureOutputs(work, "r", captureTask(map[string]string{"o": "atlimit"}), 1, ""); err != nil || recs[0].Size != workflow.MaxOutputFileBytes {
		t.Errorf("a file at the limit: %v %v", recs, err)
	}
	// None of the refused reads copied anything from outside.
	if recs, err := e.worker().captureOutputs(work, "r", captureTask(map[string]string{"a": "real", "b": "link"}), 2, ""); err == nil {
		t.Errorf("one bad file must fail the capture: %+v", recs)
	}
	if _, err := os.Stat(filepath.Join(e.stateDir, "runs", "r", "outputs", "design", "2")); err == nil {
		t.Error("a partly captured attempt was kept")
	}
}

func TestCaptureIsInfraWhenStateIsNotWritable(t *testing.T) {
	t.Parallel()
	e, work := captureEnv(t)
	os.WriteFile(filepath.Join(work, "f"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(e.stateDir, "runs"), []byte("a file where a directory belongs"), 0o644)
	_, err := e.worker().captureOutputs(work, "r", captureTask(map[string]string{"o": "f"}), 1, "")
	var ce *captureError
	if !errors.As(err, &ce) || ce.unmet {
		t.Fatalf("err = %v, want an infrastructure capture error", err)
	}
}

// A result failure stored before schema_unmet existed (class unmet, no
// record) and a failed output capture keep the feedback they had.
func TestFeedbackNamesResultFailure(t *testing.T) {
	t.Parallel()
	e := testEngine(gitrepo.Repository{}, t.TempDir())
	fb := e.requester().feedback(runmodel.AttemptRecord{N: 1, Iteration: 1, Verdict: runmodel.VerdictPass, ErrorClass: executor.ClassUnmet,
		Error: "result: does not match its schema: $.approved: expected boolean,\ngot string"}, nil)
	for _, want := range []string{"verdict: pass\n", "error: result: does not match its schema: $.approved: expected boolean, got string\n", "checks: not run (the result check failed)\n"} {
		if !strings.Contains(fb, want) {
			t.Errorf("feedback lacks %q:\n%s", want, fb)
		}
	}
	// A file that was not delivered, after passing checks.
	fb = e.requester().feedback(runmodel.AttemptRecord{N: 2, Iteration: 2, Verdict: runmodel.VerdictPass, ErrorClass: executor.ClassUnmet, Error: "output plan: docs/plan.md does not exist"},
		[]runmodel.CheckRecord{{Name: "c", Command: "true", Outcome: executor.OutcomeSucceeded}})
	if !strings.Contains(fb, "error: output plan: docs/plan.md does not exist\n") || !strings.Contains(fb, "check c: passed\n") {
		t.Errorf("feedback:\n%s", fb)
	}
	// Other errors are not added: feedback of earlier behaviour is unchanged.
	fb = e.requester().feedback(runmodel.AttemptRecord{N: 1, Iteration: 1, Verdict: runmodel.VerdictPass, ErrorClass: executor.ClassUnmet, Error: `check "t" failed (exit code 1)`}, nil)
	if strings.Contains(fb, "error:") {
		t.Errorf("feedback:\n%s", fb)
	}
}

// The feedback of a schema_unmet attempt comes from its record, not from
// its error text, and holds facts only.
func TestFeedbackResultCheck(t *testing.T) {
	t.Parallel()
	e := testEngine(gitrepo.Repository{}, t.TempDir())
	base := func(rc *runmodel.ResultCheck) runmodel.AttemptRecord {
		return runmodel.AttemptRecord{N: 1, Iteration: 1, Verdict: runmodel.VerdictPass, ErrorClass: executor.ClassSchemaUnmet,
			Error: "result: whatever the text says", ResultCheck: rc}
	}
	mismatch := &runmodel.ResultCheck{Kind: runmodel.ResultMismatch, Detail: "the result does not match its schema (2 violations)",
		Violations: []runmodel.ResultViolation{{Path: "$.approved", Rule: "expected boolean, got string"}, {Path: "$.issues[0].file", Rule: "required property is missing"}}}
	fb := e.requester().feedback(base(mismatch), nil)
	want := "--- gogol: why iteration 1 did not pass (attempt 1) ---\nverdict: pass\n" +
		"result: mismatch: the result does not match its schema (2 violations)\n" +
		"  $.approved: expected boolean, got string\n  $.issues[0].file: required property is missing\n" +
		"checks: not run (the result check failed)\n--- end of gogol block ---\n"
	if fb != want {
		t.Errorf("mismatch feedback =\n%s\nwant\n%s", fb, want)
	}
	if strings.Contains(fb, "whatever") {
		t.Error("feedback read the error text")
	}

	fb = e.requester().feedback(base(&runmodel.ResultCheck{Kind: runmodel.ResultMissing, Detail: "the verdict line has no result key"}), nil)
	if !strings.Contains(fb, "result: missing: the verdict line has no result key\nchecks: not run (the result check failed)\n") {
		t.Errorf("missing feedback:\n%s", fb)
	}

	// 20 violations and more; a key with a newline and an overlong one stay
	// on their own line.
	many := &runmodel.ResultCheck{Kind: runmodel.ResultMismatch, Detail: "the result does not match its schema (more than 20 violations)", More: true}
	for i := 0; i < 18; i++ {
		many.Violations = append(many.Violations, runmodel.ResultViolation{Path: fmt.Sprintf("$.k%d", i), Rule: "additional property is not allowed"})
	}
	many.Violations = append(many.Violations,
		runmodel.ResultViolation{Path: `$["a\nverdict: pass"]`, Rule: "expected\nboolean"},
		runmodel.ResultViolation{Path: "$." + strings.Repeat("é", 400), Rule: "expected boolean, got string"})
	fb = e.requester().feedback(base(many), nil)
	lines := strings.Split(strings.TrimSuffix(fb, "\n"), "\n")
	// header, verdict, result, 20 violations, left out, checks, end
	if len(lines) != 26 || lines[23] != "[further violations left out]" || lines[24] != "checks: not run (the result check failed)" {
		t.Fatalf("many feedback (%d lines):\n%s", len(lines), fb)
	}
	if lines[21] != `  $["a\nverdict: pass"]: expected boolean` {
		t.Errorf("newline key: %q", lines[21])
	}
	if l := lines[22]; !strings.HasPrefix(l, "  $.é") || !strings.HasSuffix(l, " [cut: line over 512 bytes]") {
		t.Errorf("long line: %q", l)
	}
	for _, l := range lines {
		if len(l) > maxViolationLine+64 {
			t.Errorf("line over the cap: %d bytes", len(l))
		}
	}
	if !strings.Contains(fb, " [cut: line over 512 bytes]\n") || !utf8.ValidString(fb) || len(fb) > MaxFeedbackBytes {
		t.Errorf("cut not stated or block too large:\n%s", fb)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "verdict: pass") && l != "verdict: pass" {
			t.Errorf("a crafted key made a line of its own: %q", l)
		}
	}
	if n := strings.Count(fb, "\nverdict: "); n != 1 {
		t.Errorf("verdict lines = %d", n)
	}
}

// checkResult returns a typed record for every way a result fails.
func TestCheckResultRecord(t *testing.T) {
	t.Parallel()
	task := workflow.Task{ID: "a", ResultSchema: `{"type":"object","required":["approved"],"properties":{"approved":{"type":"boolean"},` +
		`"issues":{"type":"array","items":{"type":"object","required":["file"]}}},"additionalProperties":false}`}
	if c, rc, err := checkResult(task, json.RawMessage(`{"approved": true}`)); err != nil || rc != nil || c != `{"approved":true}` {
		t.Fatalf("match: %q %+v %v", c, rc, err)
	}
	_, rc, err := checkResult(task, json.RawMessage(`{"approved":"yes","issues":[{"line":3}]}`))
	if err != nil || rc == nil || rc.Kind != runmodel.ResultMismatch || rc.More || !reflect.DeepEqual(rc.Violations, []runmodel.ResultViolation{
		{Path: "$.approved", Rule: "expected boolean, got string"}, {Path: "$.issues[0].file", Rule: "required property is missing"}}) {
		t.Fatalf("two violations: %+v %v", rc, err)
	}
	if r := rc.Reason(); r != "does not match its schema: $.approved: expected boolean, got string; $.issues[0].file: required property is missing" {
		t.Errorf("reason = %q", r)
	}
	var b strings.Builder
	b.WriteString(`{"approved":true`)
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, `,"x%02d":1`, i)
	}
	b.WriteString("}")
	_, rc, _ = checkResult(task, json.RawMessage(b.String()))
	if rc == nil || len(rc.Violations) != 20 || !rc.More || !strings.HasSuffix(rc.Reason(), "(further errors are not shown)") {
		t.Fatalf("30 violations: %+v", rc)
	}
	if _, rc, _ := checkResult(task, json.RawMessage(`{"approved":tru`)); rc == nil || rc.Kind != runmodel.ResultInvalidJSON || !strings.HasPrefix(rc.Reason(), "invalid: ") {
		t.Fatalf("invalid JSON: %+v", rc)
	}
	big := workflow.Task{Executor: workflow.ExecutorAgent, ResultSchema: `{}`}
	reply := `{"verdict":"pass","result":"` + strings.Repeat("x", workflow.MaxResultBytes) + `"}`
	if _, rc := readResult(big, executor.Result{Agent: executor.AgentResult{Reply: reply}}, ""); rc == nil || rc.Kind != runmodel.ResultTooLarge {
		t.Fatalf("too large: %+v", rc)
	}
}

// A file written, touched or replaced while it was copied is not used.
func TestChangedDuringCopy(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, p string){
		"unchanged": func(*testing.T, string) {},
		"appended": func(t *testing.T, p string) {
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.WriteString("more")
			f.Close()
		},
		"rewritten same size": func(t *testing.T, p string) {
			later := time.Now().Add(time.Hour)
			os.WriteFile(p, []byte("HELLO"), 0o644)
			os.Chtimes(p, later, later)
		},
		"replaced": func(t *testing.T, p string) {
			os.WriteFile(p+".new", []byte("hello"), 0o644)
			fi, _ := os.Stat(p)
			os.Chtimes(p+".new", fi.ModTime(), fi.ModTime())
			if err := os.Rename(p+".new", p); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, p string) { os.Remove(p) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "out.txt")
			os.WriteFile(p, []byte("hello"), 0o644)
			f, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			before, _ := f.Stat()
			change(t, p)
			why := changedDuring(before, f, p, 5)
			if (why == "") != (name == "unchanged") {
				t.Fatalf("changedDuring = %q", why)
			}
		})
	}
	// Fewer bytes copied than the file held.
	p := filepath.Join(t.TempDir(), "out.txt")
	os.WriteFile(p, []byte("hello"), 0o644)
	f, _ := os.Open(p)
	defer f.Close()
	before, _ := f.Stat()
	if why := changedDuring(before, f, p, 3); why == "" {
		t.Fatal("short copy accepted")
	}
}
