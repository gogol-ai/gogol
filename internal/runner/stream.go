package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/executor"
)

// TailBytes bounds the stream tail a StreamReader keeps: the last complete
// lines of the stream, at most this many bytes.
const TailBytes = 64 << 10

// StreamReader reads a JSON-lines reply as it arrives. It is an
// io.Writer: every byte the program writes goes through Write, and Response
// gives what ParseResponse would give for the whole output, in bounded
// memory: for each output field and class rule it keeps only the value of
// the last line that matches its where condition and has its path.
//
// A line longer than the line limit is discarded to its end and counted,
// never partly read. Write never fails. A StreamReader is not safe for
// concurrent use; the agent executor reads it only after the process's
// output has been drained.
type StreamReader struct {
	o      Output
	limit  int
	fields []*Field // classes..., error, session, denials, cost, reset_at, usage x5, text
	vals   []any
	have   []bool
	// seen says some line matched the field's where condition, with or
	// without its path.
	seen []bool

	buf       []byte
	overflow  bool // the current line passed the limit and is being dropped
	jsonLines int
	skipped   int
	overLimit int

	tail      [][]byte
	tailBytes int
	done      bool

	live *liveState // nil until OnLiveUsage, and without live_usage

	// The chunks of output.text with join since the last restart line, at
	// most MaxJoinedBytes in all (the end is kept). They are joined into
	// one string only when the reply is read, so a stream of many small
	// chunks costs no copy per chunk. joinHave says a string chunk was
	// read; joinOther holds a value that is not a string, which stands
	// until the next restart.
	joinChunks []string
	joinBytes  int
	joinCut    bool
	joinHave   bool
	joinOther  any
	joinBad    bool

	// The last line matching output.completed's where: its value, whether
	// it had one, and whether any line matched.
	complVal  any
	complHave bool
	complSeen bool

	// forbidden is the first tool of output.forbidden_tools the stream
	// showed being called; onForbidden is told of it, once, from Write.
	forbidden   string
	onForbidden func(string)
	// onUnchecked is told, once, from Write, of the first line too long to
	// be checked for forbidden tools.
	onUnchecked func()
	// calls maps the id of each forbidden call seen, when the mapping
	// waits for its result, to the tool's name.
	calls map[string]string
}

// MaxJoinedBytes bounds a joined reply text; beyond it the beginning is
// dropped, since a reply's verdict comes at its end.
const MaxJoinedBytes = 4 << 20

// liveState accumulates output.live_usage (live spend stop): per message id
// its model and the largest value of each count, per model the totals.
type liveState struct {
	m        *LiveUsageMapping
	msgs     map[string]*liveMsg
	totals   map[string]*[4]int64 // by model; "" for no known model
	lines    int
	discard  int
	conflict bool
	onLine   func(executor.LiveUsage)
}

type liveMsg struct {
	model  string
	named  bool
	counts [4]int64
}

// NewStreamReader returns a reader for replies mapped by o. lineLimit bounds
// one line in bytes, without its newline; 0 means no limit.
func NewStreamReader(o Output, lineLimit int) *StreamReader {
	r := &StreamReader{o: o, limit: lineLimit, fields: streamFields(o)}
	r.vals = make([]any, len(r.fields))
	r.have = make([]bool, len(r.fields))
	r.seen = make([]bool, len(r.fields))
	return r
}

// OnLiveUsage turns on the accumulation of output.live_usage, which a
// reader does only for a metered run, and sets fn to be called, after each
// line that matches it, with the live usage so far. It is called from
// Write. Call it before the first Write; it does nothing for a mapping
// without live_usage.
func (r *StreamReader) OnLiveUsage(fn func(executor.LiveUsage)) {
	if r.o.LiveUsage == nil {
		return
	}
	if r.live == nil {
		r.live = &liveState{m: r.o.LiveUsage, msgs: map[string]*liveMsg{}, totals: map[string]*[4]int64{}}
	}
	r.live.onLine = fn
}

// OnForbidden sets fn to be called, from Write and at most once, with the
// first forbidden tool the stream shows called (see ForbiddenToolsField), so
// the caller can stop the program at once. Call it before the first Write.
func (r *StreamReader) OnForbidden(fn func(tool string)) { r.onForbidden = fn }

// Forbidden finishes the stream and returns the first forbidden tool it
// showed being called, or "". It calls no OnForbidden or OnLiveUsage
// function for a last line without a newline: the program has ended.
func (r *StreamReader) Forbidden() string {
	r.quiet()
	r.finish()
	return r.forbidden
}

// Unchecked finishes the stream and returns how many of its lines could
// not be checked for forbidden tools (over the line limit), when the
// mapping declares output.forbidden_tools; 0 otherwise.
func (r *StreamReader) Unchecked() int {
	r.quiet()
	r.finish()
	if r.o.ForbiddenTools == nil {
		return 0
	}
	return r.overLimit
}

// OnUnchecked sets fn to be called, from Write and at most once, as soon
// as a line passes the line limit while the mapping declares
// output.forbidden_tools: that line is skipped unread and may hold a
// forbidden call, so the caller can stop the program at once. Call it
// before the first Write.
func (r *StreamReader) OnUnchecked(fn func()) { r.onUnchecked = fn }

// quiet drops the callbacks: what is read from now on was written by a
// program that has ended.
func (r *StreamReader) quiet() {
	r.onForbidden, r.onUnchecked = nil, nil
	if r.live != nil {
		r.live.onLine = nil
	}
}

// LiveUsage finishes the stream, so that a last line without a newline is
// counted whatever ended the program, and returns the live usage read, and
// whether it was accumulated (OnLiveUsage on a mapping with live_usage).
// The last line calls no OnLiveUsage function: the program has ended.
// Unreadable counts the lines that were not JSON or were over the line
// limit, any of which may have carried usage.
func (r *StreamReader) LiveUsage() (executor.LiveUsage, bool) {
	if r.live == nil {
		return executor.LiveUsage{}, false
	}
	r.live.onLine = nil
	r.finish()
	return r.liveUsage(), true
}

func (r *StreamReader) liveUsage() executor.LiveUsage {
	l := r.live
	u := executor.LiveUsage{Models: make(map[string]executor.LiveCounts, len(l.totals)), Lines: l.lines,
		Discarded: l.discard, Unreadable: r.skipped + r.overLimit, ModelConflict: l.conflict}
	for model, t := range l.totals {
		u.Models[model] = executor.LiveCounts{Input: t[0], CacheRead: t[1], CacheWrite: t[2], Output: t[3]}
	}
	return u
}

// observeLive counts one decoded line under output.live_usage. Whatever is
// doubtful counts as less: a line with an invalid count, or without its id
// when the mapping declares one, counts as nothing and is counted as
// discarded; a message keeps the first model named for it; totals saturate.
func (r *StreamReader) observeLive(m map[string]any) {
	l := r.live
	if !matches(m, l.m.Where) {
		return
	}
	defer func() {
		if l.onLine != nil {
			l.onLine(r.liveUsage())
		}
	}()
	var counts [4]int64
	var have [4]bool
	found := false
	for k, path := range l.m.paths() {
		if path == "" {
			continue
		}
		v, ok := walk(m, path)
		if !ok {
			continue
		}
		c, valid := usageCount(v)
		if !valid {
			l.discard++
			return
		}
		counts[k], have[k], found = c, true, true
	}
	if !found {
		l.discard++
		return
	}
	model, named := "", false
	if l.m.Model != "" {
		if v, ok := walk(m, l.m.Model); ok {
			if s, isStr := v.(string); isStr && s != "" {
				model, named = s, true
			}
		}
	}
	if l.m.ID == "" {
		l.lines++
		l.add(model, counts)
		return
	}
	id, ok := liveID(m, l.m.ID)
	if !ok {
		l.discard++
		return
	}
	l.lines++
	msg := l.msgs[id]
	if msg == nil {
		msg = &liveMsg{}
		l.msgs[id] = msg
	}
	switch {
	case named && !msg.named:
		// The message's tokens so far move from no known model to it.
		l.sub("", msg.counts)
		l.add(model, msg.counts)
		msg.model, msg.named = model, true
	case named && model != msg.model:
		l.conflict = true
	}
	var grow [4]int64
	for k := range counts {
		if have[k] && counts[k] > msg.counts[k] {
			grow[k] = counts[k] - msg.counts[k]
			msg.counts[k] = counts[k]
		}
	}
	l.add(msg.model, grow)
}

// liveID reads a message id: a non-empty string, or a whole number.
func liveID(m map[string]any, path string) (string, bool) {
	switch v, _ := walk(m, path); id := v.(type) {
	case string:
		return id, id != ""
	case float64:
		if id == math.Trunc(id) {
			return strconv.FormatFloat(id, 'f', -1, 64), true
		}
	}
	return "", false
}

func (l *liveState) add(model string, c [4]int64) {
	t := l.totals[model]
	if t == nil {
		t = &[4]int64{}
		l.totals[model] = t
	}
	for k := range c {
		t[k] = satAdd(t[k], c[k])
	}
}

// sub takes counts back from a model's totals; only counts once added are
// taken, so nothing goes below zero.
func (l *liveState) sub(model string, c [4]int64) {
	t := l.totals[model]
	if t == nil {
		return
	}
	for k := range c {
		t[k] = max(t[k]-c[k], 0)
	}
}

// satAdd adds two non-negative counts, saturating instead of wrapping.
func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// streamFields lists the fields a reply is read from, in the order extract
// uses: every class rule, then error, session, denials, cost, reset_at, the
// five usage counts (input, cache_read, cache_write, output, reasoning) and
// text (last: Response relies on it). A nil entry is a field the mapping
// does not declare. Each field keeps the last line matching its own where,
// whatever the line's type: reset_at may come from another event than the
// result.
func streamFields(o Output) []*Field {
	var out []*Field
	for _, rule := range o.Classes {
		if rule.onExit() {
			// Read from the exit code (Response.Exited), not from a line.
			out = append(out, nil)
			continue
		}
		out = append(out, &Field{Path: rule.Path, Where: rule.Where})
	}
	var denials *Field
	if d := o.Denials; d != nil {
		denials = &Field{Path: d.Path, Where: d.Where}
	}
	var reset *Field
	if r := o.ResetAt; r != nil {
		reset = &Field{Path: r.Path, Where: r.Where}
	}
	out = append(out, o.Error, o.Session, denials, o.Cost, reset)
	if u := o.Usage; u != nil {
		out = append(out, u.fields()...)
	} else {
		out = append(out, nil, nil, nil, nil, nil)
	}
	return append(out, o.Text)
}

// Write consumes a chunk of the stream. It always accepts all of p.
func (r *StreamReader) Write(p []byte) (int, error) {
	n := len(p)
	if r.done {
		return n, nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !r.overflow {
			if r.limit > 0 && len(r.buf)+len(chunk) > r.limit {
				r.overflow, r.buf = true, r.buf[:0]
				if r.o.ForbiddenTools != nil && r.onUnchecked != nil {
					// The line is skipped unread and may hold a forbidden
					// call: the caller stops the program now, not when the
					// line or the program ends.
					fn := r.onUnchecked
					r.onUnchecked = nil
					fn()
				}
			} else {
				r.buf = append(r.buf, chunk...)
			}
		}
		if i < 0 {
			break
		}
		r.endLine()
		p = p[i+1:]
	}
	return n, nil
}

// endLine handles the line in the buffer (or the one dropped as too long).
func (r *StreamReader) endLine() {
	if r.overflow {
		r.overflow = false
		r.overLimit++
		return
	}
	r.line(r.buf)
	r.buf = r.buf[:0]
}

func (r *StreamReader) line(raw []byte) {
	ln := bytes.TrimSpace(raw)
	if len(ln) == 0 {
		return
	}
	r.keepTail(ln)
	var m map[string]any
	if err := json.Unmarshal(ln, &m); err != nil {
		r.skipped++
		return
	}
	r.jsonLines++
	r.observe(m)
	if r.live != nil {
		r.observeLive(m)
	}
}

// observe updates every field from one decoded line: the last line that
// matches a field and has its path wins, as when reading the whole output;
// a joined text field adds to its concatenation instead.
func (r *StreamReader) observe(m map[string]any) {
	text := len(r.fields) - 1
	for i, f := range r.fields {
		if f == nil {
			continue
		}
		if i == text && f.Join {
			r.observeJoined(m, f)
			continue
		}
		if !matches(m, f.Where) {
			continue
		}
		r.seen[i] = true
		if v, ok := walk(m, f.Path); ok {
			r.vals[i], r.have[i] = v, true
		}
	}
	if c := r.o.Completed; c != nil && matches(m, c.Where) {
		r.complSeen = true
		r.complVal, r.complHave = walk(m, c.Path)
	}
	if f := r.o.ForbiddenTools; f != nil && r.forbidden == "" {
		r.observeForbidden(m, f)
	}
}

// observeForbidden finds a forbidden call in one line: the call itself,
// or with output.forbidden_tools.result the line that shows a forbidden
// call (by its id) succeeded.
func (r *StreamReader) observeForbidden(m map[string]any, f *ForbiddenToolsField) {
	if res := f.Result; res != nil && len(r.calls) > 0 && matches(m, res.Where) {
		if id, ok := idOf(m, res.ID); ok {
			if name, called := r.calls[id]; called {
				r.forbid(name)
				return
			}
		}
	}
	if !matches(m, f.Where) {
		return
	}
	v, ok := walk(m, f.Path)
	name, isStr := v.(string)
	if !ok || !isStr || !contains(f.Names, name) {
		return
	}
	if f.Result == nil {
		r.forbid(name)
		return
	}
	if id, ok := idOf(m, f.ID); ok {
		if r.calls == nil {
			r.calls = map[string]string{}
		}
		r.calls[id] = name
	}
}

func (r *StreamReader) forbid(name string) {
	r.forbidden = name
	if r.onForbidden != nil {
		r.onForbidden(name)
	}
}

// idOf reads a call id: a string, or a number as its text.
func idOf(m map[string]any, path string) (string, bool) {
	v, ok := walk(m, path)
	if !ok || v == nil {
		return "", false
	}
	switch v := v.(type) {
	case string:
		return v, v != ""
	case bool, map[string]any, []any:
		return "", false
	}
	return usageText(v), true
}

// observeJoined updates a text field with join from one line: a restart
// line empties it, a matching line adds its string value. A value that is
// not a string is kept as the field's value, so the reply reports it,
// until the next restart.
func (r *StreamReader) observeJoined(m map[string]any, f *Field) {
	text := len(r.fields) - 1
	if len(f.Restart) > 0 && matches(m, f.Restart) {
		r.joinChunks, r.joinBytes, r.joinCut = nil, 0, false
		r.joinHave, r.joinOther, r.joinBad = false, nil, false
		return
	}
	if !matches(m, f.Where) {
		return
	}
	r.seen[text] = true
	v, ok := walk(m, f.Path)
	if !ok || r.joinBad {
		return
	}
	str, isStr := v.(string)
	if !isStr {
		r.joinOther, r.joinBad = v, true
		return
	}
	r.joinHave = true
	if str == "" {
		return
	}
	r.joinChunks = append(r.joinChunks, str)
	r.joinBytes += len(str)
	for r.joinBytes > MaxJoinedBytes {
		r.joinCut = true
		over := r.joinBytes - MaxJoinedBytes
		if first := r.joinChunks[0]; len(first) <= over {
			r.joinBytes -= len(first)
			r.joinChunks[0] = ""
			r.joinChunks = r.joinChunks[1:]
		} else {
			// Cut at a character's start, so the kept end stays UTF-8.
			for over < len(first) && !utf8.RuneStart(first[over]) {
				over++
			}
			r.joinChunks[0] = first[over:]
			r.joinBytes -= over
		}
	}
}

// joinedValue sets the joined text field's value from its chunks.
func (r *StreamReader) joinedValue() {
	text := len(r.fields) - 1
	if text < 0 || r.fields[text] == nil || !r.fields[text].Join {
		return
	}
	switch {
	case r.joinBad:
		r.vals[text], r.have[text] = r.joinOther, true
	case r.joinHave:
		r.vals[text], r.have[text] = strings.Join(r.joinChunks, ""), true
	default:
		r.vals[text], r.have[text] = nil, false
	}
}

// keepTail appends a complete line to the tail and drops the oldest lines
// beyond TailBytes. A line longer than TailBytes empties the tail: it holds
// whole lines only.
func (r *StreamReader) keepTail(ln []byte) {
	size := len(ln) + 1
	if size > TailBytes {
		r.tail, r.tailBytes = nil, 0
		return
	}
	line := make([]byte, size)
	copy(line, ln)
	line[len(ln)] = '\n'
	r.tail = append(r.tail, line)
	r.tailBytes += size
	for r.tailBytes > TailBytes {
		r.tailBytes -= len(r.tail[0])
		r.tail[0] = nil
		r.tail = r.tail[1:]
	}
}

// finish handles a final line with no newline. Later writes are ignored.
func (r *StreamReader) finish() {
	if r.done {
		return
	}
	if r.overflow || len(r.buf) > 0 {
		r.endLine()
	}
	r.done = true
}

// Response finishes the stream and reads the reply from it, as
// ParseResponse does for the whole output. It may be called more than once.
func (r *StreamReader) Response() (Response, error) {
	r.finish()
	r.joinedValue()
	resp, err := extract(r.o, func(i int) (any, bool) { return r.vals[i], r.have[i] }, r.skipped)
	resp.OverLimitLines = r.overLimit
	resp.Forbidden = r.forbidden
	resp.Incomplete = r.incomplete()
	if r.joinCut {
		resp.TextNote = fmt.Sprintf("the joined reply text passed %d bytes; only its end was kept", MaxJoinedBytes)
	}
	if err != nil && r.o.Text != nil && !r.have[len(r.fields)-1] && resp.Error == "" && resp.Class == "" {
		err = r.missingText()
	}
	return resp, err
}

// missingText explains a stream with no reply text: by the line the text
// field selects when no line matched it, which for claude reads "the stream
// ended without a type=result line".
func (r *StreamReader) missingText() error {
	t := r.o.Text
	switch {
	case len(t.Where) > 0 && !r.seen[len(r.fields)-1]:
		return fmt.Errorf("the stream ended without a %s line%s", whereText(t.Where), r.overLimitSuffix())
	case r.jsonLines == 0:
		return fmt.Errorf("reply has no JSON lines%s", r.overLimitSuffix())
	}
	return fmt.Errorf("reply has no text at %q%s%s", t.Path, whereSuffix(t), r.overLimitSuffix())
}

// incomplete says why output.completed is not met, or "" when it is or the
// mapping declares none.
func (r *StreamReader) incomplete() string {
	c := r.o.Completed
	if c == nil {
		return ""
	}
	where := ""
	if len(c.Where) > 0 {
		where = " " + whereText(c.Where)
	}
	switch {
	case !r.complSeen:
		return fmt.Sprintf("the stream ended without a%s line, which shows the program finished%s", where, r.overLimitSuffix())
	case !r.complHave:
		return fmt.Sprintf("the last%s line has no %q, which shows the program finished", where, c.Path)
	case !scalarEquals(r.complVal, c.Equals):
		return fmt.Sprintf("the last%s line has %s=%s, not %s", where, c.Path, clip(usageText(r.complVal), 80), c.Equals)
	}
	return ""
}

func (r *StreamReader) overLimitSuffix() string {
	if r.overLimit == 0 {
		return ""
	}
	return fmt.Sprintf(" (%d line(s) over the line limit were skipped)", r.overLimit)
}

// Tail returns the last complete lines of the stream, at most TailBytes.
func (r *StreamReader) Tail() []byte {
	var b bytes.Buffer
	for _, ln := range r.tail {
		b.Write(ln)
	}
	return b.Bytes()
}
