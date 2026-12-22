package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Versions of the provider file format. A v1 file means what it meant
// before v2 existed; v2 adds unit headings of any level, units without a
// number and several tasks files; v3 adds a provider that is a
// program, and a v3 file without one means what it means as v2.
const (
	ProviderV1 = "v1"
	ProviderV2 = "v2"
	ProviderV3 = "v3"
)

// What a provider program may be given.
const (
	// ProgramProtocol is the version of the request and reply this gogol
	// speaks with a provider program.
	ProgramProtocol = 1
	// DefaultProgramTimeout is how long a program may run when its
	// provider file sets no timeout; Min and Max bound one that does.
	DefaultProgramTimeout = 60 * time.Second
	MinProgramTimeout     = time.Second
	MaxProgramTimeout     = 10 * time.Minute
)

// Program is a provider program as its provider file names it.
type Program struct {
	// Command is the program and its arguments, as written: Command[0] is
	// found by ProgramPath, the others are passed as they are.
	Command  []string
	Protocol int
	Timeout  time.Duration
}

// Roots of an entry's paths.
const (
	RootSpecification = "specification" // the specification directory (the default)
	RootProject       = "project"       // the directory the plan is made in
)

// ProviderFile describes a specification format as data: where its tasks
// are, how a unit's heading is written, and which other files a prompt
// names. It is read, never run, unless it names a Program.
type ProviderFile struct {
	Version string // ProviderV1, ProviderV2 or ProviderV3
	Name    string
	// Program, in a v3 file, is the program that reads a specification in
	// place of the keys below, which are then empty.
	Program *Program
	// Tasks are the tasks files, slash-separated and relative to the
	// specification directory: one in a v1 file, one or more in v2.
	Tasks []string
	// TasksGlob, in a v2 file in place of Tasks, is a pattern of
	// path.Match relative to the specification directory: every regular
	// file it matches is a tasks file, in natural order.
	TasksGlob string
	// Noun is what the format calls a unit: "group", "phase".
	Noun string
	// Heading is the template of a unit's heading line, e.g.
	// "## Phase {number}: {title}". Exactly one of Heading, Item and
	// Section is set; the last two only in a v2 file.
	Heading string
	// Item is the template of the text of a top-level checkbox that is a
	// unit, e.g. "{number}. {title}".
	Item string
	// Section is the heading line under which a tasks file holds its
	// tasks, when every tasks file is one unit, e.g. "## Tasks / Subtasks".
	Section string
	// LeadingZeros says that a unit number written with leading zeros is
	// read by its value instead of being refused.
	LeadingZeros bool
	Files        []FileEntry
	// Data is the file as read.
	Data []byte

	list TaskList
}

// FileEntry says which files a prompt names, with one note for all of
// them. Exactly one of Path, Under and FirstOf is set.
type FileEntry struct {
	Path    string   // one file
	Under   string   // every regular file below this directory
	Named   string   // with Under: only files with this base name
	FirstOf []string // the first of these that is a regular file
	Root    string   // RootSpecification or RootProject
	Note    string
	// Required refuses a specification without the file; NonEmpty also one
	// whose file is blank. Both go with Path only.
	Required bool
	NonEmpty bool
	Line     int
}

var (
	providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	unitNounRE     = regexp.MustCompile(`^[a-z]+$`)
)

// TasksDescription says where the tasks are, for a listing: the path,
// the paths joined by commas, or the pattern.
func (p *ProviderFile) TasksDescription() string {
	if p.Program != nil {
		return "program: " + p.Program.CommandText()
	}
	if p.TasksGlob != "" {
		return p.TasksGlob
	}
	return strings.Join(p.Tasks, ",")
}

// UnitDescription says what a unit is, for a listing: the heading
// template, "item: " and the item template, or "section: " and the
// heading of the section.
func (p *ProviderFile) UnitDescription() string {
	switch {
	case p.Program != nil:
		return fmt.Sprintf("protocol %d, plan needs --allow-provider-exec", p.Program.Protocol)
	case p.Item != "":
		return "item: " + p.Item
	case p.Section != "":
		return "section: " + p.Section
	}
	return p.Heading
}

// CommandText is the program's command for a message, each element as
// Printable gives it. It is shown before the user has agreed to run the
// program, so nothing in it reaches a terminal as a control sequence.
func (p *Program) CommandText() string {
	parts := make([]string, len(p.Command))
	for i, a := range p.Command {
		parts[i] = Printable(a)
	}
	return strings.Join(parts, " ")
}

// Printable is s for a message: as it is when every character is printable
// and none is a space, quote or backslash, and otherwise quoted by
// strconv.Quote, which escapes every character that is not printable.
func Printable(s string) string {
	if s == "" || strings.ContainsFunc(s, func(r rune) bool {
		return !unicode.IsPrint(r) || unicode.IsSpace(r) || r == '"' || r == '\'' || r == '\\'
	}) {
		return strconv.Quote(s)
	}
	return s
}

// ValidProviderName reports whether name can be the name of a provider.
func ValidProviderName(name string) bool { return providerNameRE.MatchString(name) }

// tasksPattern holds the characters a tasks path must not have: the path is
// written into a task's writes, where they would make it a pattern.
const tasksPattern = `*?[]\`

// DecodeProvider reads and validates a provider file. Errors name the line
// where there is one.
func DecodeProvider(r io.Reader) (*ProviderFile, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	root, err := providerRoot(data)
	if err != nil {
		return nil, err
	}
	top, err := fields(root, "the provider file", "version", "name", "tasks", "unit", "files", "program")
	if err != nil {
		return nil, err
	}
	p := &ProviderFile{Data: data}
	if err := decodeProviderHeader(top, p); err != nil {
		return nil, err
	}
	v2 := p.Version != ProviderV1
	if top.has("program") {
		if err := decodeProgramProvider(top, p); err != nil {
			return nil, err
		}
		return p, nil
	}
	if p.Tasks, p.TasksGlob, err = decodeTasks(top, v2); err != nil {
		return nil, err
	}
	if err := decodeUnit(top, p, v2); err != nil {
		return nil, err
	}
	if p.Files, err = decodeFiles(top); err != nil {
		return nil, err
	}
	return p, nil
}

// providerRoot parses data as one YAML document without anchors, aliases
// or merge keys, and returns its top node.
func providerRoot(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the file is empty")
		}
		return nil, err
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file holds more than one YAML document")
	}
	if line := sharedNode(&doc); line > 0 {
		return nil, fmt.Errorf("line %d: YAML anchors, aliases and merge keys are not supported in a provider file; write the value out", line)
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	return root, nil
}

// decodeProviderHeader reads the keys version and name into p.
func decodeProviderHeader(top *fieldSet, p *ProviderFile) error {
	version, err := top.str("version")
	if err != nil {
		return err
	}
	if version != ProviderV1 && version != ProviderV2 && version != ProviderV3 {
		return fmt.Errorf("line %d: version: %q is not supported (this gogol reads %s, %s and %s)", top.line("version"), version, ProviderV1, ProviderV2, ProviderV3)
	}
	p.Version = version
	if p.Name, err = top.str("name"); err != nil {
		return err
	}
	if !ValidProviderName(p.Name) {
		return fmt.Errorf("line %d: name: %q is not a provider name (a lower-case letter, then lower-case letters, digits and hyphens)", top.line("name"), p.Name)
	}
	return nil
}

// decodeProgramProvider reads a provider file that names a program: a v3
// file with program and none of tasks, unit and files.
func decodeProgramProvider(top *fieldSet, p *ProviderFile) error {
	if p.Version != ProviderV3 {
		return fmt.Errorf("line %d: program needs version: %s", top.line("program"), ProviderV3)
	}
	for _, k := range []string{"tasks", "unit", "files"} {
		if top.has(k) {
			return fmt.Errorf("line %d: %s: a provider file with program has no tasks, unit or files: the program reads the specification", top.line(k), k)
		}
	}
	var err error
	p.Program, err = decodeProgram(top.m["program"])
	return err
}

// decodeUnit reads the key unit into p: the noun, the one shape with its
// template, leading_zeros, and the task list compiled from them.
func decodeUnit(top *fieldSet, p *ProviderFile, v2 bool) error {
	unitNode, err := top.node("unit")
	if err != nil {
		return err
	}
	unit, err := fields(unitNode, "unit", "noun", "heading", "item", "section", "leading_zeros")
	if err != nil {
		return err
	}
	if p.Noun, err = unit.str("noun"); err != nil {
		return err
	}
	if !unitNounRE.MatchString(p.Noun) {
		return fmt.Errorf("line %d: unit.noun: %q must be one word of lower-case letters a to z, such as group or phase", unit.line("noun"), p.Noun)
	}
	shape, err := unitShape(unit, v2)
	if err != nil {
		return err
	}
	tmpl, err := unit.str(shape)
	if err != nil {
		return err
	}
	switch shape {
	case "heading":
		p.Heading = tmpl
	case "item":
		p.Item = tmpl
	default:
		p.Section = tmpl
	}
	if p.LeadingZeros, err = decodeLeadingZeros(unit, shape, tmpl); err != nil {
		return err
	}
	switch shape {
	case "heading":
		p.list, err = compileHeading(tmpl, p.Noun, p.LeadingZeros, v2)
	case "item":
		p.list, err = compileItem(tmpl, p.Noun, p.LeadingZeros)
	default:
		p.list, err = compileSection(tmpl, p.Noun)
	}
	if err != nil {
		return fmt.Errorf("line %d: unit.%s: %q: %v", unit.line(shape), shape, tmpl, err)
	}
	return nil
}

// unitShape is the one key of heading, item and section that unit has; a
// v1 file has only heading.
func unitShape(unit *fieldSet, v2 bool) (string, error) {
	shape, shapes := "", 0
	for _, k := range []string{"heading", "item", "section"} {
		if unit.has(k) {
			shape, shapes = k, shapes+1
		}
	}
	if shapes == 0 && !v2 {
		if _, err := unit.node("heading"); err != nil {
			return "", err
		}
	}
	if shapes != 1 {
		return "", fmt.Errorf("line %d: unit must have exactly one of heading, item and section", unit.at)
	}
	if shape != "heading" && !v2 {
		return "", fmt.Errorf("line %d: unit.%s needs version: %s", unit.line(shape), shape, ProviderV2)
	}
	return shape, nil
}

// decodeLeadingZeros reads unit.leading_zeros, refuse (the default) or
// accept, which goes only with a template that holds {number}.
func decodeLeadingZeros(unit *fieldSet, shape, tmpl string) (bool, error) {
	if !unit.has("leading_zeros") {
		return false, nil
	}
	if !strings.Contains(tmpl, numberMark) {
		return false, fmt.Errorf("line %d: unit.leading_zeros: goes only with a %s that holds {number}", unit.line("leading_zeros"), shape)
	}
	v, err := unit.str("leading_zeros")
	if err != nil {
		return false, err
	}
	switch v {
	case "refuse":
		return false, nil
	case "accept":
		return true, nil
	default:
		return false, fmt.Errorf("line %d: unit.leading_zeros: %q must be refuse or accept", unit.line("leading_zeros"), v)
	}
}

// decodeFiles reads the optional key files, a list of entries.
func decodeFiles(top *fieldSet) ([]FileEntry, error) {
	if !top.has("files") {
		return nil, nil
	}
	list := top.m["files"]
	if list.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: files: must be a list of entries", list.Line)
	}
	var entries []FileEntry
	for i, n := range list.Content {
		e, err := decodeEntry(n, i+1)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// decodeProgram reads the key program of a v3 file: command, a non-empty
// list of strings none of which is empty or holds a NUL byte; protocol,
// which must be ProgramProtocol; and an optional timeout between
// MinProgramTimeout and MaxProgramTimeout.
func decodeProgram(n *yaml.Node) (*Program, error) {
	f, err := fields(n, "program", "command", "protocol", "timeout")
	if err != nil {
		return nil, err
	}
	prog := &Program{Timeout: DefaultProgramTimeout}
	cmd, err := f.node("command")
	if err != nil {
		return nil, err
	}
	if cmd.Kind != yaml.SequenceNode || len(cmd.Content) == 0 {
		return nil, fmt.Errorf("line %d: program.command: must be a non-empty list: the program, then its arguments", f.line("command"))
	}
	for i, item := range cmd.Content {
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return nil, fmt.Errorf("line %d: program.command: item %d must be a string; write it in quotes if it looks like a number", item.Line, i+1)
		}
		if item.Value == "" || strings.ContainsRune(item.Value, 0) {
			return nil, fmt.Errorf("line %d: program.command: item %d must not be empty or hold a NUL byte", item.Line, i+1)
		}
		prog.Command = append(prog.Command, item.Value)
	}
	proto, err := f.node("protocol")
	if err != nil {
		return nil, err
	}
	v, convErr := strconv.Atoi(proto.Value)
	if proto.Kind != yaml.ScalarNode || proto.Tag != "!!int" || convErr != nil || v != ProgramProtocol {
		return nil, fmt.Errorf("line %d: program.protocol: %q is not supported (this gogol speaks protocol %d)", f.line("protocol"), proto.Value, ProgramProtocol)
	}
	prog.Protocol = v
	if f.has("timeout") {
		text, err := f.str("timeout")
		if err != nil {
			return nil, err
		}
		d, err := time.ParseDuration(text)
		if err != nil || d < MinProgramTimeout || d > MaxProgramTimeout {
			return nil, fmt.Errorf("line %d: program.timeout: %q must be a duration from %s to %s, such as 30s or 2m", f.line("timeout"), text, MinProgramTimeout, MaxProgramTimeout)
		}
		prog.Timeout = d
	}
	return prog, nil
}

// decodeTasks reads the key tasks: one path, or in a v2 file a non-empty
// list of distinct paths or a mapping {glob: PATTERN}. Every path is a
// path a provider file may hold and has no pattern character; a pattern
// is relative and valid.
func decodeTasks(top *fieldSet, v2 bool) ([]string, string, error) {
	n, err := top.node("tasks")
	if err != nil {
		return nil, "", err
	}
	line := top.line("tasks")
	var paths []string
	switch n.Kind {
	case yaml.MappingNode:
		if !v2 {
			return nil, "", fmt.Errorf("line %d: tasks: a pattern of tasks files needs version: %s", line, ProviderV2)
		}
		f, err := fields(n, "tasks", "glob")
		if err != nil {
			return nil, "", err
		}
		glob, err := f.str("glob")
		if err != nil {
			return nil, "", err
		}
		if err := checkPath(glob); err != nil {
			return nil, "", fmt.Errorf("line %d: tasks.glob: %q: %v", f.line("glob"), glob, err)
		}
		if _, err := path.Match(glob, ""); err != nil || strings.Contains(glob, `\`) {
			return nil, "", fmt.Errorf("line %d: tasks.glob: %q is not a valid pattern (*, ? and [...] within one element of the path, no backslash)", f.line("glob"), glob)
		}
		if strings.Contains(glob, "**") {
			// path.Match reads ** as *, within one element: a pattern
			// written to reach any depth would leave deeper files out.
			return nil, "", fmt.Errorf("line %d: tasks.glob: %q: ** is not supported; a pattern matches within one element of the path, so name each level (*/*.md)", f.line("glob"), glob)
		}
		return nil, glob, nil
	case yaml.SequenceNode:
		if !v2 {
			return nil, "", fmt.Errorf("line %d: tasks: a list of tasks files needs version: %s", line, ProviderV2)
		}
		if len(n.Content) == 0 {
			return nil, "", fmt.Errorf("line %d: tasks: the list is empty; name at least one tasks file", line)
		}
		for _, item := range n.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return nil, "", fmt.Errorf("line %d: tasks: every item must be a path", item.Line)
			}
			paths = append(paths, item.Value)
		}
	default:
		one, err := top.str("tasks")
		if err != nil {
			return nil, "", err
		}
		paths = []string{one}
	}
	seen := map[string]bool{}
	for _, t := range paths {
		if err := checkPath(t); err != nil {
			return nil, "", fmt.Errorf("line %d: tasks: %q: %v", line, t, err)
		}
		if strings.ContainsAny(t, tasksPattern) {
			return nil, "", fmt.Errorf("line %d: tasks: %q: the tasks path must not hold the pattern characters * ? [ ] or a backslash: it is written into the write boundary of every task, where they would make it mean other files", line, t)
		}
		if seen[t] {
			return nil, "", fmt.Errorf("line %d: tasks: %q is listed twice", line, t)
		}
		seen[t] = true
	}
	return paths, "", nil
}

func decodeEntry(n *yaml.Node, num int) (FileEntry, error) {
	what := fmt.Sprintf("files entry %d", num)
	f, err := fields(n, what, "path", "under", "named", "first_of", "root", "note", "required", "non_empty")
	if err != nil {
		return FileEntry{}, err
	}
	e := FileEntry{Line: n.Line, Root: RootSpecification}
	bad := func(key, format string, a ...any) (FileEntry, error) {
		line := n.Line
		if f.has(key) {
			line = f.line(key)
		}
		return FileEntry{}, fmt.Errorf("line %d: %s: %s: %s", line, what, key, fmt.Sprintf(format, a...))
	}
	kinds := 0
	for _, k := range []string{"path", "under", "first_of"} {
		if f.has(k) {
			kinds++
		}
	}
	if kinds != 1 {
		return FileEntry{}, fmt.Errorf("line %d: %s: must have exactly one of path, under and first_of", n.Line, what)
	}
	switch {
	case f.has("path"):
		if e.Path, err = f.str("path"); err != nil {
			return FileEntry{}, err
		}
		if err := checkPath(e.Path); err != nil {
			return bad("path", "%q: %v", e.Path, err)
		}
	case f.has("under"):
		if e.Under, err = f.str("under"); err != nil {
			return FileEntry{}, err
		}
		if err := checkPath(e.Under); err != nil {
			return bad("under", "%q: %v", e.Under, err)
		}
	default:
		list := f.m["first_of"]
		if list.Kind != yaml.SequenceNode || len(list.Content) == 0 {
			return bad("first_of", "must be a list of at least one path")
		}
		for _, item := range list.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
				return bad("first_of", "every item must be a path")
			}
			if err := checkPath(item.Value); err != nil {
				return bad("first_of", "%q: %v", item.Value, err)
			}
			e.FirstOf = append(e.FirstOf, item.Value)
		}
	}
	if f.has("named") {
		if e.Under == "" {
			return bad("named", "goes with under only")
		}
		if e.Named, err = f.str("named"); err != nil {
			return FileEntry{}, err
		}
		if e.Named == "" || e.Named == "." || e.Named == ".." || strings.ContainsAny(e.Named, "/\x00") {
			return bad("named", "%q must be one file name, without a slash", e.Named)
		}
	}
	if f.has("root") {
		if e.Root, err = f.str("root"); err != nil {
			return FileEntry{}, err
		}
		if e.Root != RootSpecification && e.Root != RootProject {
			return bad("root", "%q must be %s or %s", e.Root, RootSpecification, RootProject)
		}
	}
	if e.Note, err = f.str("note"); err != nil {
		return FileEntry{}, err
	}
	if e.Note == "" || strings.TrimSpace(e.Note) != e.Note || strings.IndexFunc(e.Note, unicode.IsControl) >= 0 {
		return bad("note", "must be one non-empty line without control characters or spaces around it; it is copied into every prompt")
	}
	if e.Required, err = f.boolean("required"); err != nil {
		return FileEntry{}, err
	}
	if e.NonEmpty, err = f.boolean("non_empty"); err != nil {
		return FileEntry{}, err
	}
	if e.Required && e.Path == "" {
		return bad("required", "goes with path only")
	}
	if e.NonEmpty && !e.Required {
		return bad("non_empty", "needs required: true")
	}
	return e, nil
}

// checkPath reports why p is not a path a provider file may hold: a
// slash-separated relative path without an empty, "." or ".." element.
func checkPath(p string) error {
	if p == "" {
		return errors.New("the path is empty")
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return errors.New("the path holds a control character")
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("the path must be relative")
	}
	for _, el := range strings.Split(p, "/") {
		switch el {
		case "":
			return errors.New(`the path has an empty element (a trailing or doubled "/")`)
		case ".", "..":
			return fmt.Errorf("the path must not have a %q element", el)
		}
	}
	return nil
}

// fieldSet is a YAML mapping read with a fixed set of keys.
type fieldSet struct {
	what string
	at   int // line of the mapping
	m    map[string]*yaml.Node
	keys map[string]*yaml.Node
}

// fields reads n as a mapping whose keys are among allowed. An unknown or
// repeated key is an error.
func fields(n *yaml.Node, what string, allowed ...string) (*fieldSet, error) {
	if n == nil || n.Kind != yaml.MappingNode {
		line := 1
		if n != nil && n.Line > 0 {
			line = n.Line
		}
		return nil, fmt.Errorf("line %d: %s must be a mapping of keys to values", line, what)
	}
	f := &fieldSet{what: what, at: n.Line, m: map[string]*yaml.Node{}, keys: map[string]*yaml.Node{}}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		known := false
		for _, a := range allowed {
			known = known || a == k.Value
		}
		if !known {
			return nil, fmt.Errorf("line %d: unknown key %q in %s (known: %s)", k.Line, k.Value, what, strings.Join(allowed, ", "))
		}
		if _, dup := f.m[k.Value]; dup {
			return nil, fmt.Errorf("line %d: key %q is given twice in %s", k.Line, k.Value, what)
		}
		f.m[k.Value], f.keys[k.Value] = v, k
	}
	return f, nil
}

func (f *fieldSet) has(key string) bool { return f.m[key] != nil }

func (f *fieldSet) line(key string) int {
	if k := f.keys[key]; k != nil {
		return k.Line
	}
	return f.at
}

func (f *fieldSet) name(key string) string {
	if f.what == "the provider file" {
		return key
	}
	return f.what + "." + key
}

// node returns the value of a required key.
func (f *fieldSet) node(key string) (*yaml.Node, error) {
	n := f.m[key]
	if n == nil {
		return nil, fmt.Errorf("line %d: %s is missing", f.at, f.name(key))
	}
	return n, nil
}

// str returns the value of a required key, which must be a string: a key
// without a value, null, a number or a list is refused.
func (f *fieldSet) str(key string) (string, error) {
	n, err := f.node(key)
	if err != nil {
		return "", err
	}
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return "", fmt.Errorf("line %d: %s must be a string and has no value or a value of another kind; write it in quotes if it looks like a number", f.line(key), f.name(key))
	}
	return n.Value, nil
}

// boolean returns the value of an optional key, false when it is absent.
func (f *fieldSet) boolean(key string) (bool, error) {
	n := f.m[key]
	if n == nil {
		return false, nil
	}
	var v bool
	if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" || n.Decode(&v) != nil {
		return false, fmt.Errorf("line %d: %s must be true or false", f.line(key), f.name(key))
	}
	return v, nil
}

// Placeholders of a unit heading template.
const (
	numberMark = "{number}"
	titleMark  = "{title}"
)

// headingList compiles a unit heading template of a v1 file into what
// ParseTaskLists takes; see compileHeading.
func headingList(tmpl, noun string, leadingZeros bool) (TaskList, error) {
	return compileHeading(tmpl, noun, leadingZeros, false)
}

// maxLevel is the deepest heading Markdown has.
const maxLevel = 6

// compileHeading compiles a unit heading template into what ParseTaskLists
// takes. The template is the heading line with two placeholders. In a v1
// file it starts with "## ", holds {number} once and may end with
// " {title}". In a v2 file it starts with one to six "#" and a
// space, which give the level of a unit, and {number} may be left out: the
// template then ends with " {title}", a heading matches it only with a
// title, and units are numbered by position. {number} matches decimal
// digits, a run of spaces one or more spaces or tabs, and everything else
// is literal. A heading's title, with the space before it, may be absent
// when the template has {number}.
func compileHeading(tmpl, noun string, leadingZeros, v2 bool) (TaskList, error) {
	needsV2 := func(what string) error {
		return fmt.Errorf("%s needs version: %s", what, ProviderV2)
	}
	if strings.IndexFunc(tmpl, unicode.IsControl) >= 0 {
		return TaskList{}, errors.New("the template must be one line, without tabs or other control characters")
	}
	level := len(tmpl) - len(strings.TrimLeft(tmpl, "#"))
	if level == 0 || level > maxLevel || !strings.HasPrefix(tmpl[level:], " ") {
		if v2 {
			return TaskList{}, errors.New(`the template must start with one to six "#" and a space: a unit is a heading`)
		}
		return TaskList{}, errors.New(`the template must start with "## ": a unit is a heading of level 2`)
	}
	if level != 2 && !v2 {
		return TaskList{}, needsV2(fmt.Sprintf("a unit heading of level %d", level))
	}
	l, err := compileTemplate(tmpl, noun, leadingZeros, v2)
	if err != nil {
		return TaskList{}, err
	}
	l.Level = level
	return l, nil
}

// compileItem compiles a unit item template of a v2 file: the text of a
// top-level checkbox after its box, such as "{number}. {title}".
// Its placeholders are those of a heading template; "{title}" alone makes
// every top-level checkbox a unit.
func compileItem(tmpl, noun string, leadingZeros bool) (TaskList, error) {
	if strings.IndexFunc(tmpl, unicode.IsControl) >= 0 {
		return TaskList{}, errors.New("the template must be one line, without tabs or other control characters")
	}
	if tmpl == "" || tmpl[0] == ' ' || strings.HasPrefix(tmpl, "#") || strings.HasPrefix(tmpl, "[") {
		return TaskList{}, errors.New("the template is the text of a top-level checkbox after its box, such as \"{number}. {title}\"")
	}
	l, err := compileTemplate(tmpl, noun, leadingZeros, true)
	if err != nil {
		return TaskList{}, err
	}
	l.Shape = ShapeItem
	l.Example = "- [ ] " + l.Example
	return l, nil
}

// compileSection compiles the heading of the section that holds the tasks
// when every tasks file is one unit: a literal heading line of level 1 to
// 6, in which a run of spaces matches one or more spaces or tabs.
func compileSection(line, noun string) (TaskList, error) {
	if strings.IndexFunc(line, unicode.IsControl) >= 0 {
		return TaskList{}, errors.New("the heading must be one line, without tabs or other control characters")
	}
	level := len(line) - len(strings.TrimLeft(line, "#"))
	if level == 0 || level > maxLevel || !strings.HasPrefix(line[level:], " ") || strings.TrimSpace(line[level:]) == "" {
		return TaskList{}, errors.New(`the heading must start with one to six "#" and a space, and have a text`)
	}
	if strings.ContainsAny(line, "{}") {
		return TaskList{}, errors.New("the heading of a section is literal: it has no {number} or {title}")
	}
	if strings.HasSuffix(line, " ") {
		return TaskList{}, errors.New("a space at the end can never match: lines are compared without trailing spaces")
	}
	compiled := regexp.MustCompile("^" + literal(line) + "$")
	return TaskList{
		Noun:       noun,
		Example:    line,
		Level:      level,
		ByPosition: true,
		Shape:      ShapeSection,
		Unit: func(l string) (int, string, bool, error) {
			return 0, "", compiled.MatchString(l), nil
		},
	}, nil
}

// literal is a regular expression for text in which a run of spaces
// matches one or more spaces or tabs and everything else is itself.
func literal(part string) string {
	var re strings.Builder
	for part != "" {
		if n := len(part) - len(strings.TrimLeft(part, " ")); n > 0 {
			re.WriteString(`[ \t]+`)
			part = part[n:]
			continue
		}
		n := strings.IndexByte(part, ' ')
		if n < 0 {
			n = len(part)
		}
		re.WriteString(regexp.QuoteMeta(part[:n]))
		part = part[n:]
	}
	return re.String()
}

// compileTemplate compiles a template with the placeholders {number} and
// {title}, as compileHeading describes them, apart from the level.
func compileTemplate(tmpl, noun string, leadingZeros, v2 bool) (TaskList, error) {
	if tmpl == titleMark {
		// An item template that is only the title.
		return TaskList{Noun: noun, Example: "Title", ByPosition: true,
			Unit: func(line string) (int, string, bool, error) {
				return 0, line, line != "", nil
			}}, nil
	}
	body, title := tmpl, false
	if strings.Contains(tmpl, titleMark) {
		rest, ok := strings.CutSuffix(tmpl, " "+titleMark)
		if !ok || strings.Contains(rest, titleMark) {
			return TaskList{}, errors.New("{title} may appear once, as the last thing, after a space")
		}
		body, title = rest, true
	}
	numbered := strings.Contains(body, numberMark)
	if !numbered && !v2 {
		return TaskList{}, errors.New("the template must hold {number} exactly once (a heading without a number needs version: " + ProviderV2 + ")")
	}
	if !numbered && !title {
		return TaskList{}, errors.New("a template without {number} must end with \" {title}\": the title tells its units apart")
	}
	before, after := body, ""
	if numbered {
		var ok bool
		before, after, ok = strings.Cut(body, numberMark)
		if !ok || strings.Contains(after, numberMark) {
			if !v2 {
				return TaskList{}, errors.New("the template must hold {number} exactly once")
			}
			return TaskList{}, errors.New("the template must hold {number} at most once")
		}
	}
	if strings.ContainsAny(before+after, "{}") {
		return TaskList{}, errors.New("a brace may appear only in {number} and {title}")
	}
	if numbered && (isDigit(lastByte(before)) || isDigit(firstByte(after))) {
		return TaskList{}, errors.New("a digit next to {number} would be read as part of the number")
	}
	if strings.HasSuffix(body, " ") {
		return TaskList{}, errors.New("a space at the end can never match: lines are compared without trailing spaces")
	}
	var re strings.Builder
	re.WriteString("^")
	parts := []string{before}
	if numbered {
		parts = append(parts, numberMark, after)
	}
	for _, part := range parts {
		if part == numberMark {
			re.WriteString(`(\d+)`)
			continue
		}
		re.WriteString(literal(part))
	}
	switch {
	case !numbered:
		// The title is required: it is all that tells the units apart.
		re.WriteString(`[ \t]+(.*\S)`)
	case title:
		re.WriteString(`(?:[ \t]+(.*))?`)
	}
	re.WriteString("$")
	compiled, err := regexp.Compile(re.String())
	if err != nil {
		return TaskList{}, err
	}
	example := strings.Replace(strings.Replace(tmpl, numberMark, "1", 1), titleMark, "Title", 1)
	return TaskList{
		Noun:       noun,
		Example:    example,
		ByPosition: !numbered,
		Unit: func(line string) (int, string, bool, error) {
			m := compiled.FindStringSubmatch(line)
			if m == nil {
				return 0, "", false, nil
			}
			if !numbered {
				return 0, strings.TrimSpace(m[1]), true, nil
			}
			num, err := strconv.Atoi(m[1])
			if err != nil {
				return 0, "", false, fmt.Errorf("%s number %q is too large", noun, m[1])
			}
			if !leadingZeros && strconv.Itoa(num) != m[1] {
				return 0, "", false, fmt.Errorf("%s number %q: write it without leading zeros (%d)", noun, m[1], num)
			}
			heading := ""
			if title {
				heading = strings.TrimSpace(m[2])
			}
			return num, heading, true, nil
		},
	}, nil
}

func lastByte(s string) byte {
	if s == "" {
		return 0
	}
	return s[len(s)-1]
}

func firstByte(s string) byte {
	if s == "" {
		return 0
	}
	return s[0]
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
