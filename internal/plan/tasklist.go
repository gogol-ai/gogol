package plan

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// TaskList says how a format writes its units in a Markdown task file.
// Everything else about the file is the same for every format and is read
// by ParseTaskLists: checkboxes, fenced code, where a unit ends.
type TaskList struct {
	// Unit reports whether a heading line of the unit's level starts a
	// unit, and then its number and title. An error refuses the file.
	Unit    func(line string) (number int, title string, ok bool, err error)
	Noun    string // what the format calls a unit: "group", "phase"
	Example string // a heading of a unit, for messages
	// Level is the heading level of a unit, 1 to 6; 0 means 2.
	Level int
	// ByPosition says that units have no number of their own: Unit
	// returns 0, and a unit is numbered by its position among the units
	// of all the files read, the first being 1.
	ByPosition bool
	// Shape is what a unit is; see Shape.
	Shape Shape
	// NoDepends makes a dependency line text: the units' dependencies come
	// from elsewhere (a provider program's reply).
	NoDepends bool
}

// Shape is what a unit of a format is.
type Shape uint8

const (
	// ShapeHeading: a heading line that Unit matches; the unit runs to the
	// next heading of its level or above.
	ShapeHeading Shape = iota
	// ShapeItem: a top-level checkbox whose text after the box Unit
	// matches; the unit's tasks are that checkbox and the ones below it,
	// up to the next line that is not blank and not indented.
	ShapeItem
	// ShapeSection: each tasks file is one unit. Unit matches the heading
	// of the section that holds its tasks, which every file has once, and
	// the unit's title is the file's first heading of level 1.
	ShapeSection
)

// TasksFile is a tasks file of a specification: its slash-separated path
// and its bytes as read.
type TasksFile struct {
	Path string
	Data []byte
}

// headingLevel is the level of a Markdown heading line, or 0 when the line
// is not one: one to six "#" followed by a space, a tab or the end of the
// line, an empty heading ("##") included.
func headingLevel(line string) int {
	n := len(line) - len(strings.TrimLeft(line, "#"))
	if n == 0 || n > 6 {
		return 0
	}
	if rest := line[n:]; rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0
	}
	return n
}

// level is the heading level of f's units.
func (f TaskList) level() int {
	if f.Level == 0 {
		return 2
	}
	return f.Level
}

var (
	// A list item that starts with a box: brackets followed by a space or
	// the end of the line, so "- [docs](url)" is not one.
	checkboxRE = regexp.MustCompile(`^[ \t]*[-*][ \t]+\[([^\]]*)\](?:[ \t]+(.*))?$`)
	// A box that can only be a checkbox: x, X, or no letter or digit.
	plainBoxRE = regexp.MustCompile(`^(?:[ \t]*[xX][ \t]*|[^A-Za-z0-9]*)$`)
)

// DependsPrefix starts the line by which a unit declares what it builds on.
// It is that line only in the first column, inside a unit and
// before the unit's first checkbox; anywhere else it is text. The line is
// the same in every format: it does not depend on how a unit's heading is
// written.
const DependsPrefix = "Depends on:"

// dependsLikeRE is a line that is meant as a dependency line, written in
// some other way: another case or spacing, indented, in bold or as a list
// item. Inside a unit, where it is not read as one, it is refused.
var dependsLikeRE = regexp.MustCompile(`(?i)^[ \t>*_-]*depends[ \t]+on[ \t]*[*_]*[ \t]*:`)

// NormalLine is a line as the reader and the generated check compare it:
// without a trailing carriage return, then without trailing spaces and
// tabs. Nothing else is normalized.
func NormalLine(line string) string {
	return strings.TrimRight(strings.TrimSuffix(line, "\r"), " \t")
}

// ParseTaskLists reads the units of the task files of a specification and
// their checkboxes, as one list in the order of the files. A unit runs from
// its heading to the next heading of its level or above (of level 1 or 2
// for units of level 2); a deeper heading is text inside it. Unit numbers
// are unique across the files, and a unit may depend on one of an earlier
// file. A heading line of a unit appears once in its file: the generated
// check finds the unit by it.
//
// Inside a unit every list item that starts with a box is a task, done only
// when the box holds x or X with spaces or tabs around it: "[ ]", "[~]" and
// "[w]" are all open, so no marker makes a task vanish. Outside a unit a
// box that can only be a checkbox is refused, because it would belong to no
// task; a list item that starts with a bracketed word, such as "- [P]
// tasks can run in parallel", is text there.
//
// A unit may declare what it depends on in a line that starts with
// DependsPrefix, before its first checkbox: "none", or numbers of units
// that come before it in the file. Inside a unit, a line that is meant as
// one and is not read as one is refused rather than ignored: written in
// another case or spacing, indented or in bold before the first checkbox,
// or in the first column after it. An indented line after a checkbox is a
// continuation of the task, whatever it says.
//
// Lines are matched as NormalLine gives them; the text of a task keeps its
// spacing as written, apart from the carriage return.
func ParseTaskLists(files []TasksFile, f TaskList) ([]Unit, error) {
	r := &taskReader{files: files, f: f, level: f.level(), seen: map[int]place{}}
	for fi := range files {
		if err := r.file(fi); err != nil {
			return nil, err
		}
	}
	if len(r.units) == 0 {
		paths := make([]string, len(files))
		for i, file := range files {
			paths[i] = file.Path
		}
		return nil, fmt.Errorf("%s: no %s (%s) found", strings.Join(paths, ", "), f.Noun, f.like())
	}
	for _, d := range r.refs {
		to, ok := r.seen[d.to]
		path := files[d.at.file].Path
		if !ok {
			return nil, fmt.Errorf("%s:%d: there is no %s %d", path, d.at.line, f.Noun, d.to)
		}
		if from := r.seen[d.from]; to.file > from.file || to.file == from.file && to.line > from.line {
			before := "before it in the file"
			if to.file != from.file {
				before = "before it: in an earlier tasks file, or above it in its own"
			}
			return nil, fmt.Errorf("%s:%d: %s %d comes after %s %d (%s): %s can depend only on %ss %s", path, d.at.line, f.Noun, d.to, f.Noun, d.from, r.where(to, d.at.file), withArticle(f.Noun), f.Noun, before)
		}
	}
	return r.units, nil
}

// parseUnits reads the units of one tasks file and their checkboxes as
// ParseTaskLists does, without requiring that there be any: a file with no
// unit may have no checkbox that can only be one.
func parseUnits(file TasksFile, f TaskList) ([]Unit, error) {
	r := &taskReader{files: []TasksFile{file}, f: f, level: f.level(), seen: map[int]place{}}
	if err := r.file(0); err != nil {
		return nil, err
	}
	return r.units, nil
}

// headingLines returns the heading lines of a tasks file, outside fenced
// code and as NormalLine gives them, with the numbers of the lines they
// are on: the lines ParseTaskLists can take for a unit's heading.
func headingLines(data []byte) map[string][]int {
	out := map[string][]int{}
	fence := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := NormalLine(sc.Text())
		if isFence(line) {
			fence = !fence
			continue
		}
		if !fence && headingLevel(line) > 0 {
			out[line] = append(out[line], n)
		}
	}
	return out
}

// isFence reports whether a line opens or closes fenced code.
func isFence(line string) bool { return strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") }

// place is a line of one of the files read: an index into them and a line
// number.
type place struct{ file, line int }

// taskReader holds what ParseTaskLists knows across files.
type taskReader struct {
	files []TasksFile
	f     TaskList
	level int
	units []Unit
	seen  map[int]place // unit number -> its heading
	// Named units are checked once every unit is known: a number may be
	// one that comes later, or none at all.
	refs []struct {
		at       place
		from, to int
	}
}

// where names the place p for a message about a line of file fi: "line N"
// in the same file, "path:N" in another.
func (r *taskReader) where(p place, fi int) string {
	if p.file == fi {
		return fmt.Sprintf("line %d", p.line)
	}
	return fmt.Sprintf("%s:%d", r.files[p.file].Path, p.line)
}

// fileState is what taskReader.file knows while it reads one file.
type fileState struct {
	fi         int
	path       string
	headings   map[string]int // what finds a unit (see start) -> its line
	cur        int            // index into r.units, -1 outside a unit
	item       bool           // the previous line belongs to an item of cur
	fence      bool
	declared   int    // line of the dependency line of cur, 0 if it has none
	first      int    // index into r.units of the file's first unit
	firstTitle string // the text of the file's first heading of level 1
}

// file reads the units of file fi.
func (r *taskReader) file(fi int) error {
	st := &fileState{fi: fi, path: r.files[fi].Path, headings: map[string]int{}, cur: -1, first: len(r.units)}
	sc := bufio.NewScanner(bytes.NewReader(r.files[fi].Data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for n := 1; sc.Scan(); n++ {
		if err := r.line(st, n, strings.TrimSuffix(sc.Text(), "\r")); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("%s: %w", st.path, err)
	}
	return r.finishSection(st)
}

// line reads line n of the file, raw without its carriage return.
func (r *taskReader) line(st *fileState, n int, raw string) error {
	line := NormalLine(raw)
	if isFence(line) {
		st.fence = !st.fence
		st.item = false
		return nil
	}
	if st.fence {
		return nil
	}
	if lv := headingLevel(line); lv == 1 && st.firstTitle == "" {
		st.firstTitle = strings.Trim(line[1:], " \t")
	}
	if done, err := r.unitLine(st, n, line); done || err != nil {
		return err
	}
	if done, err := r.dependsLine(st, n, line); done || err != nil {
		return err
	}
	if done, err := r.checkboxLine(st, n, raw, line); done || err != nil {
		return err
	}
	// A continuation line of the item above: indented text that is not
	// a list entry of its own.
	if st.item && line != "" && (line[0] == ' ' || line[0] == '\t') {
		last := &r.units[st.cur].Items[len(r.units[st.cur].Items)-1]
		last.Text += "\n" + raw
		return nil
	}
	st.item = false
	return r.misplacedDepends(st, n, line)
}

// unitLine handles a line that may end the current unit or start one: in
// the first column for units of items, a heading of the units' level or
// above otherwise. done says that nothing more is to be done with it.
func (r *taskReader) unitLine(st *fileState, n int, line string) (done bool, err error) {
	f := r.f
	if f.Shape == ShapeItem && line != "" && line[0] != ' ' && line[0] != '\t' {
		// A line in the first column ends a unit of items; a top-level
		// checkbox whose text matches starts one.
		st.cur, st.item = -1, false
		m := checkboxRE.FindStringSubmatch(line)
		if m == nil || !plainBoxRE.MatchString(m[1]) {
			return true, nil
		}
		num, title, ok, err := f.Unit(m[2])
		if err != nil {
			return true, fmt.Errorf("%s:%d: %v", st.path, n, err)
		}
		if ok {
			if err := r.start(st.fi, n, num, title, m[2], st.headings); err != nil {
				return true, err
			}
			st.cur, st.declared = len(r.units)-1, 0
		}
		// The unit's own box is its first task; a box that starts no
		// unit is refused below.
		return false, nil
	}
	lv := headingLevel(line)
	if lv == 0 || lv > r.level {
		return false, nil
	}
	st.cur, st.item = -1, false
	if lv < r.level {
		return true, nil
	}
	num, title, ok, err := f.Unit(line)
	if err != nil {
		return true, fmt.Errorf("%s:%d: %v", st.path, n, err)
	}
	if !ok {
		return true, nil
	}
	if err := r.start(st.fi, n, num, title, line, st.headings); err != nil {
		return true, err
	}
	st.cur, st.declared = len(r.units)-1, 0
	return true, nil
}

// dependsLine reads a dependency line of the current unit, before its
// first checkbox. done says that the line was one.
func (r *taskReader) dependsLine(st *fileState, n int, line string) (done bool, err error) {
	f := r.f
	value, ok := strings.CutPrefix(line, DependsPrefix)
	if !ok || st.cur < 0 || len(r.units[st.cur].Items) != 0 || f.NoDepends {
		return false, nil
	}
	u := &r.units[st.cur]
	if st.declared > 0 {
		return true, fmt.Errorf("%s:%d: %s %d already says what it depends on, on line %d", st.path, n, f.Noun, u.Number, st.declared)
	}
	deps, err := parseDepends(value, f.Noun)
	if err != nil {
		return true, fmt.Errorf("%s:%d: %v", st.path, n, err)
	}
	for _, d := range deps {
		if d == u.Number {
			return true, fmt.Errorf("%s:%d: %s %d cannot depend on itself", st.path, n, f.Noun, d)
		}
		r.refs = append(r.refs, struct {
			at       place
			from, to int
		}{place{st.fi, n}, u.Number, d})
	}
	u.DependsOn, st.declared = deps, n
	return true, nil
}

// checkboxLine reads a list item that starts with a box: a task of the
// current unit, or outside a unit text or a refused checkbox. done says
// that the line was one.
func (r *taskReader) checkboxLine(st *fileState, n int, raw, line string) (done bool, err error) {
	f := r.f
	m := checkboxRE.FindStringSubmatch(line)
	if m == nil {
		return false, nil
	}
	if st.cur < 0 {
		if !plainBoxRE.MatchString(m[1]) || f.Shape == ShapeSection {
			// A bracketed word, not a task; or, when a file is one
			// unit, a box of another section of it.
			return true, nil
		}
		return true, fmt.Errorf("%s:%d: a checkbox outside %s (%s): it would belong to no task", st.path, n, withArticle(f.Noun), f.like())
	}
	// The text as written: the match on the raw line differs from
	// the one above only in trailing spacing.
	text := ""
	if rm := checkboxRE.FindStringSubmatch(raw); rm != nil {
		text = rm[2]
	}
	// Only spaces and tabs around the x, as in the generated check.
	mark := strings.Trim(m[1], " \t")
	r.units[st.cur].Items = append(r.units[st.cur].Items, Item{Text: text, Done: mark == "x" || mark == "X"})
	st.item = true
	return true, nil
}

// misplacedDepends refuses a line inside a unit that is meant as a
// dependency line and is not read as one.
func (r *taskReader) misplacedDepends(st *fileState, n int, line string) error {
	f := r.f
	if st.cur < 0 || f.NoDepends || !dependsLikeRE.MatchString(line) {
		return nil
	}
	u := r.units[st.cur]
	where := fmt.Sprintf("write it as %q followed by the %s numbers or none, in the first column, between the heading and the first checkbox", DependsPrefix, f.Noun)
	if len(u.Items) > 0 {
		where = fmt.Sprintf("it stands after the %s's first checkbox; move it between the heading and the first checkbox", f.Noun)
	}
	return fmt.Errorf("%s:%d: %s %d: %q looks like a dependency line and is not read as one: %s", st.path, n, f.Noun, u.Number, strings.TrimSpace(line), where)
}

// finishSection checks, when a file is one unit, that the file had its
// section, and gives the unit its title: the file's first heading of
// level 1, or else the file's name without its extension.
func (r *taskReader) finishSection(st *fileState) error {
	f := r.f
	if f.Shape != ShapeSection {
		return nil
	}
	if len(r.units) == st.first {
		return fmt.Errorf("%s: no section %q: every tasks file of this format holds the tasks of one %s under it", st.path, f.Example, f.Noun)
	}
	u := &r.units[st.first]
	u.Title = st.firstTitle
	if u.Title == "" {
		u.Title = strings.TrimSuffix(pathpkg.Base(st.path), pathpkg.Ext(st.path))
	}
	return nil
}

// start begins a unit at line n of file fi. key is what the check finds
// it by: its heading line, or the text of its checkbox after the box.
func (r *taskReader) start(fi, n, num int, title, key string, keys map[string]int) error {
	f, path := r.f, r.files[fi].Path
	if f.Shape == ShapeSection {
		// The section matches with any run of spaces, and the check finds
		// it by its line as written: a second one, however spaced, would
		// be a second unit of the file. keys holds the file's sections.
		for _, first := range keys {
			return fmt.Errorf("%s:%d: the section %q is already on line %d: a file of this format holds the tasks of one %s under it once", path, n, f.Example, first, f.Noun)
		}
	}
	if f.ByPosition {
		num = len(r.units) + 1
	}
	if first, dup := r.seen[num]; dup {
		return fmt.Errorf("%s:%d: %s %d is already defined on %s", path, n, f.Noun, num, r.where(first, fi))
	}
	if first, dup := keys[key]; dup {
		what := "heading"
		if f.Shape == ShapeItem {
			what = "item"
		}
		return fmt.Errorf("%s:%d: the %s %q is already on line %d: the check finds %s by it, so each must be different", path, n, what, key, first, withArticle(f.Noun))
	}
	r.seen[num] = place{fi, n}
	keys[key] = n
	r.units = append(r.units, Unit{Number: num, Title: title, Heading: key, File: path, Level: r.level, Shape: f.Shape})
	return nil
}

// like describes how a unit is written, for messages.
func (f TaskList) like() string {
	switch {
	case f.Shape == ShapeItem:
		return fmt.Sprintf("a top-level checkbox like %q", f.Example)
	case f.Shape == ShapeSection:
		return fmt.Sprintf("below a heading %q", f.Example)
	}
	return fmt.Sprintf("a heading like %q", f.Example)
}

// parseDepends reads the value of a dependency line: "none", or unit
// numbers separated by commas. The result is never nil, so that a unit
// that depends on nothing differs from one that says nothing.
func parseDepends(value, noun string) ([]int, error) {
	value = strings.Trim(value, " \t")
	deps := []int{}
	if value == "none" {
		return deps, nil
	}
	for _, f := range strings.Split(value, ",") {
		f = strings.Trim(f, " \t")
		num, err := strconv.Atoi(f)
		if err != nil || num < 0 || strconv.Itoa(num) != f {
			return nil, fmt.Errorf("%q is not %s number: write \"%s none\" or %s numbers separated by commas, such as \"%s 1, 3\"", f, withArticle(noun), DependsPrefix, noun, DependsPrefix)
		}
		for _, d := range deps {
			if d == num {
				return nil, fmt.Errorf("%s %d is named twice", noun, num)
			}
		}
		deps = append(deps, num)
	}
	return deps, nil
}

// LocalDir returns dir as a slash-separated path relative to the current
// directory, and refuses one that is not a directory inside it. what names
// the directory in the message ("change", "feature").
func LocalDir(dir, what string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("%s: %w", dir, errors.Unwrap(err))
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s: not a directory", dir)
	}
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	rel, err := filepath.Rel(cwd, abs)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s: the %s directory must be inside the current directory, so that prompts can name its files by a relative path", dir, what)
	}
	return filepath.ToSlash(rel), nil
}

// withArticle is the noun of a unit with "a" or "an" before it. A noun
// with a first "u" gets "a", as "unit" does.
func withArticle(noun string) string {
	if noun != "" && strings.Contains("aeio", noun[:1]) {
		return "an " + noun
	}
	return "a " + noun
}
