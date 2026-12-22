package plan

import (
	"strings"
	"testing"
)

// builtin returns the provider built into the binary under name.
func builtin(t testing.TB, name string) *ProviderFile {
	t.Helper()
	res, err := NewProviders("", "").Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != SourceBuiltin {
		t.Fatalf("%s resolved from %s", name, res.Location)
	}
	return res.Value
}

var builtinForTests = map[string]*ProviderFile{}

func readWith(name, dir string) (*Spec, error) {
	p := builtinForTests[name]
	if p == nil {
		res, err := NewProviders("", "").Resolve(name)
		if err != nil {
			return nil, err
		}
		p = res.Value
		builtinForTests[name] = p
	}
	return p.Read(dir)
}

func readOpenSpec(dir string) (*Spec, error) { return readWith("openspec", dir) }
func readSpecKit(dir string) (*Spec, error)  { return readWith("speckit", dir) }

func TestBuiltinProviders(t *testing.T) {
	if p := builtin(t, "openspec"); p.Noun != "group" || p.Heading != "## {number}. {title}" || p.LeadingZeros || strings.Join(p.Tasks, ",") != "tasks.md" {
		t.Errorf("openspec = %+v", p)
	}
	if p := builtin(t, "speckit"); p.Noun != "phase" || p.Heading != "## Phase {number}: {title}" || !p.LeadingZeros || strings.Join(p.Tasks, ",") != "tasks.md" {
		t.Errorf("speckit = %+v", p)
	}
}
