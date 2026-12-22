package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/jsonschema"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Task outputs and inputs: the result a task reports is read and
// checked after its pass verdict, its files are copied into the state
// directory after its checks pass, and dependents receive the captured
// copies, which nothing can change any more.

// ResultName is the name of a task's result among its outputs.
const ResultName = "result"

// outputsDirRel is where the outputs of an attempt are stored, relative to
// the state directory: files/<name> and result.json.
func outputsDirRel(runID, taskID string, attempt int) string {
	return filepath.Join("runs", runID, "outputs", taskID, fmt.Sprint(attempt))
}

func resultMissing(detail string) *runmodel.ResultCheck {
	return &runmodel.ResultCheck{Kind: runmodel.ResultMissing, Detail: detail}
}

func resultTooLarge(detail string) *runmodel.ResultCheck {
	return &runmodel.ResultCheck{Kind: runmodel.ResultTooLarge, Detail: detail}
}

// resultFromLine reads the result key of a JSON object line, or says why
// there is none.
func resultFromLine(line, where string) (json.RawMessage, *runmodel.ResultCheck) {
	if !strings.HasPrefix(line, "{") || !runmodel.SingleObject(line) {
		return nil, resultMissing("the last line of " + where + " is not a JSON object with a result key")
	}
	var v struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &v); err != nil || v.Result == nil {
		return nil, resultMissing("the last line of " + where + " has no result key")
	}
	return v.Result, nil
}

// boundedResult is raw, or that it is larger than a result may be.
func boundedResult(raw json.RawMessage) (json.RawMessage, *runmodel.ResultCheck) {
	if len(raw) > workflow.MaxResultBytes {
		return nil, resultTooLarge(fmt.Sprintf("%d bytes, at most %d allowed", len(raw), workflow.MaxResultBytes))
	}
	return raw, nil
}

// readResult reads the result of an attempt that passed: from the verdict
// line of an agent's reply, from the last line of a shell command's
// standard output. The check is nil when there is one.
func readResult(t workflow.Task, res executor.Result, stdoutPath string) (json.RawMessage, *runmodel.ResultCheck) {
	if t.Caps().Verdict {
		_, _, raw := runmodel.ParseVerdictResult(res.Agent.Reply)
		if raw == nil {
			return nil, resultMissing("the verdict line has no result key")
		}
		return boundedResult(raw)
	}
	if res.Truncated {
		return nil, resultMissing("standard output was truncated at the log size limit, so its last line is lost")
	}
	// The result is the last line; a line longer than a result and its
	// wrapper cannot hold one, so only the tail is read.
	const window = workflow.MaxResultBytes + 4096
	f, err := os.Open(stdoutPath)
	if err != nil {
		return nil, resultMissing("standard output cannot be read: " + err.Error())
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, resultMissing("standard output cannot be read: " + err.Error())
	}
	size := fi.Size()
	off := max(size-window, 0)
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, resultMissing("standard output cannot be read: " + err.Error())
	}
	line := runmodel.LastLine(string(buf))
	if off > 0 && !bytes.Contains(bytes.TrimRight(buf, " \t\r\n"), []byte("\n")) {
		// The line starts before the window.
		return nil, resultTooLarge(fmt.Sprintf("the last line of standard output is over %d bytes", window))
	}
	raw, rc := resultFromLine(line, "standard output")
	if rc != nil {
		return nil, rc
	}
	return boundedResult(raw)
}

// checkResult validates a result against the task's frozen schema. It
// returns the result as compact JSON, or what the check found. A schema
// that is missing or unusable is an error of the run, not a mismatch.
func checkResult(t workflow.Task, raw json.RawMessage) (compact string, rc *runmodel.ResultCheck, err error) {
	if t.ResultSchema == "" {
		return "", nil, fmt.Errorf("task %q declares a result but its snapshot holds no schema", t.ID)
	}
	schema, err := jsonschema.Compile([]byte(t.ResultSchema))
	if err != nil {
		return "", nil, fmt.Errorf("task %q: result schema: %w", t.ID, err)
	}
	v, err := jsonschema.Decode(raw)
	if err != nil {
		return "", &runmodel.ResultCheck{Kind: runmodel.ResultInvalidJSON, Detail: err.Error()}, nil
	}
	if errs, more := schema.ValidateMore(v); len(errs) > 0 {
		n := fmt.Sprintf("%d violations", len(errs))
		switch {
		case more:
			n = fmt.Sprintf("more than %d violations", len(errs))
		case len(errs) == 1:
			n = "1 violation"
		}
		rc := &runmodel.ResultCheck{Kind: runmodel.ResultMismatch, More: more, Detail: "the result does not match its schema (" + n + ")"}
		for _, e := range errs {
			rc.Violations = append(rc.Violations, runmodel.ResultViolation{Path: e.Path, Rule: e.Msg})
		}
		return "", rc, nil
	}
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return "", &runmodel.ResultCheck{Kind: runmodel.ResultInvalidJSON, Detail: err.Error()}, nil
	}
	return b.String(), nil, nil
}

// captureError is why outputs could not be captured. An unmet error is the
// work's: a declared file that is missing, not a regular file, reached
// through a link or too large. Otherwise gogol could not write its copy.
type captureError struct {
	name string
	msg  string
	// unmet: the work did not deliver what it declared.
	unmet bool
}

func (c *captureError) Error() string { return "output " + c.name + ": " + c.msg }

// captureOutputs copies the declared files of an attempt out of workDir into
// the state directory and stores the result beside them, read-only. result
// is compact JSON ("" for a task without a result). It returns the records
// to store, or a *captureError; nothing is left behind on error.
func (w *worker) captureOutputs(workDir, runID string, t workflow.Task, attempt int, result string) (recs []runmodel.OutputRecord, err error) {
	rel := outputsDirRel(runID, t.ID, attempt)
	dir := filepath.Join(w.stateDir, rel)
	// A copy left by a crash before the attempt's commit: nothing refers to
	// it, and this attempt will write its own.
	if err := removeReadOnlyTree(dir); err != nil {
		return nil, &captureError{name: "files", msg: fmt.Sprintf("clear a leftover copy: %v", err)}
	}
	defer func() {
		if err != nil {
			_ = removeReadOnlyTree(dir)
			_ = os.Remove(filepath.Dir(dir)) // the task's directory, if now empty
		}
	}()
	filesDir := filepath.Join(dir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return nil, &captureError{name: "files", msg: fmt.Sprintf("create %s: %v", filesDir, err)}
	}
	for _, name := range sortedNames(t.OutputFiles) {
		src := t.OutputFiles[name]
		dst := filepath.Join(filesDir, name)
		size, sum, cerr := copyCaptured(w.repo, workDir, src, dst)
		if cerr != nil {
			cerr.name = name
			return nil, cerr
		}
		recs = append(recs, runmodel.OutputRecord{Name: name, Kind: runmodel.OutputFile, Path: filepath.Join(rel, "files", name), Size: size, SHA256: sum})
	}
	if t.HasResult() {
		body := []byte(result + "\n")
		dst := filepath.Join(dir, "result.json")
		sum, werr := writeReadOnly(dst, body)
		if werr != nil {
			return nil, &captureError{name: ResultName, msg: fmt.Sprintf("store the result: %v", werr)}
		}
		recs = append(recs, runmodel.OutputRecord{Name: ResultName, Kind: runmodel.OutputResult, Path: filepath.Join(rel, "result.json"),
			Size: int64(len(body)), SHA256: sum, JSON: result})
	}
	// Directories last, so that nothing in them can be changed or added.
	for _, d := range []string{filesDir, dir} {
		if err := os.Chmod(d, 0o500); err != nil {
			return nil, &captureError{name: "files", msg: fmt.Sprintf("make %s read-only: %v", d, err)}
		}
	}
	return recs, nil
}

func sortedNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// linkResolver finds the link on a path below a working directory: what
// copyCaptured needs of the repository.
type linkResolver interface {
	LinkedParent(workDir, p string) (string, error)
}

// copyCaptured copies workDir/src to dst through a temporary name, hashing
// as it goes, and returns its size and SHA-256. The source is read only if
// it is a regular file reached without a link: the work could have put one
// there to have gogol copy a file from anywhere it may read.
func copyCaptured(repo linkResolver, workDir, src, dst string) (int64, string, *captureError) {
	unmet := func(format string, a ...any) *captureError {
		return &captureError{msg: fmt.Sprintf(format, a...), unmet: true}
	}
	if bad, err := repo.LinkedParent(workDir, src); err != nil {
		return 0, "", unmet("%s cannot be checked: %v", src, err)
	} else if bad != "" {
		return 0, "", unmet("%s is reached through %s, which is a symbolic link or not a directory; it is not read through it", src, bad)
	}
	full := filepath.Join(workDir, filepath.FromSlash(src))
	// O_NOFOLLOW refuses a link as the file itself; O_NONBLOCK keeps a pipe
	// planted there from blocking the open.
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, "", unmet("%s does not exist", src)
	case errors.Is(err, syscall.ELOOP):
		return 0, "", unmet("%s is a symbolic link; links are not followed", src)
	case err != nil:
		return 0, "", unmet("%s cannot be read: %v", src, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return 0, "", unmet("%s cannot be read: %v", src, err)
	case !fi.Mode().IsRegular():
		return 0, "", unmet("%s is not a regular file", src)
	case fi.Size() > workflow.MaxOutputFileBytes:
		return 0, "", unmet("%s is %d bytes, above the limit of %d", src, fi.Size(), workflow.MaxOutputFileBytes)
	}
	tmp, err := os.OpenFile(dst+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", &captureError{msg: fmt.Sprintf("create the copy: %v", err)}
	}
	fail := func(e *captureError) (int64, string, *captureError) {
		tmp.Close()
		_ = os.Remove(dst + ".tmp")
		return 0, "", e
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, tmp), io.LimitReader(f, workflow.MaxOutputFileBytes+1))
	if err != nil {
		return fail(&captureError{msg: fmt.Sprintf("copy %s: %v", src, err)})
	}
	if n > workflow.MaxOutputFileBytes {
		return fail(unmet("%s grew above the limit of %d bytes while it was copied", src, workflow.MaxOutputFileBytes))
	}
	// A parent replaced by a link while the file was open: the copy may
	// come from elsewhere.
	if bad, err := repo.LinkedParent(workDir, src); err != nil || bad != "" {
		return fail(unmet("%s changed while it was copied (a parent became a link); it is not used", src))
	}
	// A process outside the attempt's session (one the work detached, an
	// editor) may write the file while it is copied: the copy could mix two
	// versions. The file must look the same after the copy as before, and
	// its path must still name it.
	if why := changedDuring(fi, f, full, n); why != "" {
		return fail(unmet("%s changed while it was copied (%s); it is not used", src, why))
	}
	if err := tmp.Sync(); err != nil {
		return fail(&captureError{msg: fmt.Sprintf("sync the copy: %v", err)})
	}
	if err := tmp.Chmod(0o400); err != nil {
		return fail(&captureError{msg: fmt.Sprintf("make the copy read-only: %v", err)})
	}
	if err := tmp.Close(); err != nil {
		return fail(&captureError{msg: fmt.Sprintf("write the copy: %v", err)})
	}
	if err := os.Rename(dst+".tmp", dst); err != nil {
		return fail(&captureError{msg: fmt.Sprintf("store the copy: %v", err)})
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// writeReadOnly writes body to path with mode 0400 and returns its SHA-256.
func writeReadOnly(path string, body []byte) (string, error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err = f.Write(body); err == nil {
		if err = f.Sync(); err == nil {
			err = f.Chmod(0o400)
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

// removeReadOnlyTree removes a directory that captureOutputs made
// read-only. A missing one is not an error.
func removeReadOnlyTree(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// resolveInputs finds the outputs a task receives: for each input the
// latest success of its producer. The stored copy is checked against its
// recorded hash, so a copy that changed is an error, never an input.
func (q *requester) resolveInputs(ctx context.Context, runID string, wf *workflow.Workflow, t workflow.Task) ([]executor.Input, []runmodel.InputLink, error) {
	refs, err := wf.ParseInputs(t)
	if err != nil {
		return nil, nil, err
	}
	var ins []executor.Input
	var links []runmodel.InputLink
	for _, ref := range refs {
		lo, ok, err := q.store.LatestOutputs(ctx, runID, ref.Task)
		if err != nil {
			return nil, nil, fmt.Errorf("input %q: load the outputs of task %q: %w", ref.Name, ref.Task, err)
		}
		if !ok {
			return nil, nil, fmt.Errorf("input %q: task %q has no captured outputs, though it succeeded; it cannot be used", ref.Name, ref.Task)
		}
		wantKind, wantName := runmodel.OutputFile, ref.FileName
		if ref.Result {
			wantKind, wantName = runmodel.OutputResult, ResultName
		}
		var rec *runmodel.OutputRecord
		for i := range lo.Records {
			if lo.Records[i].Kind == wantKind && lo.Records[i].Name == wantName {
				rec = &lo.Records[i]
			}
		}
		if rec == nil {
			return nil, nil, fmt.Errorf("input %q: attempt %d of task %q captured no %s", ref.Name, lo.Attempt, ref.Task, ref)
		}
		path := filepath.Join(q.stateDir, rec.Path)
		if err := verifyCopy(path, *rec); err != nil {
			return nil, nil, fmt.Errorf("input %q: the captured copy of %s (attempt %d of task %q): %w", ref.Name, ref, lo.Attempt, ref.Task, err)
		}
		ins = append(ins, executor.Input{Name: ref.Name, Producer: ref.Task, ProducerAttempt: lo.Attempt,
			Kind: rec.Kind, Path: path, Size: rec.Size})
		links = append(links, runmodel.InputLink{Name: ref.Name, ProducerAttemptID: lo.AttemptID})
	}
	return ins, links, nil
}

// verifyCopy checks that the stored copy is the file that was captured.
func verifyCopy(path string, rec runmodel.OutputRecord) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() != rec.Size {
		return fmt.Errorf("is not the file that was captured (size %d, recorded %d)", fi.Size(), rec.Size)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != rec.SHA256 {
		return errors.New("changed after it was captured (its SHA-256 differs from the recorded one)")
	}
	return nil
}

// captureApproved checks and captures the outputs of a task an operator
// approves while it waits for a person: the result comes from the
// verdict line of the approved attempt's stored reply, the files from the
// working directory as it is now. A reason says why the approval cannot
// capture them.
func (w *worker) captureApproved(runID, workDir string, t workflow.Task, attempt int) (*runmodel.AttemptOutputs, string, error) {
	compact := ""
	if t.HasResult() {
		reply, err := readStoredReply(filepath.Join(w.stateDir, artifactDirRel(runID, t.ID, attempt), "reply.md"))
		if err != nil {
			return nil, fmt.Sprintf("task %s declares a result, but the reply of its attempt %d cannot be read: %v", t.ID, attempt, err), nil
		}
		_, _, raw := runmodel.ParseVerdictResult(reply)
		if raw == nil {
			return nil, fmt.Sprintf("task %s declares a result, but the verdict line of its attempt %d has no result", t.ID, attempt), nil
		}
		if len(raw) > workflow.MaxResultBytes {
			return nil, fmt.Sprintf("the result of task %s is %d bytes, at most %d allowed", t.ID, len(raw), workflow.MaxResultBytes), nil
		}
		c, rc, err := checkResult(t, raw)
		if err != nil {
			return nil, "", err
		}
		if rc != nil {
			return nil, fmt.Sprintf("the result of task %s %s", t.ID, rc.Reason()), nil
		}
		compact = c
	}
	recs, err := w.captureOutputs(workDir, runID, t, attempt, compact)
	var ce *captureError
	if errors.As(err, &ce) {
		return nil, fmt.Sprintf("task %s: %v", t.ID, ce), nil
	}
	if err != nil {
		return nil, "", err
	}
	return &runmodel.AttemptOutputs{N: attempt, Records: recs}, "", nil
}

func readStoredReply(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	if fi.Size() > 16<<20 {
		return "", errors.New("too large")
	}
	b, err := os.ReadFile(path)
	return string(b), err
}

// changedDuring reports why the file open as f, which was before as
// described by before, cannot be trusted as one version after n bytes were
// copied from it; "" when it can. It compares the size and modification
// time through the open file, and checks that full still names that file
// with the same size and time (not replaced by a rename).
func changedDuring(before fs.FileInfo, f *os.File, full string, n int64) string {
	after, err := f.Stat()
	switch {
	case err != nil:
		return fmt.Sprintf("cannot be checked: %v", err)
	case n != before.Size():
		return fmt.Sprintf("%d bytes copied of %d", n, before.Size())
	case after.Size() != before.Size():
		return fmt.Sprintf("size %d, then %d", before.Size(), after.Size())
	case !after.ModTime().Equal(before.ModTime()):
		return "modified"
	}
	now, err := os.Lstat(full)
	switch {
	case err != nil:
		return "removed or renamed"
	case !os.SameFile(now, after):
		return "replaced"
	case now.Size() != after.Size() || !now.ModTime().Equal(after.ModTime()):
		return "modified"
	}
	return ""
}
