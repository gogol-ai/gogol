//go:build unix

package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestStoreChoosesNoPayloadKeys fails when a non-test file of the SQLite
// store writes a key of an event's payload: a map[string]any literal with
// entries, or an assignment to a map element whose key is a string literal
// or a name of runmodel's. What an event says is decided by the ...Detail
// functions of internal/runmodel, and for a group's events of
// internal/group; the store passes their result on. The names of a group's
// events are internal/group's too, so the store spells none.
func TestStoreChoosesNoPayloadKeys(t *testing.T) {
	root, _ := moduleRoot(t)
	dir := filepath.Join(root, "internal", "storage", "sqlite")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, pos := range payloadKeys(f) {
			t.Errorf("%s: chooses a key of an event's payload; build the payload in internal/runmodel or internal/group", fset.Position(pos))
		}
		for _, pos := range groupEventNames(f) {
			t.Errorf("%s: names an event of a group's journal; the names, and which one a change is recorded under, are internal/group's", fset.Position(pos))
		}
	}
}

// TestPayloadKeysFound checks that payloadKeys finds each way of writing a
// key, and nothing in code that only passes a payload on.
func TestPayloadKeysFound(t *testing.T) {
	for src, want := range map[string]int{
		`m := map[string]any{"a": 1}; _ = m`:                  1,
		`m := map[string]interface{}{"a": 1}; _ = m`:          1,
		`detail["a"] = 1`:                                     1,
		`detail["a"], detail[runmodel.EventLiveMeter] = 1, 2`: 2,
		`detail = map[string]any{}`:                           0,
		`v := detail["a"]; _ = v`:                             0,
		`s.pending[tx][run] = head`:                           0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() { "+src+" }", parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(payloadKeys(f)); got != want {
			t.Errorf("%s: %d keys found, want %d", src, got, want)
		}
	}
}

// groupEventNames returns where f spells the name of a group's event.
func groupEventNames(f *ast.File) []token.Pos {
	var out []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING && groupEventName.MatchString(l.Value) {
			out = append(out, l.Pos())
		}
		return true
	})
	return out
}

var groupEventName = regexp.MustCompile("^[\"`](group|operation|launch|result|landing|member)\\.[a-z_]+[\"`]$")

func TestGroupEventNamesFound(t *testing.T) {
	for src, want := range map[string]int{
		`const a = "operation.ended"`:             1,
		`var a = f("member.landed", "x")`:         1,
		`var a = f(group.OperationEndedEvent(o))`: 0,
		`var a = "SELECT id FROM group_results"`:  0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\n"+src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(groupEventNames(f)); got != want {
			t.Errorf("%s: %d names found, want %d", src, got, want)
		}
	}
}

// payloadKeys returns where f writes a key of a payload.
func payloadKeys(f *ast.File) []token.Pos {
	var out []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if m, ok := n.Type.(*ast.MapType); ok && len(n.Elts) > 0 && isIdent(m.Key, "string") && isAny(m.Value) {
				out = append(out, n.Pos())
			}
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				ix, ok := l.(*ast.IndexExpr)
				if !ok {
					continue
				}
				switch k := ix.Index.(type) {
				case *ast.BasicLit:
					if k.Kind == token.STRING {
						out = append(out, l.Pos())
					}
				case *ast.SelectorExpr:
					if isIdent(k.X, "runmodel") {
						out = append(out, l.Pos())
					}
				}
			}
		}
		return true
	})
	return out
}

func isIdent(x ast.Expr, name string) bool {
	id, ok := x.(*ast.Ident)
	return ok && id.Name == name
}

func isAny(x ast.Expr) bool {
	if i, ok := x.(*ast.InterfaceType); ok {
		return len(i.Methods.List) == 0
	}
	return isIdent(x, "any")
}
