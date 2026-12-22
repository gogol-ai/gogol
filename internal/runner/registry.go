package runner

import (
	"embed"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/lookup"
)

//go:embed builtin/*.yaml
var builtinFS embed.FS

// Source kinds, in resolution order.
const (
	SourceProject = "project"
	SourceUser    = "user"
	SourceBuiltin = "builtin"
)

// ProjectDirName is the directory next to a workflow file that holds its
// project runners.
const ProjectDirName = "runners"

// Registry resolves runner names: project, then user, then built-in. The
// first match wins; later definitions are shadowed, never merged.
type Registry struct {
	reg lookup.Registry[*Spec]
}

// New returns a registry over the given project and user runner
// directories. An empty directory string skips that level; a directory that
// does not exist simply holds no runners.
func New(projectDir, userDir string) *Registry {
	r := &Registry{reg: lookup.Registry[*Spec]{
		What:  "runner",
		Valid: namePattern.MatchString,
		Decode: func(f io.Reader) (*Spec, string, error) {
			spec, err := Decode(f)
			if err != nil {
				return nil, "", err
			}
			return spec, spec.Name, nil
		},
	}}
	for _, s := range []struct{ kind, dir string }{{SourceProject, projectDir}, {SourceUser, userDir}} {
		if s.dir != "" {
			r.reg.Levels = append(r.reg.Levels, lookup.Dir(s.kind, s.dir))
		}
	}
	sub, _ := fs.Sub(builtinFS, "builtin")
	r.reg.Levels = append(r.reg.Levels, lookup.Level{Kind: SourceBuiltin, Dir: "built-in", FS: sub, Builtin: true})
	return r
}

// ForWorkflow returns the default registry for a workflow file: runners/
// next to it, then the user's config directory, then the built-ins.
func ForWorkflow(workflowPath string) *Registry {
	project := ""
	if workflowPath != "" {
		project = filepath.Join(filepath.Dir(workflowPath), ProjectDirName)
	}
	return New(project, DefaultUserDir())
}

// DefaultUserDir is $XDG_CONFIG_HOME/gogol/runners, or
// ~/.config/gogol/runners when that variable is unset. It returns "" if
// neither can be determined.
func DefaultUserDir() string {
	return lookup.UserDir(os.Getenv("XDG_CONFIG_HOME"), os.UserHomeDir, "runners")
}

// Resolved is a runner found by name.
type Resolved struct {
	Spec   *Spec
	Source string // SourceProject, SourceUser or SourceBuiltin
	// Location is the file path, or "builtin:<name>" for built-ins.
	Location string
}

// Resolve finds the runner called name. A matching file that fails to load
// is an error; resolution never falls through to a lower level past a
// broken definition: only a file that does not exist at all (not even as a
// broken symlink) passes on to the next level.
func (r *Registry) Resolve(name string) (Resolved, error) {
	res, err := r.reg.Resolve(name)
	if err != nil {
		return Resolved{}, err
	}
	return Resolved{Spec: res.Value, Source: res.Source, Location: res.Location}, nil
}

// Listing is one runner name as resolution sees it.
type Listing struct {
	Name string
	// Source and Location say where the search for the name ended: at its
	// definition, or where it failed.
	Source   string
	Location string
	Spec     *Spec // nil if Err is set
	Err      error // the error Resolve gives for the name
	// Shadows lists lower-level definitions of the same name that could be
	// found, by location.
	Shadows []string
}

// LevelError is a runner directory that exists and could not be listed.
// Runners defined only there are missing from a listing.
type LevelError = lookup.LevelError

// List returns every runner name found at any level that can be listed,
// sorted by name, each with what Resolve gives for it.
func (r *Registry) List() []Listing {
	out, _ := r.ListLevels()
	return out
}

// ListLevels is List, and also returns the levels that exist and could not
// be listed.
func (r *Registry) ListLevels() ([]Listing, []LevelError) {
	entries, failed := r.reg.List()
	out := make([]Listing, 0, len(entries))
	for _, e := range entries {
		out = append(out, Listing{Name: e.Name, Source: e.Source, Location: e.Location, Spec: e.Value, Err: e.Err, Shadows: e.Shadows})
	}
	return out, failed
}

// isBuiltin reports whether a runner called name is built into the binary.
func isBuiltin(name string) bool {
	_, err := fs.Stat(builtinFS, "builtin/"+name+".yaml")
	return err == nil
}

// recordedVersions are the program versions each built-in runner's mapping
// was recorded with (the streams in testdata). They belong to gogol's
// built-ins, not to the runner file format: a runner from a file has none.
var recordedVersions = map[string]string{
	"agy":    "1.6.1",
	"claude": "2.1.341",
	"codex":  "0.175.0",
	"qwen":   "0.30.6",
}

// RecordedVersion is the program version the built-in runner called name
// was recorded with; empty for a definition that is not built in.
func RecordedVersion(source, name string) string {
	if source != SourceBuiltin {
		return ""
	}
	return recordedVersions[name]
}
