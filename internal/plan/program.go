//go:build unix

package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gogol-ai/gogol/internal/procrun"
)

// Limits of a provider program's output.
const (
	// MaxReply is the most a program may write to its standard output:
	// the first byte past it stops the program.
	MaxReply = 8 << 20
	// StderrTail is how much of the end of its standard error is kept and
	// shown when it fails.
	StderrTail = 64 << 10
	// EnvProviderProtocol tells the program the protocol version of its
	// request.
	EnvProviderProtocol = "GOGOL_PROVIDER_PROTOCOL"
	// programGrace is how long the program's group has between SIGTERM
	// and SIGKILL when it is stopped.
	programGrace = time.Second
)

// ProgramPath finds the program of a program provider whose file was found
// in dir: a name without "/" in PATH, a path with "/" as it is when
// absolute and relative to dir otherwise. The result is an
// absolute path.
func (p *ProviderFile) ProgramPath(dir string) (string, error) {
	name := p.Program.Command[0]
	found, err := procrun.LookPath(name, dir, nil)
	if err == nil {
		return found, nil
	}
	if !strings.Contains(name, "/") {
		// A bare name is looked up in PATH only, never beside the file.
		return "", fmt.Errorf("program %s: no executable file of that name in an absolute directory of PATH", Printable(name))
	}
	where := name
	if !filepath.IsAbs(name) {
		where = filepath.Join(dir, name)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, exec.ErrNotFound) {
		return "", fmt.Errorf("program %s: %s is not an executable file", Printable(name), Printable(where))
	}
	return "", fmt.Errorf("program %s: %s: %s", Printable(name), Printable(where), Printable(err.Error()))
}

// ProgramRun is what running a provider program gave.
type ProgramRun struct {
	Path  string // the program run, absolute
	Reply []byte // its standard output
	// Leftovers says that processes it left in its group were stopped.
	Leftovers bool
}

// SpecDir is a specification directory resolved once, for a provider
// program to be run on and its reply to be read against: a program and
// the plan read the same directory even if a symbolic link on the way to
// it changes while the program runs.
type SpecDir struct {
	rel string // relative to the current directory, slash-separated, free of links
}

// ResolveSpecDir resolves dir, a directory inside the current one, as
// LocalDir does.
func ResolveSpecDir(dir string) (SpecDir, error) {
	rel, err := LocalDir(dir, "specification")
	if err != nil {
		return SpecDir{}, err
	}
	return SpecDir{rel: rel}, nil
}

// Path is the directory relative to the current one, slash-separated, its
// links resolved when it was resolved.
func (d SpecDir) Path() string { return d.rel }

// RunProgram runs the program of a program provider found in dir for the
// specification directory specDir: once, in the current
// directory, with the request on its standard input and EnvProviderProtocol
// added to gogol's environment, as the leader of a process group that is
// stopped when it exits, when its timeout passes and when ctx ends. It
// writes no file. An error says how the program failed and shows the end
// of its standard error.
func (p *ProviderFile) RunProgram(ctx context.Context, dir string, specDir SpecDir) (*ProgramRun, error) {
	rel := specDir.rel
	if rel == "" {
		return nil, errors.New("the specification directory was not resolved")
	}
	prog, err := p.ProgramPath(dir)
	if err != nil {
		return nil, err
	}
	request, err := json.Marshal(struct {
		Protocol      int    `json:"protocol"`
		Provider      string `json:"provider"`
		Specification string `json:"specification"`
	}{ProgramProtocol, p.Name, rel})
	if err != nil {
		return nil, err
	}
	env := append(os.Environ(), EnvProviderProtocol+"="+strconv.Itoa(ProgramProtocol))
	res, err := procrun.Capture(ctx, procrun.Captured{
		Path:       prog,
		Args:       p.Program.Command,
		Env:        env,
		Stdin:      request,
		Timeout:    p.Program.Timeout,
		MaxStdout:  MaxReply,
		StderrTail: StderrTail,
		KillGrace:  programGrace,
	})
	cmd := p.Program.CommandText()
	if err != nil {
		return nil, fmt.Errorf("program %s could not be started: %v", cmd, err)
	}
	var how string
	switch {
	case res.Overflow:
		how = fmt.Sprintf("wrote more than %d MiB to its standard output and was stopped", MaxReply>>20)
	case res.TimedOut:
		how = fmt.Sprintf("did not finish within its timeout of %s and was stopped", p.Program.Timeout)
	case res.Cancelled:
		how = "was running when gogol plan was interrupted; its reply is not used"
	case res.Signal != 0:
		how = fmt.Sprintf("was ended by signal %d (%v)", int(res.Signal), res.Signal)
	case res.ExitCode != 0:
		how = fmt.Sprintf("exited with status %d", res.ExitCode)
	case res.StdoutCut:
		// What was read may be a valid object that is only the start of
		// the reply: a process that left the group still held the pipe.
		how = fmt.Sprintf("exited, but a process it started outside its process group still held its standard output open %s later, so its reply may be incomplete", procrun.ReaderWait)
	default:
		return &ProgramRun{Path: prog, Reply: res.Stdout, Leftovers: res.Leftovers}, nil
	}
	msg := fmt.Sprintf("program %s %s", cmd, how)
	if tail := strings.TrimRight(string(res.Stderr), "\n"); tail != "" {
		head := "its standard error"
		if res.StderrDropped {
			head = fmt.Sprintf("the last %d KiB of its standard error", StderrTail>>10)
		}
		msg += "; " + head + ":\n  " + strings.ReplaceAll(tail, "\n", "\n  ")
	}
	return nil, errors.New(msg)
}

// ReadReply makes the Spec of the specification directory specDir from the
// reply of the provider's program: it decodes the reply,
// checks its values, reads the tasks files it names under the rules of a
// provider file's tasks file, checks that each unit is one heading of its
// file, takes each unit's tasks from the file, and checks the files a
// prompt is to name. The Spec's ReplySum is the hash of the reply.
func (p *ProviderFile) ReadReply(specDir SpecDir, reply []byte) (*Spec, error) {
	rel := specDir.rel
	if rel == "" {
		return nil, errors.New("the specification directory was not resolved")
	}
	r, err := decodeReply(reply)
	if err != nil {
		return nil, fmt.Errorf("the reply of program %s: %v", p.Program.CommandText(), err)
	}
	if err := r.check(); err != nil {
		return nil, fmt.Errorf("the reply of program %s: %v", p.Program.CommandText(), err)
	}
	proj, err := openProject()
	if err != nil {
		return nil, err
	}
	defer proj.root.Close()

	tasks := make([]TasksFile, len(r.tasks))
	for i, t := range r.tasks {
		if tasks[i], err = readTasksFile(proj.root, rel, t, p.Name); err != nil {
			return nil, err
		}
	}
	units, err := r.read(tasks)
	if err != nil {
		return nil, err
	}

	s := &Spec{
		Provider: p.Name,
		ReplySum: sum(reply),
		Name:     path.Base(rel),
		Dir:      rel,
		UnitNoun: r.noun,
		Tasks:    tasks,
		Units:    units,
	}
	named := map[string]string{} // the path a file resolves to -> the field that named it
	for i, t := range tasks {
		named[t.Path] = fmt.Sprintf("tasks[%d]", i)
		s.Sources = append(s.Sources, Source{Path: t.Path, Note: "the task list"})
	}
	for i, f := range r.files {
		field := fmt.Sprintf("files[%d]", i)
		file := f.path
		if f.root != RootProject {
			file = rel + "/" + f.path
		}
		at, info, err := proj.lstat(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s: %s: no such file: the program of the %s provider names it", field, file, p.Name)
		case err != nil:
			return nil, fmt.Errorf("%s: %s: %v", field, file, underlying(err))
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("%s: %s: not a regular file (a symbolic link is not followed)", field, file)
		}
		if first, dup := named[at]; dup {
			if strings.HasPrefix(first, "tasks[") {
				return nil, fmt.Errorf("%s: %s is a tasks file (%s): a prompt names it as the task list already", field, file, first)
			}
			return nil, fmt.Errorf("%s: %s is the file %s names already", field, file, first)
		}
		named[at] = field
		s.Sources = append(s.Sources, Source{Path: file, Note: f.note})
	}
	return s, nil
}

// reply is a provider program's reply, protocol 1, as decoded.
type reply struct {
	protocol int
	noun     string
	tasks    []string
	units    []replyUnit
	files    []replyFile
}

type replyUnit struct {
	number    int
	title     string
	heading   string
	tasksFile string // "" when absent
	// dependsOn is nil when the field is absent, and empty and not nil for
	// [], as Unit.DependsOn has it.
	dependsOn []int
}

type replyFile struct {
	path, note, root string
}

// replyDecoder reads a reply token by token: encoding/json decoding into
// structs matches keys without regard to case, takes the last of two equal
// keys and cannot tell an absent field from a zero value. It
// knows the fields of protocol 1 and nothing else.
type replyDecoder struct {
	d *json.Decoder
}

// checkSurrogates refuses a \\u escape of a UTF-16 surrogate that is not
// one half of a pair, which encoding/json would turn into U+FFFD instead.
// A backslash outside a string is not JSON and is left to the decoder.
func checkSurrogates(data []byte) error {
	hex4 := func(i int) (rune, bool) {
		if i+6 > len(data) || data[i] != '\\' || data[i+1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(data[i+2:i+6]), 16, 16)
		return rune(v), err == nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		r, ok := hex4(i)
		switch {
		case !ok:
			i++ // another escape: skip the character it escapes
		case r >= 0xD800 && r < 0xDC00:
			if lo, ok := hex4(i + 6); ok && lo >= 0xDC00 && lo < 0xE000 {
				i += 11
				continue
			}
			return fmt.Errorf("byte %d: the escape %s is half of a UTF-16 surrogate pair without its other half", i, data[i:i+6])
		case r >= 0xDC00 && r < 0xE000:
			return fmt.Errorf("byte %d: the escape %s is half of a UTF-16 surrogate pair without its other half", i, data[i:i+6])
		default:
			i += 5
		}
	}
	return nil
}

// decodeReply decodes data under the rules of the form of a reply: one
// JSON object and white space, valid UTF-8, at most MaxReply bytes, keys
// exact and given once, no unknown key, required fields present, no null,
// no NUL in a string, numbers as plain positive integers. Errors name the
// field.
func decodeReply(data []byte) (*reply, error) {
	if len(data) > MaxReply {
		return nil, fmt.Errorf("it is larger than %d MiB", MaxReply>>20)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("it is not valid UTF-8")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("it is empty: the program wrote nothing to its standard output")
	}
	if err := checkSurrogates(data); err != nil {
		return nil, err
	}
	dec := &replyDecoder{d: json.NewDecoder(bytes.NewReader(data))}
	dec.d.UseNumber()
	r := &reply{}
	err := dec.object("", []string{"protocol", "noun", "tasks", "units"}, func(key, at string) error {
		var err error
		switch key {
		case "protocol":
			r.protocol, err = dec.number(at)
		case "noun":
			r.noun, err = dec.str(at)
		case "tasks":
			r.tasks = []string{}
			err = dec.array(at, func(at string) error {
				t, err := dec.str(at)
				r.tasks = append(r.tasks, t)
				return err
			})
		case "units":
			r.units = []replyUnit{}
			err = dec.array(at, func(at string) error {
				u, err := dec.unit(at)
				r.units = append(r.units, u)
				return err
			})
		case "files":
			r.files = []replyFile{}
			err = dec.array(at, func(at string) error {
				f, err := dec.file(at)
				r.files = append(r.files, f)
				return err
			})
		default:
			return fmt.Errorf("%s: protocol 1 has no such field (it has protocol, noun, tasks, units and files)", at)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if _, err := dec.d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows the reply's object: the reply is one JSON object")
	}
	return r, nil
}

func (dec *replyDecoder) unit(at string) (replyUnit, error) {
	var u replyUnit
	err := dec.object(at, []string{"number", "title", "heading"}, func(key, at string) error {
		var err error
		switch key {
		case "number":
			u.number, err = dec.number(at)
		case "title":
			u.title, err = dec.str(at)
		case "heading":
			u.heading, err = dec.str(at)
		case "tasks_file":
			u.tasksFile, err = dec.str(at)
			if err == nil && u.tasksFile == "" {
				err = fmt.Errorf("%s: the path is empty", at)
			}
		case "depends_on":
			u.dependsOn = []int{}
			err = dec.array(at, func(at string) error {
				n, err := dec.number(at)
				u.dependsOn = append(u.dependsOn, n)
				return err
			})
		default:
			return fmt.Errorf("%s: protocol 1 has no such field of a unit (it has number, title, heading, tasks_file and depends_on; gogol reads a unit's tasks from its tasks file)", at)
		}
		return err
	})
	return u, err
}

func (dec *replyDecoder) file(at string) (replyFile, error) {
	f := replyFile{root: RootSpecification}
	err := dec.object(at, []string{"path", "note"}, func(key, at string) error {
		var err error
		switch key {
		case "path":
			f.path, err = dec.str(at)
		case "note":
			f.note, err = dec.str(at)
		case "root":
			f.root, err = dec.str(at)
		default:
			return fmt.Errorf("%s: protocol 1 has no such field of a file (it has path, note and root)", at)
		}
		return err
	})
	return f, err
}

// field is the path of a field for a message: "units[2].depends_on[0]".
func field(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}

// what names a value for a message: the reply itself at the top.
func what(at string) string {
	if at == "" {
		return "the reply"
	}
	return at
}

// token reads the next token of the value at; a null is refused.
func (dec *replyDecoder) token(at string) (json.Token, error) {
	t, err := dec.d.Token()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: the reply ends before the value", what(at))
	}
	if err != nil {
		return nil, fmt.Errorf("%s: not JSON: %v", what(at), err)
	}
	if t == nil {
		return nil, fmt.Errorf("%s: null is not allowed; leave an optional field out instead", what(at))
	}
	return t, nil
}

// object reads an object at at, calling each for every key with the
// field's path; each must read the value. A key given twice, and a
// required key that is absent, are refused.
func (dec *replyDecoder) object(at string, required []string, each func(key, at string) error) error {
	t, err := dec.token(at)
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("%s: must be a JSON object, not %s", what(at), kind(t))
	}
	seen := map[string]bool{}
	for dec.d.More() {
		t, err := dec.d.Token()
		if err != nil {
			return fmt.Errorf("%s: not JSON: %v", what(at), err)
		}
		key, _ := t.(string)
		f := field(at, key)
		if seen[key] {
			return fmt.Errorf("%s: the field is given twice", f)
		}
		seen[key] = true
		if err := each(key, f); err != nil {
			return err
		}
	}
	if _, err := dec.d.Token(); err != nil {
		return fmt.Errorf("%s: not JSON: %v", what(at), err)
	}
	for _, k := range required {
		if !seen[k] {
			return fmt.Errorf("%s: the field is missing", field(at, k))
		}
	}
	return nil
}

// array reads an array at at, calling each for every element with its
// path.
func (dec *replyDecoder) array(at string, each func(at string) error) error {
	t, err := dec.token(at)
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '[' {
		return fmt.Errorf("%s: must be a JSON array, not %s", at, kind(t))
	}
	for i := 0; dec.d.More(); i++ {
		if err := each(fmt.Sprintf("%s[%d]", at, i)); err != nil {
			return err
		}
	}
	if _, err := dec.d.Token(); err != nil {
		return fmt.Errorf("%s: not JSON: %v", at, err)
	}
	return nil
}

func (dec *replyDecoder) str(at string) (string, error) {
	t, err := dec.token(at)
	if err != nil {
		return "", err
	}
	s, ok := t.(string)
	if !ok {
		return "", fmt.Errorf("%s: must be a string, not %s", at, kind(t))
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%s: the string holds a NUL character", at)
	}
	return s, nil
}

// plainInt is a whole number from 1 written as decimal digits.
var plainInt = regexp.MustCompile(`^[1-9][0-9]*$`)

// maxNumber is the largest number of a reply: what fits in 32 bits.
const maxNumber = 2147483647

func (dec *replyDecoder) number(at string) (int, error) {
	t, err := dec.token(at)
	if err != nil {
		return 0, err
	}
	n, ok := t.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s: must be a number, not %s", at, kind(t))
	}
	v, err := strconv.Atoi(n.String())
	if !plainInt.MatchString(n.String()) || err != nil || v > maxNumber {
		return 0, fmt.Errorf("%s: %s must be a whole number from 1 to %d written in decimal digits, without sign, fraction or exponent", at, n, maxNumber)
	}
	return v, nil
}

// kind names a token's kind for a message.
func kind(t json.Token) string {
	switch v := t.(type) {
	case json.Delim:
		if v == '{' {
			return "an object"
		}
		return "an array"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "true or false"
	}
	return "null"
}

// oneLine reports whether s is one line: no control character but a tab.
func oneLine(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) < 0
}

// check checks the values of a decoded reply.
func (r *reply) check() error {
	if r.protocol != ProgramProtocol {
		return fmt.Errorf("protocol: %d, but protocol %d was requested", r.protocol, ProgramProtocol)
	}
	if !unitNounRE.MatchString(r.noun) {
		return fmt.Errorf("noun: %q must be one word of lower-case letters a to z, such as group or phase", r.noun)
	}
	if len(r.tasks) == 0 {
		return errors.New("tasks: the list is empty; name at least one tasks file")
	}
	index := map[string]int{}
	for i, t := range r.tasks {
		if err := checkPath(t); err != nil {
			return fmt.Errorf("tasks[%d]: %q: %v", i, t, err)
		}
		if strings.ContainsAny(t, tasksPattern) {
			return fmt.Errorf("tasks[%d]: %q: the tasks path must not hold the pattern characters * ? [ ] or a backslash", i, t)
		}
		if first, dup := index[t]; dup {
			return fmt.Errorf("tasks[%d]: %q is tasks[%d] already", i, t, first)
		}
		index[t] = i
	}
	if len(r.units) == 0 {
		return errors.New("units: the list is empty; a specification has at least one unit")
	}
	numbers := map[int]int{} // number -> index of its unit
	for i, u := range r.units {
		at := fmt.Sprintf("units[%d]", i)
		if first, dup := numbers[u.number]; dup {
			return fmt.Errorf("%s.number: %d is the number of units[%d] already", at, u.number, first)
		}
		if !oneLine(u.title) {
			return fmt.Errorf("%s.title: must be one line, without control characters other than a tab", at)
		}
		if u.heading == "" || !oneLine(u.heading) {
			return fmt.Errorf("%s.heading: must be one heading line of the tasks file", at)
		}
		switch {
		case u.tasksFile == "" && len(r.tasks) > 1:
			return fmt.Errorf("%s.tasks_file: the field is missing: with more than one tasks file a unit says which it is in", at)
		case u.tasksFile != "":
			if _, ok := index[u.tasksFile]; !ok {
				return fmt.Errorf("%s.tasks_file: %q is not one of tasks", at, u.tasksFile)
			}
		}
		named := map[int]bool{}
		for j, d := range u.dependsOn {
			dat := fmt.Sprintf("%s.depends_on[%d]", at, j)
			_, ok := numbers[d]
			switch {
			case named[d]:
				return fmt.Errorf("%s: %d is named twice", dat, d)
			case d == u.number:
				return fmt.Errorf("%s: a unit cannot depend on itself", dat)
			case !ok:
				return fmt.Errorf("%s: %d is not the number of a unit listed before this one", dat, d)
			}
			named[d] = true
		}
		numbers[u.number] = i
	}
	for i, f := range r.files {
		at := fmt.Sprintf("files[%d]", i)
		if err := checkPath(f.path); err != nil {
			return fmt.Errorf("%s.path: %q: %v", at, f.path, err)
		}
		if f.note == "" || strings.TrimSpace(f.note) != f.note || strings.IndexFunc(f.note, unicode.IsControl) >= 0 {
			return fmt.Errorf("%s.note: must be one non-empty line without control characters or spaces around it; it is copied into every prompt", at)
		}
		if f.root != RootSpecification && f.root != RootProject {
			return fmt.Errorf("%s.root: %q must be %s or %s", at, f.root, RootSpecification, RootProject)
		}
	}
	return nil
}

// read checks the units of r against the tasks files, which are those of
// r.tasks in order, and reads each unit's tasks from its file:
// each heading is a heading that occurs once in its file outside fenced
// code; no two units name one heading of one file; units are grouped by
// file in the order of tasks, and within a file share a level and follow
// the file's order; no checkbox stands outside every unit. The units are
// returned in the reply's order, with the reply's dependencies.
func (r *reply) read(tasks []TasksFile) ([]Unit, error) {
	type found struct {
		number, line int
		title        string
	}
	perFile := make([]map[string]found, len(tasks)) // heading -> its unit
	levels := make([]int, len(tasks))
	last := make([]int, len(tasks)) // line of the last unit's heading
	lastFile := 0
	headings := make([]map[string][]int, len(tasks))
	for i, t := range tasks {
		perFile[i] = map[string]found{}
		headings[i] = headingLines(t.Data)
	}
	fileIndex := map[string]int{}
	for i, t := range r.tasks {
		fileIndex[t] = i
	}
	for i, u := range r.units {
		at := fmt.Sprintf("units[%d]", i)
		fi := fileIndex[u.tasksFile] // 0 when absent: there is one file
		path := tasks[fi].Path
		heading := NormalLine(u.heading)
		level := headingLevel(heading)
		if level == 0 {
			return nil, fmt.Errorf("%s.heading: %q is not a Markdown heading of level 1 to 6", at, u.heading)
		}
		lines := headings[fi][heading]
		switch len(lines) {
		case 0:
			return nil, fmt.Errorf("%s: %s has no heading line %q (outside fenced code)", at, path, heading)
		case 1:
		default:
			return nil, fmt.Errorf("%s: the heading %q is on lines %d and %d of %s: the check finds a unit by its heading line, so it must occur once", at, heading, lines[0], lines[1], path)
		}
		if other, dup := perFile[fi][heading]; dup {
			return nil, fmt.Errorf("%s: unit %d has the heading %q of %s, which is unit %d's already", at, u.number, heading, path, other.number)
		}
		if fi < lastFile {
			return nil, fmt.Errorf("%s: unit %d is in %s and comes after a unit of %s: list the units of each tasks file together, in the order of tasks", at, u.number, path, tasks[lastFile].Path)
		}
		lastFile = fi
		switch {
		case levels[fi] == 0:
			levels[fi] = level
		case levels[fi] != level:
			return nil, fmt.Errorf("%s: the heading %q is of level %d, and the units before it in %s are of level %d: the units of a tasks file have one level, so that none holds another", at, heading, level, path, levels[fi])
		}
		if lines[0] <= last[fi] {
			return nil, fmt.Errorf("%s: unit %d's heading is on line %d of %s, above the heading of the unit listed before it (line %d): list the units of a file in its order", at, u.number, lines[0], path, last[fi])
		}
		last[fi] = lines[0]
		perFile[fi][heading] = found{u.number, lines[0], u.title}
	}

	byNumber := map[int]Unit{}
	for fi, t := range tasks {
		units := perFile[fi]
		level, example := levels[fi], ""
		if level == 0 {
			level = 2 // a file without units: any checkbox in it is outside one
		}
		for heading := range units {
			if example == "" || units[heading].line < units[example].line {
				example = heading
			}
		}
		if example == "" {
			example = NormalLine(r.units[0].heading)
		}
		got, err := parseUnits(t, TaskList{
			Noun:      r.noun,
			Example:   example,
			Level:     level,
			NoDepends: true,
			Unit: func(line string) (int, string, bool, error) {
				f, ok := units[line]
				if !ok {
					return 0, "", false, nil
				}
				return f.number, f.title, true, nil
			},
		})
		if err != nil {
			return nil, err
		}
		for _, u := range got {
			byNumber[u.Number] = u
		}
	}
	out := make([]Unit, len(r.units))
	for i, ru := range r.units {
		u := byNumber[ru.number]
		u.DependsOn = ru.dependsOn
		out[i] = u
	}
	return out, nil
}
