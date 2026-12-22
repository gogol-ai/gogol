package forge_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/gogol-ai/gogol/internal/forge"
)

func TestSplitURL(t *testing.T) {
	for _, c := range []struct{ in, host, path string }{
		{"https://github.com/acme/app.git", "github.com", "acme/app"},
		{"https://alice:t0ken@GitHub.com:443/acme/app/", "github.com", "acme/app"},
		{"http://git.corp.example/acme/app", "git.corp.example", "acme/app"},
		{"ssh://git@github.com:22/acme/app.git", "github.com", "acme/app"},
		{"git://github.com/acme/app.git", "github.com", "acme/app"},
		{"git@github.com:acme/app.git", "github.com", "acme/app"},
		{"github.com:acme/app", "github.com", "acme/app"},
		{"git@[::1]:acme/app.git", "::1", "acme/app"},
		{"https://gitlab.example/group/sub/app.git", "gitlab.example", "group/sub/app"},
	} {
		h, p, ok := forge.SplitURL(c.in)
		if !ok || h != c.host || p != c.path {
			t.Errorf("%s: %q %q %v", c.in, h, p, ok)
		}
	}
	for _, in := range []string{"/srv/app.git", "../app.git", "./x:y", "file:///srv/app.git", "file://host/srv/app.git", "https://github.com/", "", "C:"} {
		if h, p, ok := forge.SplitURL(in); ok {
			t.Errorf("%s: accepted as %q %q", in, h, p)
		}
	}
}

type stub struct {
	forge.Forge
	name  string
	hosts []string
}

func (s stub) Name() string    { return s.name }
func (s stub) Hosts() []string { return s.hosts }

func TestRegistry(t *testing.T) {
	r := forge.NewRegistry(
		stub{name: "zeta", hosts: []string{"shared.example", "zeta.example"}},
		stub{name: "beta", hosts: []string{"replaced.example"}},
		stub{name: "alpha", hosts: []string{"alpha.example", "shared.example"}},
		stub{name: "beta", hosts: []string{"beta.example"}},
	)
	if got := r.Names(); !slices.Equal(got, []string{"alpha", "beta", "zeta"}) {
		t.Errorf("names %v", got)
	}
	// What a caller does to the names it got does not reach the registry.
	r.Names()[0] = "changed"
	if got := r.Names()[0]; got != "alpha" {
		t.Errorf("first name %q after a caller changed its copy", got)
	}
	if f, ok := r.Lookup("zeta"); !ok || f.Name() != "zeta" {
		t.Error("zeta not found by name")
	}
	for _, name := range []string{"", "Zeta", "gamma"} {
		if _, ok := r.Lookup(name); ok {
			t.Errorf("%q found by name", name)
		}
	}
	for host, want := range map[string]string{
		"ZETA.example":     "zeta",
		"beta.example":     "beta",  // the last of the same name
		"shared.example":   "alpha", // the first by name, not as given
		"replaced.example": "",
		"other.example":    "",
	} {
		got := ""
		if f, ok := r.ForHost(host); ok {
			got = f.Name()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}

func TestEmptyRegistry(t *testing.T) {
	r := forge.NewRegistry()
	if _, ok := r.Lookup("github"); ok {
		t.Error("found by name")
	}
	if _, ok := r.ForHost("github.com"); ok {
		t.Error("found for a host")
	}
	if n := r.Names(); len(n) != 0 {
		t.Errorf("names %v", n)
	}
}

func TestUnavailable(t *testing.T) {
	err := forge.Unavailable("gh is %s", "missing")
	if !errors.Is(err, forge.ErrUnavailable) || err.Error() != "gh is missing" {
		t.Fatal(err)
	}
}
