package lookup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// reg returns a registry of string definitions: a file "name: X" defines
// X, anything else does not decode.
func reg(levels ...Level) *Registry[string] {
	return &Registry[string]{
		What:  "thing",
		Valid: nameRE.MatchString,
		Decode: func(r io.Reader) (string, string, error) {
			data, err := io.ReadAll(r)
			if err != nil {
				return "", "", err
			}
			name, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "name: ")
			if !ok {
				return "", "", errors.New("does not decode")
			}
			return "def of " + name, name, nil
		},
		Levels: levels,
	}
}

func def(name string) *fstest.MapFile { return &fstest.MapFile{Data: []byte("name: " + name + "\n")} }

func mem(kind string, files fstest.MapFS) Level {
	return Level{Kind: kind, Dir: kind + "-dir", FS: files, Builtin: kind == "builtin"}
}

func entry(t *testing.T, r *Registry[string], name string) (Listing[string], bool) {
	t.Helper()
	list, _ := r.List()
	for _, l := range list {
		if l.Name == name {
			return l, true
		}
	}
	return Listing[string]{}, false
}

// agree checks that every listed entry is what resolving its name returns.
func agree(t *testing.T, r *Registry[string]) {
	t.Helper()
	list, _ := r.List()
	for _, l := range list {
		res, err := r.Resolve(l.Name)
		if (err == nil) != (l.Err == nil) {
			t.Errorf("%s: listed with error %v, resolves with error %v", l.Name, l.Err, err)
			continue
		}
		if err != nil {
			if err.Error() != l.Err.Error() {
				t.Errorf("%s: listed error %q, resolve error %q", l.Name, l.Err, err)
			}
			continue
		}
		if res.Value != l.Value || res.Source != l.Source || res.Location != l.Location {
			t.Errorf("%s: listed %+v, resolved %+v", l.Name, l, res)
		}
	}
}

func TestOrderAndShadowing(t *testing.T) {
	r := reg(
		mem("project", fstest.MapFS{"a.yaml": def("a")}),
		mem("user", fstest.MapFS{"a.yaml": def("a"), "b.yaml": def("b")}),
		mem("builtin", fstest.MapFS{"a.yaml": def("a"), "b.yaml": def("b"), "c.yaml": def("c")}),
	)
	for name, source := range map[string]string{"a": "project", "b": "user", "c": "builtin"} {
		res, err := r.Resolve(name)
		if err != nil || res.Source != source {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
	if res, _ := r.Resolve("c"); res.Location != "builtin:c" {
		t.Errorf("built-in location = %q", res.Location)
	}
	if res, _ := r.Resolve("a"); res.Location != filepath.Join("project-dir", "a.yaml") {
		t.Errorf("project location = %q", res.Location)
	}
	a, _ := entry(t, r, "a")
	if want := []string{filepath.Join("user-dir", "a.yaml"), "builtin:a"}; !reflect.DeepEqual(a.Shadows, want) {
		t.Errorf("shadows of a = %v, want %v", a.Shadows, want)
	}
	if c, _ := entry(t, r, "c"); len(c.Shadows) != 0 {
		t.Errorf("shadows of c = %v", c.Shadows)
	}
	list, failed := r.List()
	if len(list) != 3 || list[0].Name != "a" || list[1].Name != "b" || list[2].Name != "c" || len(failed) != 0 {
		t.Errorf("list = %+v, failed = %+v", list, failed)
	}
	agree(t, r)
}

func TestUnknownNamesTheLevelsSearched(t *testing.T) {
	r := reg(mem("project", fstest.MapFS{}), mem("builtin", fstest.MapFS{}))
	_, err := r.Resolve("nosuch")
	if err == nil || !strings.Contains(err.Error(), `unknown thing "nosuch"`) ||
		!strings.Contains(err.Error(), "project-dir") || !strings.Contains(err.Error(), "builtin-dir") {
		t.Fatalf("err = %v", err)
	}
}

func TestInvalidNameIsRefusedBeforeAnyLookup(t *testing.T) {
	r := reg(Level{Kind: "project", Dir: "p", FS: failFS{}})
	if _, err := r.Resolve("../x"); err == nil || !strings.Contains(err.Error(), "invalid thing name") {
		t.Fatalf("err = %v", err)
	}
}

// failFS fails the test's expectations loudly: every access is an error
// that is not "does not exist".
type failFS struct{}

func (failFS) Open(string) (fs.File, error) { return nil, errors.New("opened") }

// In place of a definition: something that does not load. Resolving fails,
// the listing shows the same name with that error, and the lower definition
// is shadowed, not used.
func TestWhatDoesNotLoadNeverFallsThrough(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"a directory": func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "a.yaml"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a broken symbolic link": func(t *testing.T, dir string) {
			if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "a.yaml")); err != nil {
				t.Fatal(err)
			}
		},
		"an undecodable file": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("junk\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a wrong declared name": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("name: other\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for what, put := range cases {
		t.Run(what, func(t *testing.T) {
			dir := t.TempDir()
			put(t, dir)
			r := reg(Dir("project", dir), mem("builtin", fstest.MapFS{"a.yaml": def("a")}))
			_, err := r.Resolve("a")
			if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "a.yaml")) {
				t.Fatalf("resolve: %v", err)
			}
			l, ok := entry(t, r, "a")
			if !ok || l.Err == nil || l.Err.Error() != err.Error() || l.Source != "project" {
				t.Fatalf("listing = %+v (found %v), resolve error %v", l, ok, err)
			}
			if !reflect.DeepEqual(l.Shadows, []string{"builtin:a"}) {
				t.Fatalf("shadows = %v", l.Shadows)
			}
			agree(t, r)
		})
	}
}

func TestLinkToAValidFileResolves(t *testing.T) {
	store, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "real"), []byte("name: a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(store, "real"), filepath.Join(dir, "a.yaml")); err != nil {
		t.Fatal(err)
	}
	r := reg(Dir("user", dir), mem("builtin", fstest.MapFS{}))
	res, err := r.Resolve("a")
	if err != nil || res.Source != "user" || res.Value != "def of a" {
		t.Fatalf("%+v, %v", res, err)
	}
	if l, ok := entry(t, r, "a"); !ok || l.Err != nil {
		t.Fatalf("listing = %+v", l)
	}
	agree(t, r)
}

func TestAbsentLevelIsSilent(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "none")
	r := reg(Dir("project", gone), mem("builtin", fstest.MapFS{"a.yaml": def("a")}))
	if res, err := r.Resolve("a"); err != nil || res.Source != "builtin" {
		t.Fatalf("%+v, %v", res, err)
	}
	list, failed := r.List()
	if len(list) != 1 || list[0].Err != nil || len(failed) != 0 {
		t.Fatalf("list = %+v, failed = %+v", list, failed)
	}
}

// A level that is a file, not a directory: no name can be looked up there,
// so every name not found above it fails.
func TestLevelThatIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "level")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := reg(
		mem("project", fstest.MapFS{"a.yaml": def("a")}),
		Dir("user", file),
		mem("builtin", fstest.MapFS{"a.yaml": def("a"), "b.yaml": def("b")}),
	)
	if res, err := r.Resolve("a"); err != nil || res.Source != "project" {
		t.Fatalf("a: %+v, %v", res, err)
	}
	if _, err := r.Resolve("b"); err == nil || !strings.Contains(err.Error(), file) {
		t.Fatalf("b: %v", err)
	}
	_, failed := r.List()
	if len(failed) != 1 || failed[0].Source != "user" || failed[0].Dir != file {
		t.Fatalf("failed = %+v", failed)
	}
	if b, ok := entry(t, r, "b"); !ok || b.Err == nil || b.Source != "user" {
		t.Fatalf("b listed as %+v", b)
	}
	agree(t, r)
}

// The user level's directory under each combination of the two
// permissions. The project defines a, the built-ins a and b, the user level
// u. Whatever the mode, a listed entry is what resolving its name returns,
// and the shadows of a never fail it.
func TestDirectoryModes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	type want struct {
		b, u     bool // whether the name resolves
		uListed  bool // whether u is in the listing
		bListed  bool
		unlisted bool // whether the level is reported as not listed
	}
	cases := []struct {
		mode fs.FileMode
		want want
	}{
		{0o755, want{b: true, u: true, uListed: true, bListed: true}},
		{0o111, want{b: true, u: true, uListed: false, bListed: true, unlisted: true}},
		{0o444, want{b: false, u: false, uListed: true, bListed: true}},
		{0o000, want{b: false, u: false, uListed: false, bListed: true, unlisted: true}},
	}
	for _, c := range cases {
		t.Run(c.mode.String(), func(t *testing.T) {
			user := t.TempDir()
			if err := os.WriteFile(filepath.Join(user, "u.yaml"), []byte("name: u\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(user, c.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(user, 0o755) })
			r := reg(
				mem("project", fstest.MapFS{"a.yaml": def("a")}),
				Dir("user", user),
				mem("builtin", fstest.MapFS{"a.yaml": def("a"), "b.yaml": def("b")}),
			)
			if res, err := r.Resolve("a"); err != nil || res.Source != "project" {
				t.Fatalf("a: %+v, %v", res, err)
			}
			if _, err := r.Resolve("b"); (err == nil) != c.want.b {
				t.Errorf("b resolves: err = %v, want resolving %v", err, c.want.b)
			} else if err != nil && !strings.Contains(err.Error(), user) {
				t.Errorf("b: the error does not name the level: %v", err)
			}
			if _, err := r.Resolve("u"); (err == nil) != c.want.u {
				t.Errorf("u resolves: err = %v, want resolving %v", err, c.want.u)
			}
			_, failed := r.List()
			if (len(failed) == 1) != c.want.unlisted {
				t.Errorf("level errors = %+v, want reported %v", failed, c.want.unlisted)
			}
			if _, ok := entry(t, r, "u"); ok != c.want.uListed {
				t.Errorf("u listed = %v, want %v", ok, c.want.uListed)
			}
			if _, ok := entry(t, r, "b"); ok != c.want.bListed {
				t.Errorf("b listed = %v, want %v", ok, c.want.bListed)
			}
			a, ok := entry(t, r, "a")
			if !ok || a.Err != nil || a.Source != "project" {
				t.Errorf("a listed as %+v", a)
			}
			found, _ := r.Shadows("a", "project")
			if len(found) == 0 || found[len(found)-1] != "builtin:a" {
				t.Errorf("shadows of a = %v", found)
			}
			agree(t, r)
		})
	}
}

func TestShadowsNamesWhatItCouldNotInspect(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	user := t.TempDir()
	if err := os.Chmod(user, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(user, 0o755) })
	r := reg(
		mem("project", fstest.MapFS{"a.yaml": def("a")}),
		Dir("user", user),
		mem("builtin", fstest.MapFS{"a.yaml": def("a")}),
	)
	found, not := r.Shadows("a", "project")
	if !reflect.DeepEqual(found, []string{"builtin:a"}) || !reflect.DeepEqual(not, []string{user}) {
		t.Fatalf("found = %v, not inspected = %v", found, not)
	}
}

func TestUserDir(t *testing.T) {
	home := func() (string, error) { return "/home/u", nil }
	if got := UserDir("/cfg", home, "providers"); got != "/cfg/gogol/providers" {
		t.Errorf("got %q", got)
	}
	if got := UserDir("", home, "providers"); got != "/home/u/.config/gogol/providers" {
		t.Errorf("got %q", got)
	}
	if got := UserDir("", func() (string, error) { return "", errors.New("none") }, "x"); got != "" {
		t.Errorf("got %q", got)
	}
}

// A named pipe in place of a definition is an error at once: opening it
// would wait for a writer.
func TestNamedPipeInPlaceOfADefinition(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "a.yaml"), 0o644); err != nil {
		t.Skip(err)
	}
	r := reg(Dir("project", dir))
	done := make(chan error, 1)
	go func() {
		_, err := r.Resolve("a")
		list, _ := r.List()
		if err == nil || len(list) != 1 || list[0].Err == nil {
			err = fmt.Errorf("resolve: %v, list: %+v", err, list)
		} else if !strings.Contains(err.Error(), "not a regular file") {
			err = fmt.Errorf("resolve: %v", err)
		} else {
			err = nil
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolving a named pipe blocks")
	}
}
