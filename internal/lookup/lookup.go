// Package lookup finds definition files by name at ordered levels: a
// project's directory, the user's, and the definitions built into the
// binary. The first level that has an entry for a name defines it; lower
// definitions are shadowed, never merged. Runners and specification
// providers are both resolved this way.
//
// Being able to list a directory and being able to look a name up in it are
// two permissions, and each exists without the other. Resolve therefore
// never lists, and List has no resolution of its own: it discovers names
// where it can and asks Resolve about each.
package lookup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// Ext is the suffix of a definition file: the entry "<name>.yaml" of a
// level is the definition of name there, whatever kind of file it is.
const Ext = ".yaml"

// Level is one place definitions are looked up in.
type Level struct {
	Kind string // what a listing calls the level: "project", "user", "builtin"
	Dir  string // where the level is, for messages
	FS   fs.FS
	// Builtin makes a location read "builtin:<name>" instead of a path.
	Builtin bool
	// ReadDir lists the level, if FS cannot do it as well: listing "." of an
	// os.DirFS needs the permission to search the directory too, and a
	// directory may be listed without it. Nil means fs.ReadDir(FS, ".").
	ReadDir func() ([]fs.DirEntry, error)
	// Open opens an entry for reading, if FS should not: nil means FS.Open.
	Open func(name string) (fs.File, error)
}

// Dir is the level kept in the directory dir of the file system.
func Dir(kind, dir string) Level {
	return Level{
		Kind: kind, Dir: dir, FS: os.DirFS(dir),
		ReadDir: func() ([]fs.DirEntry, error) { return os.ReadDir(dir) },
		// Without blocking: should the entry become a named pipe after its
		// kind was checked, opening it must not wait for a writer.
		Open: func(name string) (fs.File, error) {
			f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				var pe *fs.PathError
				if errors.As(err, &pe) {
					pe.Path = name
				}
				return nil, err
			}
			return f, nil
		},
	}
}

func (l Level) entries() ([]fs.DirEntry, error) {
	if l.ReadDir != nil {
		return l.ReadDir()
	}
	return fs.ReadDir(l.FS, ".")
}

// dir is the level's directory for a definition's relative paths: "" for
// the built-ins.
func (l Level) dir() string {
	if l.Builtin {
		return ""
	}
	return l.Dir
}

func (l Level) location(name string) string {
	if l.Builtin {
		return "builtin:" + name
	}
	return filepath.Join(l.Dir, name+Ext)
}

// Registry resolves names of one kind of definition over its levels, in
// their order.
type Registry[T any] struct {
	// What names the kind in messages: "runner", "provider".
	What string
	// Valid reports whether a string can be a name at all. One that cannot
	// is refused before any file is looked at.
	Valid func(name string) bool
	// Decode reads a definition and returns it with the name it declares.
	Decode func(r io.Reader) (v T, declared string, err error)
	Levels []Level
}

// Resolved is a definition found by name.
type Resolved[T any] struct {
	Value  T
	Source string // the Kind of the level that defines the name
	// Location is the file's path, or "builtin:<name>".
	Location string
	// Dir is the directory in which the file was found, as the level
	// names it, not the directory of a link's target; "" for a built-in.
	// A definition's own relative paths are relative to it.
	Dir string
}

// Resolve finds the definition called name. At each level the one entry
// "<name>.yaml" is looked up; the directory is not listed. An entry that
// does not exist passes on to the next level. Any other failure of the
// lookup is an error and stops there: the level may define the name. An
// entry that exists is the definition: it is opened, symbolic links
// followed, and must be a regular file that decodes and declares its file
// name. One that does not load is an error and never falls through.
func (r *Registry[T]) Resolve(name string) (Resolved[T], error) {
	res, _, err := r.resolve(name)
	return res, err
}

// resolve is Resolve, and also returns the index of the level where the
// search ended, with a definition or an error; -1 when it ended at none.
func (r *Registry[T]) resolve(name string) (Resolved[T], int, error) {
	if !r.Valid(name) {
		return Resolved[T]{}, -1, fmt.Errorf("invalid %s name %q", r.What, name)
	}
	var searched []string
	for i, l := range r.Levels {
		file := name + Ext
		if _, err := fs.Lstat(l.FS, file); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return Resolved[T]{}, i, fmt.Errorf("%s: %w", l.location(name), err)
			}
			searched = append(searched, l.Dir)
			continue
		}
		loc := l.location(name)
		v, err := r.load(l, file, name)
		if err != nil {
			return Resolved[T]{}, i, fmt.Errorf("%s: %w", loc, err)
		}
		return Resolved[T]{Value: v, Source: l.Kind, Location: loc, Dir: l.dir()}, i, nil
	}
	return Resolved[T]{}, -1, fmt.Errorf("unknown %s %q (searched: %s)", r.What, name, strings.Join(searched, ", "))
}

func (r *Registry[T]) load(l Level, file, name string) (T, error) {
	var zero T
	// The kind of file is checked before it is opened: opening a named
	// pipe would wait for a writer. Links are followed.
	st, err := fs.Stat(l.FS, file)
	if err != nil {
		return zero, err
	}
	if !st.Mode().IsRegular() {
		return zero, errors.New("not a regular file")
	}
	open := l.Open
	if open == nil {
		open = l.FS.Open
	}
	f, err := open(file)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	// Again on what was opened: the entry may have been replaced meanwhile.
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return zero, errors.New("not a regular file")
	}
	v, declared, err := r.Decode(f)
	if err != nil {
		return zero, err
	}
	if declared != name {
		return zero, fmt.Errorf("declares name %q, but the file is named %q", declared, file)
	}
	return v, nil
}

// Listing is one name as Resolve sees it.
type Listing[T any] struct {
	Name string
	// Source and Location say where the search for the name ended: at its
	// definition, or where it failed.
	Source   string
	Location string
	Dir      string // as Resolved.Dir
	Value    T      // the zero value if Err is set
	Err      error  // the error Resolve gives for the name
	// Shadows lists lower definitions of the same name that could be
	// found, by location.
	Shadows []string
}

// LevelError is a level that exists and could not be listed. Names defined
// only there are missing from the listing.
type LevelError struct {
	Source string
	Dir    string
	Err    error
}

// List discovers the names of every level that can be listed and returns,
// sorted by name, what Resolve gives for each. A level that does not exist
// holds no names; one that exists and cannot be listed is returned among
// the level errors.
func (r *Registry[T]) List() ([]Listing[T], []LevelError) {
	found := map[string]int{} // name -> the first level it was seen at
	var names []string
	var failed []LevelError
	for i, l := range r.Levels {
		entries, err := l.entries()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				failed = append(failed, LevelError{Source: l.Kind, Dir: l.Dir, Err: err})
			}
			continue
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), Ext)
			if !ok || name == "" {
				continue
			}
			if _, seen := found[name]; !seen {
				found[name] = i
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	out := make([]Listing[T], 0, len(names))
	for _, name := range names {
		res, at, err := r.resolve(name)
		if at < 0 {
			// Not a name, or gone since it was listed: shown where it was seen.
			at = found[name]
		}
		l := r.Levels[at]
		entry := Listing[T]{Name: name, Source: l.Kind, Location: l.location(name), Dir: l.dir(), Value: res.Value, Err: err}
		entry.Shadows, _ = r.below(name, at)
		out = append(out, entry)
	}
	return out, failed
}

// Shadows returns the definitions of name below the level called source
// that could be found, by location, and the levels below it that could not
// be inspected, by directory. It is a diagnostic: nothing it fails to see
// changes what Resolve returned.
func (r *Registry[T]) Shadows(name, source string) (found, notInspected []string) {
	for i, l := range r.Levels {
		if l.Kind == source {
			return r.below(name, i)
		}
	}
	return nil, nil
}

func (r *Registry[T]) below(name string, at int) (found, notInspected []string) {
	for _, l := range r.Levels[at+1:] {
		if _, err := fs.Lstat(l.FS, name+Ext); err == nil {
			found = append(found, l.location(name))
		} else if !errors.Is(err, fs.ErrNotExist) {
			notInspected = append(notInspected, l.Dir)
		}
	}
	return found, notInspected
}

// UserDir is the user's directory of definitions of a kind:
// $XDG_CONFIG_HOME/gogol/<sub>, or ~/.config/gogol/<sub> when that variable
// is unset. home reports the home directory. It returns "" if neither can
// be determined.
func UserDir(xdg string, home func() (string, error), sub string) string {
	base := xdg
	if base == "" {
		h, err := home()
		if err != nil {
			return ""
		}
		base = filepath.Join(h, ".config")
	}
	return filepath.Join(base, "gogol", sub)
}
