//go:build unix

// Package archtest checks the dependency direction between gogol's packages:
// a package that imports what the architecture forbids fails the test, with
// the chain of imports that leads to it.
package archtest

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rule constrains what a package imports, transitively, through its non-test
// files. Paths are relative to the module root; a path ending in "/..." also
// matches every package below it. A path without a dot in its first element
// and outside the module is a standard library package (e.g. "os/exec").
type rule struct {
	// pkg is the package the rule is about.
	pkg string
	// forbid lists packages that pkg must not import, directly or through
	// any package of the module it imports.
	forbid []string
	// forbidDirect lists packages that pkg's own files must not import;
	// a package of the module that pkg imports may. It keeps a kind of
	// work behind the packages that do it (e.g. starting processes behind
	// worktree and proc) without forbidding those packages.
	forbidDirect []string
	// only, when not nil, is the complete set of the module's packages that
	// pkg may import, directly or transitively. An empty, non-nil slice
	// means it imports no package of the module. "/..." works as in forbid.
	only []string
}

// rules is the direction in which packages may depend on each other. The run's entities live in
// internal/runmodel and engine does not re-export them
// (TestEngineDoesNotReexportRunmodel): a package that needs only the
// entities imports runmodel, not engine.
var rules = []rule{
	{
		pkg: "internal/engine",
		forbid: []string{
			"internal/worktree",
			"internal/guard",
			"internal/setup",
			"internal/proc",
			"internal/procrun",
			"internal/sandbox",
			"internal/runner",
			"internal/lookup",
			"internal/plan",
			"internal/group",
			"internal/adapters/...",
			"internal/storage/...",
			"internal/cli",
			"os/exec",
		},
	},
	// A use case moved below the engine declares its own ports
	// and does not reach back into the engine, the commands, the adapters
	// or storage.
	{
		pkg:  "internal/engine/notify",
		only: []string{"internal/runmodel", "internal/workflow", "internal/executor", "internal/snapshot", "internal/glob", "internal/jsonschema"},
		forbid: []string{
			"internal/engine",
			"internal/cli",
			"internal/adapters/...",
			"internal/storage/...",
			"os/exec",
		},
	},
	{
		pkg: "internal/engine/land",
		only: []string{
			"internal/engine/runtree",
			"internal/runmodel",
			"internal/gitmodel",
			"internal/snapshot",
			"internal/journal",
			// The run's lock, and what rundir imports.
			"internal/rundir",
			"internal/workflow",
			"internal/executor",
			"internal/glob",
			"internal/jsonschema",
		},
		forbid: []string{
			"internal/engine",
			"internal/cli",
			"internal/adapters/...",
			"internal/storage/...",
			"os/exec",
		},
	},
	{
		pkg: "internal/engine/push",
		only: []string{
			"internal/engine/runtree",
			"internal/runmodel",
			"internal/gitmodel",
			"internal/snapshot",
			"internal/journal",
			"internal/forge",
			// The run's lock, and what rundir imports.
			"internal/rundir",
			"internal/workflow",
			"internal/executor",
			"internal/glob",
			"internal/jsonschema",
		},
		forbid: []string{
			"internal/engine",
			"internal/cli",
			"internal/adapters/...",
			"internal/storage/...",
			"os/exec",
		},
	},
	// What several of those use cases share lies below them, under the same
	// rule.
	{
		pkg:  "internal/engine/runtree",
		only: []string{"internal/runmodel", "internal/gitmodel", "internal/snapshot"},
		forbid: []string{
			"internal/engine",
			"internal/cli",
			"internal/adapters/...",
			"internal/storage/...",
			"os/exec",
		},
	},
	{pkg: "internal/runmodel", only: []string{"internal/snapshot"}},
	{pkg: "internal/gitmodel", only: []string{}},
	// A record of a working tree, never the file system: the engine saves
	// and loads snapshots through its Repository.
	{pkg: "internal/snapshot", only: []string{}, forbid: []string{"os", "io/fs", "os/exec"}},
	{pkg: "internal/glob", only: []string{}},
	{pkg: "internal/journal", only: []string{}},
	{pkg: "internal/jsonschema", only: []string{}},
	{pkg: "internal/lookup", only: []string{}},
	{pkg: "internal/group", only: []string{"internal/journal", "internal/hook", "internal/gitmodel"}},
	{pkg: "internal/serve", only: []string{"internal/hook", "internal/proc", "web"}},
	{pkg: "internal/adapters/gitrepo", forbid: []string{"internal/engine"}},
	// The model of a workflow is stored in every run's snapshot; how a file
	// gives one is workflowfile's.
	{
		pkg:    "internal/workflow",
		only:   []string{"internal/executor", "internal/glob", "internal/jsonschema", "internal/runmodel", "internal/snapshot"},
		forbid: []string{"gopkg.in/yaml.v3", "os", "os/exec"},
	},
	{pkg: "internal/engine", forbid: []string{"internal/workflowfile"}},
	// The rules a run is decided by, which a prediction and a check of a
	// run apply too, stay below the engine; the two take them from there
	// (verify's own rule is below).
	{
		pkg: "internal/engine/rules",
		only: []string{
			"internal/executor",
			"internal/glob",
			"internal/jsonschema",
			"internal/runmodel",
			"internal/snapshot",
			"internal/workflow",
		},
		forbid: []string{"os/exec"},
	},
	{pkg: "internal/cassette", forbid: []string{"internal/engine"}},
	// What starting a run takes around the engine: git and the sandbox only
	// through the ports it declares.
	{
		pkg: "internal/runstart",
		forbid: []string{
			"internal/cli",
			"internal/adapters/...",
			"internal/storage/...",
			"internal/worktree",
			"internal/guard",
			"internal/sandbox",
			"os/exec",
		},
	},
	// A command that only reads a run's records, or needs its directory
	// and its lock, does not need the engine.
	{pkg: "internal/prune", forbid: []string{"internal/engine"}},
	{pkg: "internal/telemetry", forbid: []string{"internal/engine"}},
	// A cassette reads git and the run's trees through the Repository it
	// declares.
	{pkg: "internal/cassette", forbid: []string{"internal/worktree", "internal/guard"}},
	// Removing a run's worktree is decided apart from git and from the
	// command that prints it. Through rundir it reaches workflow and what
	// workflow imports.
	{pkg: "internal/wtremove", only: []string{"internal/runmodel", "internal/gitmodel", "internal/rundir", "internal/snapshot", "internal/workflow", "internal/glob", "internal/jsonschema", "internal/executor"}},
	// rundir imports workflow for what a run id may be; the rest is what
	// workflow itself imports (the rule is transitive).
	{pkg: "internal/rundir", only: []string{"internal/workflow", "internal/glob", "internal/jsonschema", "internal/executor", "internal/runmodel", "internal/snapshot"}},
	// What runs a program knows no workflow, and a plan asks package glob
	// about globs, not the write boundary.
	{pkg: "internal/procrun", forbid: []string{"internal/workflow"}},
	{pkg: "internal/plan", forbid: []string{"internal/guard"}},
	// Writing a plan to disk is apart from the command that asks for it.
	{pkg: "internal/planfs", forbid: []string{"internal/cli", "internal/engine", "internal/engine/...", "internal/adapters/...", "internal/storage/..."}},
	// Verify reaches git, the file system's trees, a setup's command and
	// the sandbox only through the ports it declares, in types of its own;
	// what implements them is in adapters/verifyenv. Besides what it
	// imports itself, the list is what engine/rules, workflow and
	// workflowfile import.
	{
		pkg: "internal/verify",
		only: []string{
			"internal/engine/rules",
			"internal/executor",
			"internal/gitmodel",
			"internal/glob",
			"internal/journal",
			"internal/jsonschema",
			"internal/rundir",
			"internal/runmodel",
			"internal/snapshot",
			"internal/workflow",
			"internal/workflowfile",
			"internal/yamlerr",
		},
		forbid: []string{"os/exec"},
	},
	// The commands start no process themselves: git through worktree and
	// the adapters, other programs through proc and procrun.
	{pkg: "internal/cli", forbidDirect: []string{"os/exec"}},
}

// TestWholeRepositoryOnlyAtCompositionRoot fails when a non-test file
// names the whole engine.Repository outside the places that assemble it:
// in internal/engine, the Engine and the port's own declaration
// (engine.go, repository.go); elsewhere, the composition root
// (internal/adapters/local). Every other consumer of the port declares
// the narrow interface it uses.
func TestWholeRepositoryOnlyAtCompositionRoot(t *testing.T) {
	checkWholePort(t, "Repository", "internal/engine/engine.go", "internal/engine/repository.go", "internal/adapters/local/...")
}

// TestWholeStoreOnlyAtCompositionRoot is the same for engine.Store: only
// the Engine and the port's own declaration (engine.go, store.go), the
// file of the SQLite store that asserts it implements the port, and the
// CLI's wiring name it. Every other consumer declares the narrow interface
// it uses.
func TestWholeStoreOnlyAtCompositionRoot(t *testing.T) {
	checkWholePort(t, "Store", "internal/engine/engine.go", "internal/engine/store.go",
		"internal/storage/sqlite/store.go", "internal/cli/wiring.go")
}

// checkWholePort fails when a non-test file that matches none of allowed
// (module-relative files, or directories ending in "/...") names the
// interface port of internal/engine.
func checkWholePort(t *testing.T, port string, allowed ...string) {
	t.Helper()
	root, module := moduleRoot(t)
	enginePath := module + "/internal/engine"
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if _, ok := matchAny(rel, allowed); ok {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		inEngine := filepath.ToSlash(filepath.Dir(rel)) == "internal/engine"
		local := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == enginePath {
				local = "engine"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		// skip holds the identifiers named like the port that are no
		// reference to the type: field names, keys of composite
		// literals and the selected names of selectors.
		skip := map[*ast.Ident]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Field:
				for _, id := range n.Names {
					skip[id] = true
				}
			case *ast.KeyValueExpr:
				if id, ok := n.Key.(*ast.Ident); ok {
					skip[id] = true
				}
			case *ast.SelectorExpr:
				skip[n.Sel] = true
				if x, ok := n.X.(*ast.Ident); ok && local != "" && x.Name == local && n.Sel.Name == port {
					t.Errorf("%s: names the whole engine.%s; declare the narrow interface this code uses",
						fset.Position(n.Pos()), port)
				}
			case *ast.Ident:
				if inEngine && n.Name == port && !skip[n] {
					t.Errorf("%s: names the whole %s; give this part the role it uses",
						fset.Position(n.Pos()), port)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// goosList are the systems gogol builds for: each has files of its own, so
// the import graph is checked once per system.
var goosList = []string{"darwin", "linux"}

func TestDependencyDirection(t *testing.T) {
	root, module := moduleRoot(t)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			g := &graph{root: root, module: module, ctx: buildContext(goos), pkgs: map[string]*pkgInfo{}}
			for _, r := range rules {
				checkRule(t, g, r)
			}
		})
	}
}

// TestEngineDoesNotReexportRunmodel fails when internal/engine declares a
// name that is only another name for one of internal/runmodel's (a type
// alias, or a constant or variable set to a runmodel name): the entities
// have one name, runmodel's, in every package.
func TestEngineDoesNotReexportRunmodel(t *testing.T) {
	root, module := moduleRoot(t)
	rmPath := module + "/internal/runmodel"
	dir := filepath.Join(root, "internal", "engine")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		local := ""
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == rmPath {
				local = "runmodel"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		if local == "" {
			continue
		}
		isRunmodel := func(x ast.Expr) bool {
			sel, ok := x.(*ast.SelectorExpr)
			if !ok {
				return false
			}
			id, ok := sel.X.(*ast.Ident)
			return ok && id.Name == local
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, sp := range gd.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					if sp.Assign.IsValid() && isRunmodel(sp.Type) {
						t.Errorf("%s: type %s re-exports a runmodel type; use runmodel's name",
							fset.Position(sp.Pos()), sp.Name.Name)
					}
				case *ast.ValueSpec:
					for i, v := range sp.Values {
						if isRunmodel(v) && i < len(sp.Names) {
							t.Errorf("%s: %s re-exports a runmodel name; use runmodel's name",
								fset.Position(sp.Pos()), sp.Names[i].Name)
						}
					}
				}
			}
		}
	}
}

func checkRule(t *testing.T, g *graph, r rule) {
	t.Helper()
	if _, err := g.load(r.pkg); err != nil {
		t.Errorf("rule for %s: %v (update the rules in this file)", r.pkg, err)
		return
	}
	if p, err := g.load(r.pkg); err == nil {
		for _, imp := range p.imports {
			if pattern, ok := matchAny(imp.path, r.forbidDirect); ok {
				t.Errorf("%s must not import %s itself (forbidden: %s)", r.pkg, imp.path, pattern)
			}
		}
	}
	for _, v := range g.walk(t, r.pkg) {
		if pattern, ok := matchAny(v.imported, r.forbid); ok {
			t.Errorf("%s must not import %s (forbidden: %s); chain: %s",
				r.pkg, v.imported, pattern, strings.Join(v.chain, " -> "))
			continue
		}
		if _, ok := matchAny(v.imported, r.only); r.only != nil && v.inModule && !ok {
			allowed := "none"
			if len(r.only) > 0 {
				allowed = strings.Join(r.only, ", ")
			}
			t.Errorf("%s may import only these gogol packages: %s; it imports %s; chain: %s",
				r.pkg, allowed, v.imported, strings.Join(v.chain, " -> "))
		}
	}
}

// matchAny reports the first pattern that matches path.
func matchAny(path string, patterns []string) (string, bool) {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "/..."); ok {
			if path == prefix || strings.HasPrefix(path, prefix+"/") {
				return p, true
			}
		} else if path == p {
			return p, true
		}
	}
	return "", false
}

// visit is one import reached from a rule's package: what is imported and
// the shortest chain of imports from the rule's package to it.
type visit struct {
	imported string
	inModule bool
	chain    []string
}

type pkgInfo struct {
	imports []importRef
}

type importRef struct {
	path     string // module-relative for the module's packages, as written otherwise
	inModule bool
}

type graph struct {
	root   string
	module string
	ctx    build.Context
	pkgs   map[string]*pkgInfo
}

// load reads the non-test imports of a module package (module-relative path).
func (g *graph) load(rel string) (*pkgInfo, error) {
	if p, ok := g.pkgs[rel]; ok {
		return p, nil
	}
	bp, err := g.ctx.ImportDir(filepath.Join(g.root, filepath.FromSlash(rel)), 0)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", rel, err)
	}
	p := &pkgInfo{}
	for _, imp := range bp.Imports { // sorted by go/build
		ref := importRef{path: imp}
		if r, ok := g.rel(imp); ok {
			ref = importRef{path: r, inModule: true}
		}
		p.imports = append(p.imports, ref)
	}
	g.pkgs[rel] = p
	return p, nil
}

// rel turns an import path of the module into a module-relative path.
func (g *graph) rel(imp string) (string, bool) {
	if imp == g.module {
		return ".", true
	}
	return strings.CutPrefix(imp, g.module+"/")
}

// walk visits, breadth first, every import reachable from start through the
// module's packages. It does not descend into the standard library or other
// modules: an import from outside the module is reported where a package
// of the module imports it.
func (g *graph) walk(t *testing.T, start string) []visit {
	t.Helper()
	chains := map[string][]string{start: {start}}
	queue := []string{start}
	var out []visit
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		p, err := g.load(cur)
		if err != nil {
			t.Errorf("%v", err)
			continue
		}
		for _, imp := range p.imports {
			if _, seen := chains[imp.path]; seen {
				continue
			}
			chain := append(append([]string{}, chains[cur]...), imp.path)
			chains[imp.path] = chain
			out = append(out, visit{imported: imp.path, inModule: imp.inModule, chain: chain})
			if imp.inModule {
				queue = append(queue, imp.path)
			}
		}
	}
	return out
}

func buildContext(goos string) build.Context {
	ctx := build.Default
	ctx.GOOS = goos
	ctx.CgoEnabled = false
	return ctx
}

// moduleRoot finds go.mod above the test's directory and reads the module
// path from it.
func moduleRoot(t *testing.T) (root, module string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		f, err := os.Open(filepath.Join(dir, "go.mod"))
		if err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
					return dir, strings.Trim(strings.TrimSpace(m), `"`)
				}
			}
			t.Fatalf("%s/go.mod has no module line", dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test's directory")
		}
		dir = parent
	}
}

// TestStoreNamedOnlyWhereTheCommandsOpenIt fails when a non-test file of
// internal/cli imports the SQLite store outside the two files that open it
// and wrap it in the commands' reader interfaces. A command reads and
// writes through those interfaces and speaks the records of runmodel and
// group.
func TestStoreNamedOnlyWhereTheCommandsOpenIt(t *testing.T) {
	root, module := moduleRoot(t)
	store := module + "/internal/storage/sqlite"
	allowed := map[string]bool{"wiring.go": true, "readstore.go": true}
	dir := filepath.Join(root, "internal", "cli")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == store {
				t.Errorf("internal/cli/%s imports the store: read it through the interfaces of readstore.go", name)
			}
		}
	}
}
