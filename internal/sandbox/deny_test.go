//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const secret = "s3cret content"

// put writes a file holding the secret, with its directories.
func put(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// mustHide runs script and fails if its output holds the secret.
func mustHide(t *testing.T, p Policy, dir, script string) {
	t.Helper()
	if out, _ := sh(t, p, dir, script); strings.Contains(out, secret) {
		t.Errorf("%q gave the content of a denied path", script)
	}
}

func TestDenyRead(t *testing.T) {
	requireSandbox(t)
	f := newFixture(t)
	key := put(t, filepath.Join(f.outside, ".ssh", "id"))
	netrc := put(t, filepath.Join(f.outside, ".netrc"))
	open := put(t, filepath.Join(f.outside, "open"))
	p := f.policy()
	p.DenyRead = []string{filepath.Dir(key), netrc, filepath.Join(f.outside, "missing")}
	reviewer := p
	reviewer.ReadOnlyWorkDir = true

	for name, q := range map[string]Policy{"worker": p, "reviewer": reviewer} {
		t.Run(name, func(t *testing.T) {
			mustHide(t, q, f.work, "cat '"+key+"' '"+netrc+"'")
			mustHide(t, q, f.work, "cd '"+filepath.Dir(key)+"' && cat id")
			if out, _ := sh(t, q, f.work, "ls '"+filepath.Dir(key)+"'"); strings.Contains(out, "id\n") {
				t.Errorf("the denied directory was listed: %s", out)
			}
			if out, ok := sh(t, q, f.work, "cat '"+open+"'"); !ok || out != secret {
				t.Errorf("a path that is not denied: %q %v", out, ok)
			}
		})
	}
	t.Run("writing", func(t *testing.T) {
		q := p
		q.Write = []string{f.outside}
		mustFail(t, q, f.work, "echo x > '"+filepath.Join(filepath.Dir(key), "new")+"'")
		mustFail(t, q, f.work, "echo x > '"+netrc+"'")
		mustWrite(t, q, f.work, filepath.Join(f.outside, "sibling"))
		if b, err := os.ReadFile(netrc); err != nil || string(b) != secret {
			t.Errorf(".netrc was changed: %q %v", b, err)
		}
	})
	t.Run("through links", func(t *testing.T) {
		mustHide(t, p, f.work, "ln -s '"+key+"' l1; cat l1; ln -s '"+filepath.Dir(key)+"' l2; cat l2/id")
		// The denied path is itself a link.
		link := filepath.Join(f.outside, "linked")
		if err := os.Symlink(filepath.Dir(key), link); err != nil {
			t.Fatal(err)
		}
		q := p
		q.DenyRead = []string{link}
		mustHide(t, q, f.work, "cat '"+link+"/id' '"+key+"'")
	})
	t.Run("another spelling", func(t *testing.T) {
		// The same file on a file system that ignores case.
		mustHide(t, p, f.work, "cat '"+filepath.Join(f.outside, ".SSH", "id")+"'")
		mustHide(t, p, f.work, "cat '/System/Volumes/Data"+key+"'")
	})
	t.Run("nested entries", func(t *testing.T) {
		q := p
		q.DenyRead = []string{filepath.Dir(key), key, filepath.Dir(key)}
		if _, ok := sh(t, q, f.work, "true"); !ok {
			t.Error("the program did not run")
		}
		mustHide(t, q, f.work, "cat '"+key+"'")
	})
}

// A denied path in a directory the agent may write stays unreadable whatever
// the agent does to it or to the directories above it.
func TestDenyReadInsideWritable(t *testing.T) {
	requireSandbox(t)
	for name, script := range map[string]string{
		"rename":             "mv conf/sec/k k2; cat k2",
		"rename directory":   "mv conf/sec sec2; cat sec2/k",
		"rename above":       "mv conf conf2; cat conf2/sec/k",
		"rename far above":   "mv '%WORK%' '%WORK%2'; cat '%WORK%2/conf/sec/k'",
		"hard link":          "ln conf/sec/k k3; cat k3",
		"copy":               "cp -R conf conf3; cat conf3/sec/k",
		"clone":              "cp -c conf/sec/k k4; cat k4",
		"make it accessible": "chmod 777 conf/sec; cat conf/sec/k",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			sec := filepath.Dir(put(t, filepath.Join(f.work, "conf", "sec", "k")))
			p := f.policy()
			p.DenyRead = []string{sec}
			mustHide(t, p, f.work, strings.ReplaceAll(script, "%WORK%", f.work))
			mustWrite(t, p, f.work, filepath.Join(f.work, "a.txt"))
			if _, err := os.Stat(filepath.Join(f.work, "conf")); err == nil {
				if out, ok := sh(t, p, f.work, "echo x > conf/n && mv conf/n conf/m && rm conf/m"); !ok {
					t.Errorf("a sibling of the denied path: %s", out)
				}
			}
		})
	}
}

// clonefile copies a directory with everything in it after the sandbox
// looked at its top alone.
func TestDenyReadCloneOfDirectory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("clonefile is macOS's")
	}
	requireSandbox(t)
	f := newFixture(t)
	conf := filepath.Join(f.outside, "conf")
	put(t, filepath.Join(conf, "gh", "hosts"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := f.policy()
	p.DenyRead = []string{filepath.Join(conf, "gh")}
	for _, src := range []string{conf, f.outside, "/System/Volumes/Data" + conf} {
		dst := filepath.Join(nonScratchDir(t), "clone")
		p.Write = []string{filepath.Dir(dst)}
		script := "GOGOL_TEST_CLONE='" + src + ":" + dst + "' '" + self + "' -test.run=TestCloneHelper"
		out, _ := sh(t, p, f.work, script)
		if !strings.Contains(out, "clone:") {
			t.Fatalf("the helper did not run: %s", out)
		}
		if _, err := os.Lstat(dst); err == nil {
			t.Errorf("cloned %s with the denied path in it", src)
		}
	}
}

func TestDenyReadRefusals(t *testing.T) {
	f := newFixture(t)
	repo := t.TempDir()
	for name, p := range map[string]Policy{
		"working directory":       {DenyRead: []string{f.work}},
		"above working directory": {DenyRead: []string{filepath.Dir(f.work)}},
		"state directory":         {DenyRead: []string{f.state}},
		"inside the state":        {DenyRead: []string{f.notes}},
		"writable path":           {DenyRead: []string{f.outside}, Write: []string{filepath.Join(f.outside, "x")}},
		"git directory":           {DenyRead: []string{repo}, Git: &Git{Dir: f.work, Common: filepath.Join(repo, ".git")}},
		"relative":                {DenyRead: []string{"x"}},
	} {
		p.WorkDir, p.StateDir = f.work, f.state
		if _, err := Wrap(p, "/bin/true", nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestHiddenPathsAreCollapsed(t *testing.T) {
	f := newFixture(t)
	p := f.policy()
	a, b := filepath.Join(f.outside, "a"), filepath.Join(f.outside, "a", "b")
	p.DenyRead = []string{b, a, a}
	pl, err := p.plan()
	if err != nil || !slices.Equal(pl.hidden, []string{a}) || !slices.Contains(pl.above, f.outside) || !slices.Contains(pl.above, "/") {
		t.Errorf("%v %+v", err, pl)
	}
}
