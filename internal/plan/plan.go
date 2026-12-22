// Package plan turns a specification into a workflow file and its prompt
// files. A provider file (ProviderFile) says how a format is read into a Spec;
// Generate writes the workflow text from a Spec and a Profile. The tracked
// tasks are Markdown checkboxes under headings of one or more files; what the
// headings look like and which other files there are is the provider's.
// The package knows nothing about runs or storage.
package plan

import (
	"fmt"
	"strings"
)

// Source is a file of the specification that a prompt names. Path is
// slash-separated and relative to the directory the plan is made in; Note
// says what the file is for.
type Source struct {
	Path string
	Note string
}

// Item is one tracked task of a unit: its text as the specification has it
// and whether it is already done.
type Item struct {
	Text string
	Done bool
}

// Unit is a group of tasks that becomes one generated task.
type Unit struct {
	Number int
	Title  string
	// Heading is the unit's heading line in the tasks file, as NormalLine
	// gives it. The generated check finds the unit by it.
	Heading string
	// File is the tasks file the unit is in, as Spec.Tasks names it.
	File string
	// Level is the heading level of the unit, 1 to 6; 0 means 2.
	Level int
	// Shape is what the unit is. For ShapeItem, Heading is the text of
	// its line after the box and its own box is its first item; for
	// ShapeSection, Heading is the heading of the section that holds its
	// tasks.
	Shape Shape
	Items []Item
	// DependsOn is what the specification declares the unit to build on,
	// as numbers of units that come before it, in the order written. The
	// three cases are different and must be kept apart:
	//   - nil: nothing is declared;
	//   - empty and not nil: the unit is declared to build on nothing;
	//   - otherwise: the units named.
	DependsOn []int
}

// level is the heading level of the unit.
func (u Unit) level() int {
	if u.Level == 0 {
		return 2
	}
	return u.Level
}

// HasOpen reports whether an item of the unit is not done: whether the
// unit gets a task.
func (u Unit) HasOpen() bool {
	for _, it := range u.Items {
		if !it.Done {
			return true
		}
	}
	return false
}

// Open returns the items that are not done.
func (u Unit) Open() []Item { return u.filter(false) }

// Finished returns the items that are done.
func (u Unit) Finished() []Item { return u.filter(true) }

func (u Unit) filter(done bool) []Item {
	var out []Item
	for _, it := range u.Items {
		if it.Done == done {
			out = append(out, it)
		}
	}
	return out
}

// Spec is what a provider read.
type Spec struct {
	Provider string // the provider's name, e.g. "openspec"
	// ProviderSum is the SHA-256 of the provider file the specification was
	// read with, or "" for a provider built into the binary. A plan's
	// header carries it.
	ProviderSum string
	// ReplySum is the SHA-256 of the reply of a provider program the
	// specification was read with, or "" for a provider file that
	// describes its format.
	ReplySum string
	Name     string // the specification's name; becomes the workflow's name
	Dir      string // the specification's directory, relative, slash-separated
	// UnitNoun is what the format calls a unit in a prompt: "group", "phase".
	UnitNoun string
	// Tasks are the files that hold the tracked tasks, in the provider's
	// order, with their bytes as read; there is at least one.
	Tasks []TasksFile
	// Sources are the files a prompt names, in the order it names them. The
	// tasks file is among them.
	Sources []Source
	Units   []Unit
}

// TasksPaths are the paths of the tasks files.
func (s *Spec) TasksPaths() []string {
	out := make([]string, len(s.Tasks))
	for i, t := range s.Tasks {
		out[i] = t.Path
	}
	return out
}

// tasksSum is the SHA-256 a plan's header gives for the tasks: of the file
// when there is one, and otherwise of the lines "<sha256>  <path>" of the
// files in order, as sha256sum prints them.
func (s *Spec) tasksSum() string {
	if len(s.Tasks) == 1 {
		return sum(s.Tasks[0].Data)
	}
	var b strings.Builder
	for _, t := range s.Tasks {
		fmt.Fprintf(&b, "%s  %s\n", sum(t.Data), t.Path)
	}
	return sum([]byte(b.String()))
}
