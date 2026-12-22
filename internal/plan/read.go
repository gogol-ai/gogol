package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Read reads the specification in dir, a directory inside the current one,
// as the provider file describes it.
//
// The files of the specification are opened through the current directory
// as a root, so none is read outside it: a path that leaves it through a
// symbolic link is an error for the tasks file and a required file, and
// yields nothing for any other entry. Only regular files are named; a
// symbolic link in place of a file is not.
//
// A directory on the way to a file of "path" or "first_of" may be a
// symbolic link, relative or absolute, as long as it leads to a directory
// inside the current one; the file is still named by the path the provider
// file gives. "under" goes through no link at all: not in the elements of
// its own path, and not below it.
//
// A tasks file is stricter: no element of its path below the
// specification directory may be a symbolic link. Its path goes into the
// write boundary of a task and is tested against protected_files, and both
// must mean the file itself. Several tasks files are read in order and
// their units form one list.
func (p *ProviderFile) Read(dir string) (*Spec, error) {
	rel, err := LocalDir(dir, "specification")
	if err != nil {
		return nil, err
	}
	proj, err := openProject()
	if err != nil {
		return nil, err
	}
	defer proj.root.Close()
	root, lstat := proj.root, proj.lstat

	names := p.Tasks
	if p.TasksGlob != "" {
		// A pattern without a match is no specification of this format.
		found, err := globFiles(root.FS(), rel, p.TasksGlob)
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %v", rel, p.TasksGlob, err)
		}
		if len(found) == 0 {
			return nil, fmt.Errorf("%s/%s: no file matches: the %s provider reads the tasks of a specification from the files that do", rel, p.TasksGlob, p.Name)
		}
		names = nil
		for _, f := range found {
			names = append(names, strings.TrimPrefix(f, rel+"/"))
		}
		sortNatural(names)
	}
	var tasks []TasksFile
	for _, t := range names {
		file, err := readTasksFile(root, rel, t, p.Name)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, file)
	}

	base := func(e FileEntry) string {
		if e.Root == RootProject {
			return ""
		}
		return rel + "/"
	}
	for _, e := range p.Files {
		if !e.Required {
			continue
		}
		file := base(e) + e.Path
		at, info, err := lstat(file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s: no such file: the %s provider requires it", file, p.Name)
		case err != nil:
			return nil, fmt.Errorf("%s: %v", file, underlying(err))
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("%s: not a regular file (a symbolic link is not followed); put the file itself there", file)
		}
		if e.NonEmpty {
			text, err := root.ReadFile(at)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", file, underlying(err))
			}
			if len(bytes.TrimSpace(text)) == 0 {
				return nil, fmt.Errorf("%s: the file is empty: the %s provider requires it to say something", file, p.Name)
			}
		}
	}

	units, err := ParseTaskLists(tasks, p.list)
	if err != nil {
		return nil, err
	}
	s := &Spec{
		Provider: p.Name,
		Name:     path.Base(rel),
		Dir:      rel,
		UnitNoun: p.Noun,
		Tasks:    tasks,
		Units:    units,
	}
	// A file is named once: the tasks files first, any other by the first
	// entry that reaches it. Files are compared by the path they resolve
	// to, since a linked directory gives one file two paths; what the plan
	// names then depends on the tree's paths alone, not on which files
	// share an inode.
	named := map[string]bool{}
	for _, t := range tasks {
		named[t.Path] = true
		s.Sources = append(s.Sources, Source{Path: t.Path, Note: "the task list"})
	}
	name := func(file, note string) bool {
		at, info, err := lstat(file)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		if named[at] {
			return true
		}
		named[at] = true
		s.Sources = append(s.Sources, Source{Path: file, Note: note})
		return true
	}
	for _, e := range p.Files {
		switch {
		case e.Path != "":
			name(base(e)+e.Path, e.Note)
		case e.Under != "":
			files, err := filesUnder(root, strings.TrimSuffix(base(e), "/"), e.Under, e.Named)
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				name(file, e.Note)
			}
		default:
			for _, candidate := range e.FirstOf {
				if name(base(e)+candidate, e.Note) {
					break
				}
			}
		}
	}
	return s, nil
}

// project is the directory a plan is made in, opened as a root.
type project struct {
	root *os.Root
	cwd  string // its absolute path, free of links
}

func openProject() (*project, error) {
	root, err := os.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		root.Close()
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	return &project{root: root, cwd: cwd}, nil
}

// lstat finds file, a slash-separated path relative to the project, with
// the links in its directories resolved, and returns the path to open it
// by, free of links.
func (p *project) lstat(file string) (string, fs.FileInfo, error) {
	at, err := withoutLinks(p.cwd, file)
	if err != nil {
		return "", nil, err
	}
	info, err := p.root.Lstat(at)
	return at, info, err
}

// readTasksFile reads the tasks file t of the specification directory rel
// through root. No element of its path below rel may be a symbolic link.
func readTasksFile(root *os.Root, rel, t, provider string) (TasksFile, error) {
	tasksPath := rel + "/" + t
	var tasksInfo fs.FileInfo
	at := rel
	for _, el := range strings.Split(t, "/") {
		at += "/" + el
		info, err := root.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			return TasksFile{}, fmt.Errorf("%s: no such file: the %s provider reads the tasks of a specification from it", tasksPath, provider)
		}
		if err != nil {
			return TasksFile{}, fmt.Errorf("%s: %v", tasksPath, underlying(err))
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if at == tasksPath {
				return TasksFile{}, fmt.Errorf("%s: not a regular file (a symbolic link is not followed); put the file itself there", tasksPath)
			}
			return TasksFile{}, fmt.Errorf("%s: %s is a symbolic link; the tasks file must be reached without one, so that a task's write boundary names the file itself", tasksPath, at)
		}
		tasksInfo = info
	}
	if !tasksInfo.Mode().IsRegular() {
		return TasksFile{}, fmt.Errorf("%s: not a regular file; put the tasks file itself there", tasksPath)
	}
	data, err := root.ReadFile(tasksPath)
	if err != nil {
		return TasksFile{}, fmt.Errorf("%s: %v", tasksPath, underlying(err))
	}
	return TasksFile{Path: tasksPath, Data: data}, nil
}

// errLeaves says that a path leads out of the current directory.
var errLeaves = errors.New("reached through a symbolic link that leaves the current directory")

// withoutLinks returns file, a slash-separated path relative to cwd, with
// the symbolic links in its directories resolved, as a path relative to
// cwd again; the last element is kept as it is. cwd has no links itself.
// A directory that resolves outside cwd is errLeaves.
func withoutLinks(cwd, file string) (string, error) {
	dir, name := path.Split(file)
	if dir == "" {
		return file, nil
	}
	real, err := filepath.EvalSymlinks(filepath.Join(cwd, filepath.FromSlash(dir)))
	if err != nil {
		return "", underlying(err)
	}
	rel, err := filepath.Rel(cwd, real)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errLeaves
	}
	return path.Join(filepath.ToSlash(rel), name), nil
}

// filesUnder lists the regular files below the directory under of base
// (a directory of root without links, or "" for root itself): all of them
// or those with the base name named, sorted by path. No directory is
// entered through a symbolic link, neither an element of under nor one
// below it; a directory that does not exist has no files.
func filesUnder(root *os.Root, base, under, named string) ([]string, error) {
	dir := base
	for _, el := range strings.Split(under, "/") {
		dir = path.Join(dir, el)
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return nil, nil
		}
	}
	var out []string
	err := fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && (named == "" || d.Name() == named) {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %v", dir, underlying(err))
	}
	sort.Strings(out)
	return out, nil
}

// underlying is err without the operation and path a file error starts
// with: the message names the path as the plan writes it.
func underlying(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// sortNatural sorts paths in natural order: a run of digits is compared by
// its value, so 1.9.story.md comes before 1.10.story.md. Runs of equal
// value are ordered by their text, so the order is total.
func sortNatural(paths []string) {
	sort.SliceStable(paths, func(i, j int) bool { return naturalLess(paths[i], paths[j]) })
}

func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		if isDigit(a[0]) && isDigit(b[0]) {
			da, db := digitRun(a), digitRun(b)
			na, nb := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			if a[:da] != b[:db] {
				return a[:da] < b[:db]
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digitRun(s string) int {
	n := 0
	for n < len(s) && isDigit(s[n]) {
		n++
	}
	return n
}

// globFiles returns the paths below dir, a directory of fsys, that
// pattern matches, element by element as path.Match reads it. Unlike
// fs.Glob it fails when a directory it has to read cannot be read: a
// plan must not leave tasks files out without saying so. A directory is
// entered when its entry is a directory or a symbolic link; a link is then
// refused when its file is read as a tasks file.
func globFiles(fsys fs.FS, dir, pattern string) ([]string, error) {
	matches := []string{dir}
	elements := strings.Split(pattern, "/")
	for i, el := range elements {
		last := i == len(elements)-1
		var next []string
		for _, m := range matches {
			entries, err := fs.ReadDir(fsys, m)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", m, underlying(err))
			}
			for _, e := range entries {
				if ok, _ := path.Match(el, e.Name()); !ok {
					continue
				}
				if !last && !e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
					continue // a file where the pattern needs a directory
				}
				next = append(next, m+"/"+e.Name())
			}
		}
		matches = next
	}
	return matches, nil
}
