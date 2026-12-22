package cassette

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/runmodel"
)

// Check output in a cassette: the end of each check's stdout and stderr log
// at checks/<task>.<attempt>/<check>/{stdout,stderr}.log. The path follows
// from the check, so the manifest's expected facts name no file. A file with
// content is what the check printed, an empty file a check that printed
// nothing, no file an output the recording does not hold.
const (
	checksDir = "checks"
	// MaxCheckOutput is the largest check output file, in bytes, measured
	// after the run's values and --scrub values were replaced.
	MaxCheckOutput = 64 << 10

	streamStdout = "stdout"
	streamStderr = "stderr"
)

// checkStreams are the two streams of a check, in the order they are shown.
var checkStreams = []string{streamStdout, streamStderr}

// checkFilePath matches the files of the checks directory.
var checkFilePath = regexp.MustCompile(`^checks/(` + idExpr + `)\.([1-9][0-9]*)/(` + idExpr + `)/(stdout|stderr)\.log$`)

// idExpr matches what a workflow allows as a task id or a check name
// (workflow.ValidID): the names a cassette puts into paths.
const idExpr = `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`

// checkAttemptDir is where the check output of attempt n of a task is.
func checkAttemptDir(task string, n int) string {
	return path.Join(checksDir, fmt.Sprintf("%s.%d", task, n))
}

// checkFile is where a stream of a check of attempt n of a task is.
func checkFile(task string, n int, check, stream string) string {
	return path.Join(checkAttemptDir(task, n), check, stream+".log")
}

// tailOutput is the end of a check's log that a cassette keeps: b itself
// when it fits, else its last MaxCheckOutput bytes, from the first line
// start among them when there is one (a longer last line is kept from
// inside the line). cut reports that only the end was kept.
func tailOutput(b []byte) (kept []byte, cut bool) {
	if len(b) <= MaxCheckOutput {
		return b, false
	}
	start := len(b) - MaxCheckOutput
	kept = b[start:]
	if b[start-1] != '\n' {
		if i := bytes.IndexByte(kept, '\n'); i >= 0 && i+1 < len(kept) {
			kept = kept[i+1:]
		}
	}
	return kept, true
}

// validateChecks checks what the hashes cannot say about check output
// (the files under checks/): every file there, listed or found on disk, is
// a regular file of at most MaxCheckOutput bytes at the path of a stream of
// an expected check, and a stream marked as cut has its file. It reads no
// file's content and runs before any is read, so that a link, a pipe or a
// huge file under checks/ is refused and not opened. A cassette that fails
// is refused before any run is created.
func (c *Cassette) validateChecks() error {
	m := c.Manifest
	owned := map[string]bool{}
	for _, x := range m.Expected.Attempts {
		for _, ch := range x.Checks {
			// What a workflow allows as a check name, and so what an export
			// can have written: anything else was put there by hand.
			if !validName(ch.Name) {
				return invalid("cassette %s: %s attempt %d: the check name %q is not a valid name", c.Dir, x.Task, x.Attempt, ch.Name)
			}
			if !validName(x.Task) || x.Attempt < 1 {
				continue
			}
			for _, stream := range checkStreams {
				name := checkFile(x.Task, x.Attempt, ch.Name, stream)
				owned[name] = true
				if _, ok := m.Files[name]; !ok && ch.cut(stream) {
					return invalid("cassette %s: %s attempt %d: the check %s is marked as cut on %s, but the cassette has no %s", c.Dir, x.Task, x.Attempt, ch.Name, stream, name)
				}
			}
		}
	}
	names := make([]string, 0, len(m.Files))
	for name := range m.Files {
		if name == checksDir || strings.HasPrefix(name, checksDir+"/") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if !checkFilePath.MatchString(name) {
			return invalid("cassette %s: %s is not a check output of the cassette layout (checks/<task>.<n>/<check>/stdout.log or stderr.log)", c.Dir, name)
		}
		if !owned[name] {
			return invalid("cassette %s: %s is the output of no check the cassette expects", c.Dir, name)
		}
		fi, err := os.Lstat(filepath.Join(c.Dir, filepath.FromSlash(name)))
		switch {
		case err != nil:
			return invalid("cassette %s: %s: %v", c.Dir, name, err)
		case !fi.Mode().IsRegular():
			return invalid("cassette %s: %s is not a regular file", c.Dir, name)
		case fi.Size() > MaxCheckOutput:
			return invalid("cassette %s: %s is %d bytes; a check output is at most %d", c.Dir, name, fi.Size(), MaxCheckOutput)
		}
	}
	// What is on disk: a file the manifest does not list is not hashed, and
	// a link could lead outside the cassette.
	root := filepath.Join(c.Dir, checksDir)
	fi, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return invalid("cassette %s: %s: %v", c.Dir, checksDir, err)
	case !fi.IsDir():
		return invalid("cassette %s: %s is not a directory", c.Dir, checksDir)
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return invalid("cassette %s: %v", c.Dir, err)
		}
		rel, rerr := filepath.Rel(c.Dir, p)
		if rerr != nil {
			return invalid("cassette %s: %v", c.Dir, rerr)
		}
		name := filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return invalid("cassette %s: %s is not a regular file", c.Dir, name)
		}
		if _, ok := m.Files[name]; !ok {
			return invalid("cassette %s: %s is not listed in the manifest", c.Dir, name)
		}
		return nil
	})
}

// cut reports whether only the end of a stream of the check was kept.
func (c ExpectedCheck) cut(stream string) bool {
	if stream == streamStdout {
		return c.StdoutCut
	}
	return c.StderrCut
}

// moveChecks moves the check output of the attempts of task numbered from
// or higher one number up, highest first (cassette inject --insert).
func moveChecks(files map[string][]byte, task string, from int) {
	byAttempt := map[int][]string{}
	for name := range files {
		m := checkFilePath.FindStringSubmatch(name)
		if m == nil || m[1] != task {
			continue
		}
		if n, err := strconv.Atoi(m[2]); err == nil && n >= from {
			byAttempt[n] = append(byAttempt[n], name)
		}
	}
	ns := make([]int, 0, len(byAttempt))
	for n := range byAttempt {
		ns = append(ns, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ns)))
	for _, n := range ns {
		src, dst := checkAttemptDir(task, n)+"/", checkAttemptDir(task, n+1)+"/"
		for _, name := range byAttempt[n] {
			b := files[name]
			delete(files, name)
			files[dst+strings.TrimPrefix(name, src)] = b
		}
	}
}

// dropChecks removes the check output of attempt n of task.
func dropChecks(files map[string][]byte, task string, n int) {
	prefix := checkAttemptDir(task, n) + "/"
	for name := range files {
		if strings.HasPrefix(name, prefix) {
			delete(files, name)
		}
	}
}

// Limits of what the comparison prints of one stream of a diverged check.
const (
	shownLines = 20
	shownBytes = 4 << 10
)

// checkView is what the comparison needs to show the replayed side of a
// check: the state directory its log paths are relative to and the
// placeholders of the replayed run. A nil view shows no replayed output.
type checkView struct {
	stateDir string
	ph       *Placeholders
}

func (v *checkView) normalize(b []byte) []byte {
	if v == nil || v.ph == nil {
		return b
	}
	return v.ph.Scrub(b)
}

// output is one stream of one side of a check as the comparison shows it.
type output struct {
	data  []byte
	where string // the cassette file or the replayed log
	// have: the output is known (data may be empty); cut: only its end is.
	have, cut bool
	missing   string // why it is not known, when !have
}

// checkDetail is the lines printed below a differing "checks" fact: each
// check whose result differs, or that one side lacks, with its command and
// the end of both outputs. Checks that ran with the recorded results in
// another order get one line and no output.
func checkDetail(c *Cassette, x ExpectedAttempt, rep []runmodel.CheckRecord, v *checkView) []string {
	byName := map[string]runmodel.CheckRecord{}
	for _, r := range rep {
		byName[r.Name] = r
	}
	recorded := map[string]bool{}
	for _, e := range x.Checks {
		recorded[e.Name] = true
	}
	if !checksDiffer(x.Checks, rep, byName, recorded) {
		return []string{"the checks ran in another order; no check's result differs"}
	}
	d := &detailer{c: c, x: x, v: v}
	for i := range x.Checks {
		e := &x.Checks[i]
		r, ok := byName[e.Name]
		switch {
		case !ok:
			d.block(e, nil)
		case checkResult(e.Outcome, e.ExitCode) != checkResult(string(r.Outcome), r.ExitCode):
			d.block(e, &r)
		}
	}
	for i := range rep {
		if !recorded[rep[i].Name] {
			d.block(nil, &rep[i])
		}
	}
	return d.out
}

// checkResult is a check's outcome with its exit code, if it has one.
func checkResult(outcome string, exit *int) string {
	if exit != nil {
		return fmt.Sprintf("%s (exit %d)", outcome, *exit)
	}
	return outcome
}

// checksDiffer reports whether a recorded check's result differs from the
// replayed one, or one side lacks a check: if not, the checks only ran in
// another order.
func checksDiffer(recs []ExpectedCheck, rep []runmodel.CheckRecord, byName map[string]runmodel.CheckRecord, recorded map[string]bool) bool {
	for _, e := range recs {
		r, ok := byName[e.Name]
		if !ok || checkResult(e.Outcome, e.ExitCode) != checkResult(string(r.Outcome), r.ExitCode) {
			return true
		}
	}
	for _, r := range rep {
		if !recorded[r.Name] {
			return true
		}
	}
	return false
}

// detailer builds the lines of one checkDetail.
type detailer struct {
	c   *Cassette
	x   ExpectedAttempt
	v   *checkView
	out []string
}

func (d *detailer) add(indent int, format string, a ...any) {
	d.out = append(d.out, strings.Repeat("  ", indent)+fmt.Sprintf(format, a...))
}

// recordedOut is a stream of recorded check e, as the cassette holds it.
func (d *detailer) recordedOut(e ExpectedCheck, stream string) output {
	name := checkFile(d.x.Task, d.x.Attempt, e.Name, stream)
	if _, ok := d.c.Manifest.Files[name]; !ok {
		return output{missing: fmt.Sprintf("the recording holds no %s of this check", stream)}
	}
	b, err := d.c.Read(name)
	if err != nil {
		return output{missing: err.Error()}
	}
	return output{data: b, where: name, have: true, cut: e.cut(stream)}
}

// replayedOut is a stream of replayed check r, read from the replay's log.
func (d *detailer) replayedOut(r runmodel.CheckRecord, stream string) output {
	rel := r.StdoutPath
	if stream == streamStderr {
		rel = r.StderrPath
	}
	if d.v == nil || rel == "" {
		return output{missing: "the replayed log is not available"}
	}
	p := rel
	if !filepath.IsAbs(p) {
		p = filepath.Join(d.v.stateDir, rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return output{missing: fmt.Sprintf("the replayed log is missing (%s)", p)}
	}
	return output{data: d.v.normalize(b), where: p, have: true}
}

// show prints the end of one side's stream, or why it is not shown.
func (d *detailer) show(side, stream string, o output) {
	switch {
	case !o.have:
		d.add(1, "%s %s: %s", side, stream, o.missing)
	case len(o.data) == 0:
		d.add(1, "%s %s: empty (%s)", side, stream, o.where)
	default:
		lines, total, cutBytes := tailLines(o.data)
		note := fmt.Sprintf("last %d of %s", len(lines), plural(total, "line"))
		if cutBytes {
			note += fmt.Sprintf(", cut to its last %d bytes", shownBytes)
		}
		if o.cut {
			note += ", of which the cassette holds only the end"
		}
		d.add(1, "%s %s (%s; %s):", side, stream, note, o.where)
		for _, l := range lines {
			d.add(2, "| %s", l)
		}
	}
}

// block prints one differing check: e is nil for a check only the replay
// ran, r for one only the recording has.
func (d *detailer) block(e *ExpectedCheck, r *runmodel.CheckRecord) {
	d.blockHeader(e, r)
	d.blockOutputs(e, r)
}

// blockHeader prints a differing check's command, or both when they
// differ, and both results.
func (d *detailer) blockHeader(e *ExpectedCheck, r *runmodel.CheckRecord) {
	var name, recCmd, repCmd string
	if e != nil {
		name, recCmd = e.Name, e.Command
	}
	if r != nil {
		name, repCmd = r.Name, string(d.v.normalize([]byte(r.Command)))
	}
	switch {
	case recCmd == "" || repCmd == "" || recCmd == repCmd:
		d.add(0, "check %s: %s", name, escape(nonEmpty(recCmd, repCmd)))
	default:
		d.add(0, "check %s:", name)
		d.add(1, "recorded command: %s", escape(recCmd))
		d.add(1, "replayed command: %s", escape(repCmd))
		if strings.Contains(recCmd, PhScrubbed) {
			d.add(1, "the recorded command was scrubbed (--scrub), so the two cannot be compared")
		}
	}
	switch {
	case r == nil:
		d.add(1, "recorded %s, not run in the replay", checkResult(e.Outcome, e.ExitCode))
	case e == nil:
		d.add(1, "not in the recording, replayed %s", checkResult(string(r.Outcome), r.ExitCode))
	default:
		d.add(1, "recorded %s, replayed %s", checkResult(e.Outcome, e.ExitCode), checkResult(string(r.Outcome), r.ExitCode))
	}
}

// blockOutputs prints the end of both sides' outputs of a differing check,
// stream by stream, leaving out a stream empty on both sides.
func (d *detailer) blockOutputs(e *ExpectedCheck, r *runmodel.CheckRecord) {
	var recs, reps [2]output
	for i, stream := range checkStreams {
		if e != nil {
			recs[i] = d.recordedOut(*e, stream)
		}
		if r != nil {
			reps[i] = d.replayedOut(*r, stream)
		}
	}
	// A check with no file at all (a cassette written before check
	// output was recorded, or both logs gone at export) gets one line.
	showRec := e != nil
	if e != nil {
		_, o := d.c.Manifest.Files[checkFile(d.x.Task, d.x.Attempt, e.Name, streamStdout)]
		_, er := d.c.Manifest.Files[checkFile(d.x.Task, d.x.Attempt, e.Name, streamStderr)]
		if !o && !er {
			d.add(1, "recorded output: the recording holds no output of this check")
			showRec = false
		}
	}
	shown := 0
	for i, stream := range checkStreams {
		emptyRec := !showRec || recs[i].have && len(recs[i].data) == 0
		emptyRep := r == nil || reps[i].have && len(reps[i].data) == 0
		if emptyRec && emptyRep {
			continue
		}
		if showRec {
			d.show("recorded", stream, recs[i])
		}
		if r != nil {
			d.show("replayed", stream, reps[i])
			shown++
		}
	}
	// A replayed check that printed nothing still says where its logs
	// are.
	if r != nil && shown == 0 {
		d.add(1, "replayed output: empty (%s, %s)", reps[0].where, reps[1].where)
	}
}

// tailLines is what is printed of an output: at most its last shownBytes
// bytes and of those at most the last shownLines lines, each escaped.
// total is the number of lines of the whole output; cutBytes reports that
// the byte limit cut it (the first line printed may then start inside a
// line).
func tailLines(b []byte) (lines []string, total int, cutBytes bool) {
	b = bytes.TrimSuffix(b, []byte("\n"))
	total = bytes.Count(b, []byte("\n")) + 1
	if len(b) > shownBytes {
		b, cutBytes = b[len(b)-shownBytes:], true
		// Not inside a UTF-8 sequence.
		for len(b) > 0 && !utf8.RuneStart(b[0]) {
			b = b[1:]
		}
	}
	all := strings.Split(string(b), "\n")
	if len(all) > shownLines {
		all = all[len(all)-shownLines:]
	}
	for _, l := range all {
		lines = append(lines, escape(l))
	}
	return lines, total, cutBytes
}

// escape prints s with every control character other than a tab, and every
// byte that is not UTF-8, as \xNN, so that recorded text cannot drive the
// terminal it is printed on.
func escape(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&sb, `\x%02x`, s[i])
		case r == '\t':
			sb.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&sb, `\x%02x`, r)
		case r >= 0x80 && r < 0xa0:
			fmt.Fprintf(&sb, `\u%04x`, r)
		default:
			sb.WriteRune(r)
		}
		i += size
	}
	return sb.String()
}
