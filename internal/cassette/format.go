// Package cassette exports a finished run into a cassette — a portable,
// content-hashed directory of what its agents and reviewers did — and
// replays it without any agent: every agent attempt and review is
// served from its recording through the agent executor's reply parser,
// while checks, the write boundary, anchors, run commits, reviews' diffs,
// rollbacks, budgets and the journal run for real.
package cassette

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/snapshot"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Format is the format export writes; FormatDerived the format of a
// cassette with an injected fault or edited by hand, which
// older builds refuse. FormatMetered and FormatMeteredDerived are the same
// two for a cassette that holds metering data of the live spend stop (a
// spend_stop end, meter notes or a measured excess): the recorded excess
// decides which tasks start, so builds that do not know it must refuse the
// cassette rather than replay it without. This build reads all four.
const (
	Format               = 1
	FormatDerived        = 2
	FormatMetered        = 3
	FormatMeteredDerived = 4
)

// Formats lists the formats this build reads.
var Formats = []int{Format, FormatDerived, FormatMetered, FormatMeteredDerived}

// formatOf is the format of a cassette: derived, metered, both or neither.
func formatOf(derived, metered bool) int {
	switch {
	case derived && metered:
		return FormatMeteredDerived
	case metered:
		return FormatMetered
	case derived:
		return FormatDerived
	}
	return Format
}

// knownFormat reports whether f is a format this build reads, and whether
// it is a derived one and a metered one.
func knownFormat(f int) (known, derived, metered bool) {
	switch f {
	case Format:
		return true, false, false
	case FormatDerived:
		return true, true, false
	case FormatMetered:
		return true, false, true
	case FormatMeteredDerived:
		return true, true, true
	}
	return false, false, false
}

// formatList is the formats this build reads, as shown in a refusal.
func formatList() string {
	parts := make([]string, len(Formats))
	for i, f := range Formats {
		parts[i] = fmt.Sprint(f)
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// Files of a cassette directory.
const (
	ManifestName  = "cassette.json"
	WorkflowName  = "workflow.json"
	recordingName = "recording.json"
	promptName    = "prompt.md"
	stdoutName    = "stdout.log"
	stderrName    = "stderr.log"
	deltaName     = "delta.json"
	blobsDir      = "blobs"
	attemptsDir   = "attempts"
	reviewDir     = "review"
)

// Manifest is cassette.json. It holds no absolute path.
type Manifest struct {
	Format    int    `json:"format"`
	SourceRun string `json:"source_run"`
	Workflow  string `json:"workflow"`
	// BaseCommit is the commit the recorded run's worktree was made from,
	// BaseTree its git tree id, Prefix the working directory's path inside
	// the worktree (slash-separated, "" at the top).
	BaseCommit     string `json:"base_commit"`
	BaseTree       string `json:"base_tree"`
	Prefix         string `json:"prefix"`
	SnapshotSHA256 string `json:"snapshot_sha256"`
	MaxParallel    int    `json:"max_parallel"`
	// Recordings lists every agent attempt and review recorded.
	Recordings []RecordingRef `json:"recordings"`
	// Expected are the recorded facts a replay is compared with (D14).
	Expected Expected `json:"expected"`
	// Decisions are the operator decisions recorded in the journal; the
	// comparison stops at the first one.
	Decisions    []Decision `json:"decisions,omitempty"`
	Placeholders []string   `json:"placeholders"`
	// Injections lists the faults injected by "cassette inject",
	// in the order they were injected; Edited says that the cassette was
	// re-hashed after a hand edit. Either makes the format FormatDerived.
	Injections []Injection `json:"injections,omitempty"`
	Edited     bool        `json:"edited,omitempty"`
	// Scrubbed is the number of values export --scrub replaced by
	// PhScrubbed in prompts, stdout and stderr (not the values).
	Scrubbed int `json:"scrubbed,omitempty"`
	// Files maps every other file of the cassette, by its slash-separated
	// path, to its SHA-256.
	Files map[string]string `json:"files"`
}

// RecordingRef names one recording in the manifest.
type RecordingRef struct {
	Task       string `json:"task"`
	Attempt    int    `json:"attempt"`
	Review     bool   `json:"review,omitempty"`
	Dir        string `json:"dir"`
	Replayable bool   `json:"replayable"`
	Reason     string `json:"reason,omitempty"`
	// Injected is the fault kind of an injected recording.
	Injected string `json:"injected,omitempty"`
}

// Injection is one fault injected into a cassette. Attempt is
// its number in this cassette (a later insertion before it moves it); From
// the id of the cassette it was injected into.
type Injection struct {
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	Kind    string `json:"kind"`
	Mode    string `json:"mode"` // insert or replace
	// ResetsIn is the reset of a rate-limit fault after the attempt's end;
	// Exit the exit code of a cut stream.
	ResetsIn string `json:"resets_in,omitempty"`
	Exit     *int   `json:"exit,omitempty"`
	// EndsTask: the task does not go on after the fault, so its later
	// attempts, the facts of the tasks after it and the final status are
	// not compared; the task states it implies are (Expected.Tasks).
	EndsTask bool `json:"ends_task,omitempty"`
	// From is the id of the cassette the fault was injected into.
	From string `json:"from"`
}

// Key identifies a recording: task, attempt, and whether it is the review.
type Key struct {
	Task    string
	Attempt int
	Review  bool
}

func (k Key) String() string {
	s := fmt.Sprintf("task %s attempt %d", k.Task, k.Attempt)
	if k.Review {
		s += " (review)"
	}
	return s
}

func (r RecordingRef) key() Key { return Key{r.Task, r.Attempt, r.Review} }

// Recording is recording.json of one agent attempt or review.
type Recording struct {
	Task      string `json:"task"`
	Attempt   int    `json:"attempt"`
	Review    bool   `json:"review,omitempty"`
	Iteration int    `json:"iteration"`
	// Replayable is false, with Reason, for an attempt export could not
	// record completely (D3); a replay that reaches it fails it.
	Replayable bool   `json:"replayable"`
	Reason     string `json:"reason,omitempty"`
	// End is the process-level end (D6); EndedAt when the recorded attempt
	// ended, from which a recorded reset time is taken (D9).
	End     *End      `json:"end,omitempty"`
	EndedAt time.Time `json:"ended_at"`
	// PromptSHA256 is the SHA-256 of the prompt as sent, normalized (D8).
	PromptSHA256 string `json:"prompt_sha256,omitempty"`
	// DeltaPaths is the number of paths in delta.json, for an attempt.
	DeltaPaths *int `json:"delta_paths,omitempty"`
	// DeltaSource names where the tree the attempt left was rebuilt from.
	DeltaSource string `json:"delta_source,omitempty"`
	// Injected is the fault kind of an injected recording; one
	// made by gogol has no prompt hash and its prompt is not compared.
	Injected string `json:"injected,omitempty"`
}

// Kinds of a process-level end.
const (
	EndExit          = "exit"           // the program exited with ExitCode
	EndTimeout       = "timeout"        // stopped at its timeout
	EndStalled       = "stalled"        // stopped as stalled
	EndStartFailure  = "start_failure"  // the program could not start
	EndSpendStop     = "spend_stop"     // stopped by gogol for its spending
	EndForbiddenTool = "forbidden_tool" // stopped by gogol for a tool its runner forbids
)

// End is how the recorded process ended.
type End struct {
	Kind     string `json:"kind"`
	ExitCode *int   `json:"exit_code,omitempty"`
	// Message is the start failure's text, or the reason of a forbidden_tool end.
	Message string `json:"message,omitempty"`
	// StallTimeout and Silence, in seconds, for a stalled attempt.
	StallTimeout float64 `json:"stall_timeout,omitempty"`
	Silence      float64 `json:"silence,omitempty"`
	// SpendStop is the stop of a spend_stop end. LiveMeter is what the
	// run's meter said at its end, whatever the kind: its notes and its
	// measured excess, which the check before a start counts.
	SpendStop *runmodel.SpendStopDetail `json:"spend_stop,omitempty"`
	LiveMeter *runmodel.LiveMeterDetail `json:"live_meter,omitempty"`
}

// metered reports whether the end holds metering data of the live spend
// stop, which needs a metered format.
func (e *End) metered() bool {
	return e != nil && (e.Kind == EndSpendStop || e.SpendStop != nil || e.LiveMeter != nil)
}

// DeltaEntry is one path of an attempt's tree delta: its entry in the
// attempt's start tree and in the tree it left (nil: absent).
type DeltaEntry struct {
	Path   string          `json:"path"`
	Before *snapshot.Entry `json:"before"`
	After  *snapshot.Entry `json:"after"`
}

// Expected are the recorded facts a replay is compared with (D14).
type Expected struct {
	Attempts []ExpectedAttempt `json:"attempts"`
	Reviews  []ExpectedReview  `json:"reviews"`
	// Status is the run's final status.
	Status string `json:"status"`
	// Tasks are the task states an injected fault that ends its task
	// predicts: the task itself (failed or needs_human) and those of its
	// dependents whose fate follows from the trigger rules (blocked,
	// pending, or "starts": it runs, its result not compared). Written by
	// cassette inject only.
	Tasks []ExpectedTask `json:"tasks,omitempty"`
}

// ExpectedTask is the predicted final state of a task after an injected
// fault.
type ExpectedTask struct {
	Task  string `json:"task"`
	State string `json:"state"`
}

// ExpectedAttempt are the compared facts of one attempt, agent or shell.
type ExpectedAttempt struct {
	Task    string `json:"task"`
	Attempt int    `json:"attempt"`
	Agent   bool   `json:"agent,omitempty"`
	// AfterDecision: the attempt started after the first operator decision
	// in the journal, and is not compared.
	AfterDecision bool            `json:"after_decision,omitempty"`
	Outcome       string          `json:"outcome"`
	Class         string          `json:"class,omitempty"`
	Verdict       string          `json:"verdict,omitempty"`
	ResultCheck   string          `json:"result_check,omitempty"`
	Checks        []ExpectedCheck `json:"checks,omitempty"`
	Violations    []string        `json:"violations,omitempty"`
	Tree          string          `json:"tree,omitempty"`
	// CommitTree is the git tree id of the attempt's run commit; "" when it
	// has none, "unknown" when its commit could not be read at export.
	CommitTree     string `json:"commit_tree,omitempty"`
	RollbackFrom   int    `json:"rollback_from,omitempty"`
	RollbackBefore string `json:"rollback_before,omitempty"`
	RollbackAfter  string `json:"rollback_after,omitempty"`
	// Injected is the fault kind of an injected attempt, compared on its
	// outcome, class, verdict and wait only; WaitSeconds the
	// rate-limit wait it expects. AfterInjection: an injected fault ended
	// the task before this attempt, which is not compared.
	// RollbackTreesUnknown: only rollback_from is compared.
	Injected             string  `json:"injected,omitempty"`
	WaitSeconds          float64 `json:"wait_seconds,omitempty"`
	AfterInjection       bool    `json:"after_injection,omitempty"`
	RollbackTreesUnknown bool    `json:"rollback_trees_unknown,omitempty"`
	// RateLimitWaited, set on every rate-limited attempt, says whether
	// gogol waited for its reset, in which case it used no attempt of
	// max_attempts and gave its agent run back. Absent from
	// cassettes exported before it was recorded: cassette inject then
	// cannot count the task's attempts and refuses.
	RateLimitWaited *bool `json:"rate_limit_waited,omitempty"`
}

// ExpectedCheck is one check of an attempt. Name, Outcome and ExitCode are
// compared. Command and the output files under checks/ (see checks.go) are
// shown when the check diverges, never compared; StdoutCut and StderrCut
// say that the file holds only the end of the log. All three are absent
// from a cassette exported before they were recorded.
type ExpectedCheck struct {
	Name      string `json:"name"`
	Outcome   string `json:"outcome"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Command   string `json:"command,omitempty"`
	StdoutCut bool   `json:"stdout_cut,omitempty"`
	StderrCut bool   `json:"stderr_cut,omitempty"`
}

// ExpectedReview are the compared facts of one review.
type ExpectedReview struct {
	Task          string `json:"task"`
	Attempt       int    `json:"attempt"`
	AfterDecision bool   `json:"after_decision,omitempty"`
	Outcome       string `json:"outcome"`
	Class         string `json:"class,omitempty"`
	Verdict       string `json:"verdict,omitempty"`
	Tree          string `json:"tree,omitempty"`
	ChangedPaths  int    `json:"changed_paths"`
	// AfterInjection: not compared (see ExpectedAttempt).
	AfterInjection bool `json:"after_injection,omitempty"`
}

// Decision is an operator decision recorded in the journal.
type Decision struct {
	Task string `json:"task"`
	Kind string `json:"kind"` // operator_retry, operator_fail, operator_approve, operator_reject
}

// Cassette is an opened, verified cassette.
type Cassette struct {
	Dir      string
	ID       string // SHA-256 of cassette.json
	Manifest Manifest
	recs     map[Key]RecordingRef
}

// Short is the cassette id as shown: its first 12 hex digits.
func (c *Cassette) Short() string { return short(c.ID) }

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// InvalidError is a cassette that cannot be used: unreadable, of an unknown
// format, or with a file whose content does not match its manifest.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &InvalidError{fmt.Sprintf(format, a...)} }

// Open reads the cassette in dir and checks its format and that every file
// it lists has the SHA-256 the manifest records, before anything is used.
func Open(dir string) (*Cassette, error) { return open(dir, true) }

// open is Open; with validate false it skips the semantic checks of the
// recordings (tests that build a cassette around one file use it).
func open(dir string, validate bool) (*Cassette, error) {
	raw, err := readRegular(filepath.Join(dir, ManifestName), 0)
	if err != nil {
		return nil, invalid("cassette %s: %s: %v", dir, ManifestName, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, invalid("cassette %s: %s is not a cassette manifest: %v", dir, ManifestName, err)
	}
	derived := len(m.Injections) > 0 || m.Edited
	known, fDerived, fMetered := knownFormat(m.Format)
	switch {
	case !known:
		return nil, invalid("cassette %s: format %d, this gogol reads formats %s", dir, m.Format, formatList())
	case !fDerived && derived:
		return nil, invalid("cassette %s: format %d, but it names injected faults or a hand edit, which need format %d", dir, m.Format, formatOf(true, fMetered))
	case fDerived && !derived:
		return nil, invalid("cassette %s: format %d names neither an injected fault nor a hand edit", dir, m.Format)
	}
	names := make([]string, 0, len(m.Files))
	for name := range m.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !localPath(name) || name == ManifestName {
			return nil, invalid("cassette %s: the manifest lists %q, which is not a file of a cassette", dir, name)
		}
	}
	c := &Cassette{Dir: dir, Manifest: m, recs: map[Key]RecordingRef{}}
	// The layout of checks/ is checked before any file is read.
	if err := c.validateChecks(); err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, err := readChecked(dir, name, m.Files[name]); err != nil {
			return nil, err
		}
	}
	if _, ok := m.Files[WorkflowName]; !ok {
		return nil, invalid("cassette %s: no %s", dir, WorkflowName)
	}
	sum := sha256.Sum256(raw)
	c.ID = hex.EncodeToString(sum[:])
	for _, r := range m.Recordings {
		if !validName(r.Task) || r.Attempt < 1 {
			return nil, invalid("cassette %s: recording of task %q attempt %d is not valid", dir, r.Task, r.Attempt)
		}
		if _, dup := c.recs[r.key()]; dup {
			return nil, invalid("cassette %s: %s is recorded twice", dir, r.key())
		}
		c.recs[r.key()] = r
	}
	if validate {
		if err := c.validateRecordings(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

var hexSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateRecordings checks what the hashes cannot: that every recording of
// a replayable attempt says what a replay needs (an end that names its
// exit code, the files it reads, a delta whose paths and blobs are valid).
// A cassette that fails is refused before any run is created.
func (c *Cassette) validateRecordings() error {
	_, _, fMetered := knownFormat(c.Manifest.Format)
	metered := false
	for _, ref := range c.Manifest.Recordings {
		m, err := c.validateRecording(ref, fMetered)
		if err != nil {
			return err
		}
		metered = metered || m
	}
	if fMetered && !metered {
		return invalid("cassette %s: format %d, but no recording holds metering data of the live spend stop", c.Dir, c.Manifest.Format)
	}
	return nil
}

// validateRecording checks one recording against its manifest entry and,
// if it is replayable, that it holds what a replay needs; metered reports
// that it holds metering data of the live spend stop.
func (c *Cassette) validateRecording(ref RecordingRef, fMetered bool) (metered bool, err error) {
	k := ref.key()
	if want := recordingDir(ref.Task, ref.Attempt, ref.Review); ref.Dir != want {
		return false, invalid("cassette %s: %s is in %q, expected %q", c.Dir, k, ref.Dir, want)
	}
	rec, err := c.Recording(ref)
	if err != nil {
		return false, err
	}
	if rec.Task != ref.Task || rec.Attempt != ref.Attempt || rec.Review != ref.Review {
		return false, invalid("cassette %s: %s/%s records task %s attempt %d (review %v), not %s", c.Dir, ref.Dir, recordingName, rec.Task, rec.Attempt, rec.Review, k)
	}
	if rec.Replayable != ref.Replayable {
		return false, invalid("cassette %s: %s is replayable=%v in the manifest and %v in its recording", c.Dir, k, ref.Replayable, rec.Replayable)
	}
	if rec.End.metered() {
		if !fMetered {
			return false, invalid("cassette %s: format %d, but %s records metering data of the live spend stop, which needs format %d",
				c.Dir, c.Manifest.Format, k, formatOf(len(c.Manifest.Injections) > 0 || c.Manifest.Edited, true))
		}
		metered = true
	}
	if !ref.Replayable {
		return metered, nil
	}
	if err := c.validateEnd(k, rec.End); err != nil {
		return false, err
	}
	if err := c.validateRecordingFiles(ref, rec); err != nil {
		return false, err
	}
	if ref.Review {
		return metered, nil
	}
	if err := c.validateDelta(ref, rec); err != nil {
		return false, err
	}
	return metered, nil
}

// validateEnd checks that the end of replayable recording k names what its
// kind needs.
func (c *Cassette) validateEnd(k Key, e *End) error {
	if e == nil {
		return invalid("cassette %s: %s is replayable but records no end", c.Dir, k)
	}
	switch e.Kind {
	case EndExit:
		if e.ExitCode == nil {
			return invalid("cassette %s: %s ends with an exit but records no exit code", c.Dir, k)
		}
	case EndSpendStop:
		if e.SpendStop == nil {
			return invalid("cassette %s: %s ends with a spend stop but records no stop", c.Dir, k)
		}
	case EndForbiddenTool:
		if e.Message == "" {
			return invalid("cassette %s: %s ends for a forbidden tool but records no reason", c.Dir, k)
		}
	case EndTimeout, EndStalled, EndStartFailure:
	default:
		return invalid("cassette %s: %s records the unknown end %q", c.Dir, k, e.Kind)
	}
	if e.SpendStop != nil && e.Kind != EndSpendStop {
		return invalid("cassette %s: %s records a spend stop with the end %q", c.Dir, k, e.Kind)
	}
	return nil
}

// validateRecordingFiles checks that a replayable recording has the files
// a replay reads.
func (c *Cassette) validateRecordingFiles(ref RecordingRef, rec *Recording) error {
	k := ref.key()
	if rec.Injected != ref.Injected {
		return invalid("cassette %s: %s is injected=%q in the manifest and %q in its recording", c.Dir, k, ref.Injected, rec.Injected)
	}
	// A fault gogol made has no prompt of its own.
	names := []string{stdoutName, stderrName}
	if rec.Injected == "" || rec.PromptSHA256 != "" {
		if !hexSHA256.MatchString(rec.PromptSHA256) {
			return invalid("cassette %s: %s records no valid prompt sha256", c.Dir, k)
		}
		names = append(names, promptName)
	}
	for _, name := range names {
		if _, ok := c.Manifest.Files[path.Join(ref.Dir, name)]; !ok {
			return invalid("cassette %s: %s has no %s", c.Dir, k, name)
		}
	}
	return nil
}

// validateDelta checks that the delta of a replayable attempt has valid
// paths, each once, and that the cassette holds every blob it names.
func (c *Cassette) validateDelta(ref RecordingRef, rec *Recording) error {
	k := ref.key()
	raw, err := c.Read(path.Join(ref.Dir, deltaName))
	if err != nil {
		return err
	}
	var entries []DeltaEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return invalid("cassette %s: %s: %s is not a delta: %v", c.Dir, k, deltaName, err)
	}
	if rec.DeltaPaths != nil && *rec.DeltaPaths != len(entries) {
		return invalid("cassette %s: %s records %d delta paths and %s holds %d", c.Dir, k, *rec.DeltaPaths, deltaName, len(entries))
	}
	seen := map[string]bool{}
	for _, d := range entries {
		if !localPath(d.Path) {
			return invalid("cassette %s: %s: the delta path %q is not a clean relative path", c.Dir, k, d.Path)
		}
		if seen[d.Path] {
			return invalid("cassette %s: %s: the delta names %s twice", c.Dir, k, d.Path)
		}
		seen[d.Path] = true
		if a := d.After; a != nil && a.Link == "" {
			if !hexSHA256.MatchString(a.Hash) {
				return invalid("cassette %s: %s: the delta entry %s has no valid content hash", c.Dir, k, d.Path)
			}
			if _, ok := c.Manifest.Files[path.Join(blobsDir, a.Hash)]; !ok {
				return invalid("cassette %s: %s: the content of %s is not in the cassette", c.Dir, k, d.Path)
			}
		}
	}
	return nil
}

// validName reports whether a task id or a check name read from a cassette
// is safe as a path component: exactly what a workflow allows as one
// (letters, digits, '.', '_' and '-', starting with a letter or a digit),
// so that every run that can be exported gives a cassette that opens.
func validName(s string) bool { return workflow.ValidID(s) }

// localPath reports whether name is a clean, relative, slash-separated
// path that stays inside the cassette.
func localPath(name string) bool {
	return name != "" && path.Clean(name) == name && !path.IsAbs(name) && filepath.IsLocal(filepath.FromSlash(name)) &&
		!strings.Contains(name, "\\")
}

// readChecked reads a cassette file and checks it against its hash.
func readChecked(dir, name, want string) ([]byte, error) {
	var limit int64
	if strings.HasPrefix(name, checksDir+"/") {
		limit = MaxCheckOutput
	}
	b, err := readRegular(filepath.Join(dir, filepath.FromSlash(name)), limit)
	if err != nil {
		return nil, invalid("cassette %s: %s: %v", dir, name, err)
	}
	if got := sha256Hex(b); got != want {
		return nil, invalid("cassette %s: %s was changed after export (sha256 %s, the manifest records %s)", dir, name, short(got), short(want))
	}
	return b, nil
}

// readRegular reads the regular file at p, of at most limit bytes when
// limit is positive. The type and the size are those of the file it has
// open, and the open does not wait: a pipe put in a file's place is refused
// and not read, as is a device, and a file that grew is not read past the
// limit.
func readRegular(p string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	switch {
	case err != nil:
		return nil, err
	case !fi.Mode().IsRegular():
		return nil, errors.New("not a regular file")
	case limit > 0 && fi.Size() > limit:
		return nil, fmt.Errorf("%d bytes, more than the %d allowed", fi.Size(), limit)
	}
	if limit <= 0 {
		return io.ReadAll(f)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		return nil, fmt.Errorf("more than the %d bytes allowed", limit)
	}
	return b, err
}

// Read returns a file of the cassette, checked again against its hash.
func (c *Cassette) Read(name string) ([]byte, error) {
	want, ok := c.Manifest.Files[name]
	if !ok {
		return nil, invalid("cassette %s: no file %s", c.Dir, name)
	}
	return readChecked(c.Dir, name, want)
}

// Ref returns the recording a key names.
func (c *Cassette) Ref(k Key) (RecordingRef, bool) {
	r, ok := c.recs[k]
	return r, ok
}

// Recording reads the recording of a reference.
func (c *Cassette) Recording(r RecordingRef) (*Recording, error) {
	b, err := c.Read(path.Join(r.Dir, recordingName))
	if err != nil {
		return nil, err
	}
	var rec Recording
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, invalid("cassette %s: %s/%s: %v", c.Dir, r.Dir, recordingName, err)
	}
	return &rec, nil
}

// Workflow returns workflow.json, byte for byte.
func (c *Cassette) Workflow() ([]byte, error) { return c.Read(WorkflowName) }

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// recordingDir is where the recordings of attempt n of a task are.
func recordingDir(task string, n int, review bool) string {
	d := path.Join(attemptsDir, fmt.Sprintf("%s.%d", task, n))
	if review {
		d = path.Join(d, reviewDir)
	}
	return d
}

// ErrTargetNotEmpty is returned by Write for a target that exists and is
// not an empty directory.
var ErrTargetNotEmpty = errors.New("exists and is not empty")

// CheckTarget refuses a target directory that exists and is not empty.
func CheckTarget(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		if fi, serr := os.Stat(dir); serr == nil && !fi.IsDir() {
			return fmt.Errorf("%s %w", dir, ErrTargetNotEmpty)
		}
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s %w", dir, ErrTargetNotEmpty)
	}
	return nil
}

// Write writes a cassette with the given files (slash-separated paths to
// contents) and manifest into dir: into a sibling temporary directory, then
// renamed, so that a failed write leaves nothing at dir. It fills in
// m.Files and returns the cassette id.
func Write(dir string, m *Manifest, files map[string][]byte) (string, error) {
	if err := CheckTarget(dir); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(abs), "."+filepath.Base(abs)+".tmp-")
	if err != nil {
		return "", err
	}
	done := false
	defer func() {
		if !done {
			os.RemoveAll(tmp)
		}
	}()
	m.Files = map[string]string{}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !localPath(name) || name == ManifestName {
			return "", fmt.Errorf("cassette file %q is not a relative path", name)
		}
		p := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, files[name], 0o644); err != nil {
			return "", err
		}
		m.Files[name] = sha256Hex(files[name])
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(filepath.Join(tmp, ManifestName), raw, 0o644); err != nil {
		return "", err
	}
	if writeHook != nil {
		if err := writeHook(); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err == nil {
		// An empty directory the operator made: replaced by the cassette.
		if err := os.Remove(abs); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp, abs); err != nil {
		return "", err
	}
	done = true
	return sha256Hex(raw), nil
}

// writeHook, when set by a test, is called before the rename; an error
// fails the write there.
var writeHook func() error
