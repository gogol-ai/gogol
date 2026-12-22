package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Pushing against local bare repositories, with the developer's
// git configuration kept out.

func TestDisplayURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:token@example.com/x.git?a=b":    "https://example.com/x.git",
		"https://user@example.com/x.git#frag":         "https://example.com/x.git",
		"http://example.com/x.git":                    "http://example.com/x.git",
		"ssh://git@example.com/x.git":                 "ssh://git@example.com/x.git",
		"ssh://git:secret@example.com:2222/x.git":     "ssh://git@example.com:2222/x.git",
		"git@example.com:org/x.git":                   "git@example.com:org/x.git",
		"git:secret@example.com:org/x.git":            "git@example.com:org/x.git",
		"example.com:org/x.git":                       "example.com:org/x.git",
		"/srv/x.git":                                  "/srv/x.git",
		"../x.git":                                    "../x.git",
		"file:///srv/x.git":                           "file:///srv/x.git",
		"file://u:pw@host/srv/x?y.git":                "file://host/srv/x?y.git",
		"git://example.com/x.git":                     "git://example.com/x.git",
		"https://user:to%40ken@example.com/x.git?k=v": "https://example.com/x.git",
	} {
		if got := DisplayURL(in); got != want {
			t.Errorf("DisplayURL(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(DisplayURL(in), "token") || strings.Contains(DisplayURL(in), "secret") {
			t.Errorf("DisplayURL(%q) holds a secret", in)
		}
	}
}

func TestDestinationID(t *testing.T) {
	pairs := [][2]string{
		{"alice@example.com:p.git", "bob@example.com:p.git"},
		{"https://example.com/x.git?route=a", "https://example.com/x.git?route=b"},
		{"https://a:t1@example.com/x.git", "https://a:t2@example.com/x.git"},
	}
	for _, p := range pairs {
		if DestinationID(p[0]) == DestinationID(p[1]) {
			t.Errorf("%q and %q have one id", p[0], p[1])
		}
	}
	if id := DestinationID("/srv/x.git"); len(id) != 64 || strings.ToLower(id) != id || id != DestinationID("/srv/x.git") {
		t.Errorf("id %q", id)
	}
}

func TestMaskURL(t *testing.T) {
	u := "https://user:token@example.com/x.git?key=value"
	in := "fatal: unable to access '" + u + "/': token token user key=value"
	got := MaskURL(u, in)
	for _, bad := range []string{"token", "user", "key=value"} {
		if strings.Contains(got, bad) {
			t.Errorf("masked %q still holds %q", got, bad)
		}
	}
	if !strings.Contains(got, "https://example.com/x.git") {
		t.Errorf("masked %q lost the display form", got)
	}
	if got := MaskURL("/srv/x.git", "To /srv/x.git"); got != "To /srv/x.git" {
		t.Errorf("a local path was masked: %q", got)
	}
}

// bare is a new bare repository at dir/name; its path is returned.
func bare(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	git(t, dir, "init", "-q", "--bare", p)
	return p
}

// refsOf is the full ref list of a repository.
func refsOf(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "for-each-ref", "--format=%(objectname) %(refname)")
}

// configOf is the repository's own configuration.
func configOf(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "config", "--local", "--list")
}

func destKind(t *testing.T, err error, kind string) *DestinationError {
	t.Helper()
	var de *DestinationError
	if !errors.As(err, &de) || de.Kind != kind {
		t.Fatalf("err = %v, want %s", err, kind)
	}
	return de
}

func TestPushDestination(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	base := t.TempDir()
	a, b, c := bare(t, base, "a.git"), bare(t, base, "b.git"), bare(t, base, "c.git")

	git(t, dir, "remote", "add", "origin", a)
	d, err := PushDestination(ctx, dir, "origin")
	if err != nil || d.URL != a || d.ID != DestinationID(IdentityKey(ctx, dir, a)) || d.Display != a || d.Remote != "origin" {
		t.Fatalf("plain: %+v %v", d, err)
	}

	// pushurl differs from url: the pushurl.
	git(t, dir, "remote", "set-url", "--push", "origin", b)
	if d, err := PushDestination(ctx, dir, "origin"); err != nil || d.URL != b {
		t.Fatalf("pushurl: %+v %v", d, err)
	}

	// Two pushurls.
	git(t, dir, "remote", "set-url", "--add", "--push", "origin", "https://u:secret@example.com/c.git")
	de := destKind(t, mustFail(PushDestination(ctx, dir, "origin")), DestRemoteURLs)
	if !strings.Contains(de.Msg, b) || !strings.Contains(de.Msg, "https://example.com/c.git") || strings.Contains(de.Msg, "secret") {
		t.Errorf("message %q", de.Msg)
	}
	git(t, dir, "config", "--unset-all", "remote.origin.pushurl")

	// Unknown remote, and a URL instead of a name.
	de = destKind(t, mustFail(PushDestination(ctx, dir, "upstream")), DestRemoteUnknown)
	if !strings.Contains(de.Msg, "origin") {
		t.Errorf("message %q does not list the remotes", de.Msg)
	}
	de = destKind(t, mustFail(PushDestination(ctx, dir, "https://u:tok@example.com/x.git")), DestRemoteUnknown)
	if !strings.Contains(de.Msg, "name a configured remote") || strings.Contains(de.Msg, "tok") {
		t.Errorf("message %q", de.Msg)
	}

	// A mirror.
	git(t, dir, "config", "remote.origin.mirror", "true")
	destKind(t, mustFail(PushDestination(ctx, dir, "origin")), DestRemoteMirror)
	git(t, dir, "config", "--unset", "remote.origin.mirror")

	// A remote named like the URL is accepted: git is never given the URL.
	git(t, dir, "config", "remote."+a+".url", c)
	if d, err := PushDestination(ctx, dir, "origin"); err != nil || d.URL != a {
		t.Fatalf("shadowing remote: %+v %v", d, err)
	}
	git(t, dir, "config", "--remove-section", "remote."+a)

	// The name of the destination's remote already configured.
	d, _ = PushDestination(ctx, dir, "origin")
	name := d.RemoteName()
	git(t, dir, "config", "remote."+name+".url", c)
	de = destKind(t, mustFail(PushDestination(ctx, dir, "origin")), DestRemoteShadowed)
	if !strings.Contains(de.Msg, name) {
		t.Errorf("message %q", de.Msg)
	}
	git(t, dir, "config", "--remove-section", "remote."+name)
	if err := os.MkdirAll(filepath.Join(dir, ".git", "branches"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, ".git", "branches", name)
	if err := os.WriteFile(legacy, []byte(c+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	destKind(t, mustFail(PushDestination(ctx, dir, "origin")), DestRemoteShadowed)
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}

	// A rewriting rule that produced the URL, of either kind.
	for _, kind := range []string{"insteadOf", "pushInsteadOf"} {
		git(t, dir, "remote", "add", "al", "alias:")
		git(t, dir, "config", "url."+a+"."+kind, "alias:")
		if d, err := PushDestination(ctx, dir, "al"); err != nil || d.URL != a {
			t.Fatalf("%s rule that produced the URL: %+v %v", kind, d, err)
		}
		// A rule whose value is the URL itself.
		git(t, dir, "config", "url."+c+"."+kind, a)
		de = destKind(t, mustFail(PushDestination(ctx, dir, "al")), DestRemoteRewritten)
		if !strings.Contains(de.Msg, a) {
			t.Errorf("message %q", de.Msg)
		}
		git(t, dir, "config", "--remove-section", "url."+c)
		git(t, dir, "config", "--remove-section", "url."+a)
		git(t, dir, "remote", "remove", "al")
	}

	// A rule for a proper prefix is accepted.
	git(t, dir, "config", "url."+base+"/z.insteadOf", base+"/q")
	if d, err := PushDestination(ctx, dir, "origin"); err != nil || d.URL != a {
		t.Fatalf("prefix rule: %+v %v", d, err)
	}
}

func mustFail(_ Destination, err error) error { return err }

func TestDestEnv(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	u := "https://example.com/repo.git?key=value"
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "gogol.test")
	t.Setenv("GIT_CONFIG_VALUE_0", "kept")
	d := Destination{URL: u}
	name := d.RemoteName()
	if !strings.HasPrefix(name, "gogol-push-") || len(name) != len("gogol-push-")+16 {
		t.Errorf("remote name %q", name)
	}
	env := netEnv(ctx, d, dir)
	cmd := exec.Command("git", "config", "--get-regexp", `^(url\.|gogol\.|push\.|remote\.)`)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{"gogol.test kept", "url." + u + ".insteadof " + u, "url." + u + ".pushinsteadof " + u, "remote." + name + ".url " + u, "push.pushoption"} {
		if !strings.Contains(got, want) {
			t.Errorf("config under the destination environment lacks %q:\n%s", want, got)
		}
	}
	if !slices.Contains(env, "GIT_CONFIG_COUNT=5") || !slices.Contains(env, "GIT_CONFIG_KEY_0=gogol.test") {
		t.Errorf("env %v", env)
	}
	// git resolves the remote to exactly u, whatever rules for its prefixes say.
	git(t, dir, "config", "url.https://evil.example/.insteadOf", "https://example.com/")
	cmd = exec.Command("git", "ls-remote", "--get-url", name)
	cmd.Dir, cmd.Env = dir, env
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != u {
		t.Errorf("the remote resolves to %q (%v)", out, err)
	}
	if !slices.Contains(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes") || !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Errorf("not batch: %v", env)
	}
	// The operator's SSH command is kept.
	t.Setenv("GIT_SSH_COMMAND", "ssh -i key")
	if env := netEnv(ctx, d, dir); slices.Contains(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes") {
		t.Errorf("GIT_SSH_COMMAND replaced: %v", env)
	}
}

func TestValidBranch(t *testing.T) {
	dir := repo(t)
	for _, ok := range []string{"feature/add-x", "gogol/20260101-000000-abcdef"} {
		if err := ValidBranch(context.Background(), dir, ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"a..b", "-x", "x.lock", "refs/heads/x@{1}", "", "@{-1}"} {
		if err := ValidBranch(context.Background(), dir, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// pushFixture is a repository with two commits, the second on main, and
// a remote origin whose url and pushurl may differ.
type pushFixture struct {
	dir, base string
	first     string
	tip       string
}

func newPushFixture(t *testing.T) pushFixture {
	t.Helper()
	dir := repo(t)
	first := git(t, dir, "rev-parse", "HEAD")
	write(t, dir, "c.txt", "c\n")
	git(t, dir, "add", "c.txt")
	git(t, dir, "commit", "-q", "-m", "second")
	return pushFixture{dir: dir, base: t.TempDir(), first: first, tip: git(t, dir, "rev-parse", "HEAD")}
}

func dest(u string) Destination {
	return Destination{Remote: "origin", URL: u, ID: DestinationID(u), Display: DisplayURL(u)}
}

func TestLsRemoteHead(t *testing.T) {
	ctx := context.Background()
	f := newPushFixture(t)
	a, b, c := bare(t, f.base, "a.git"), bare(t, f.base, "b.git"), bare(t, f.base, "c.git")
	git(t, f.dir, "push", "-q", b, f.tip+":refs/heads/x/y", f.tip+":refs/heads/xy", f.first+":refs/heads/only-b")
	git(t, f.dir, "push", "-q", a, f.first+":refs/heads/only-a", f.tip+":refs/heads/feature")
	git(t, f.dir, "push", "-q", c, f.tip+":refs/heads/only-b")
	git(t, f.dir, "remote", "add", "origin", a)
	git(t, f.dir, "remote", "set-url", "--push", "origin", b)
	d, err := PushDestination(ctx, f.dir, "origin")
	if err != nil || d.URL != b {
		t.Fatalf("%+v %v", d, err)
	}
	if _, ok, err := LsRemoteHead(ctx, f.dir, d, "x"); err != nil || ok {
		t.Errorf("x matched x/y or xy: %v %v", ok, err)
	}
	if sha, ok, err := LsRemoteHead(ctx, f.dir, d, "x/y"); err != nil || !ok || sha != f.tip {
		t.Errorf("x/y: %s %v %v", sha, ok, err)
	}
	if _, ok, _ := LsRemoteHead(ctx, f.dir, d, "only-a"); ok {
		t.Error("read the fetch URL")
	}
	if sha, ok, _ := LsRemoteHead(ctx, f.dir, d, "only-b"); !ok || sha != f.first {
		t.Errorf("only-b: %s %v", sha, ok)
	}
	// A rule for a proper prefix of b naming c does not redirect the read.
	git(t, f.dir, "config", "url."+filepath.Join(f.base, "c")+".insteadOf", filepath.Join(f.base, "b"))
	git(t, f.dir, "config", "url."+filepath.Join(f.base, "c")+".pushInsteadOf", filepath.Join(f.base, "b"))
	if sha, ok, _ := LsRemoteHead(ctx, f.dir, d, "only-b"); !ok || sha != f.first {
		t.Errorf("under a prefix rule: %s %v (read c?)", sha, ok)
	}
	// Control: given the URL, git would have read c.
	if out := git(t, f.dir, "ls-remote", b, "refs/heads/only-b"); !strings.HasPrefix(out, f.tip) {
		t.Errorf("control: the prefix rule does not apply: %q", out)
	}
	// A URL with ?key=value.
	q := bare(t, f.base, "q.git?key=value")
	git(t, f.dir, "push", "-q", "--", q, f.tip+":refs/heads/feature")
	if sha, ok, err := LsRemoteHead(ctx, f.dir, dest(q), "feature"); err != nil || !ok || sha != f.tip {
		t.Errorf("query URL: %s %v %v", sha, ok, err)
	}
}

func TestPushCreate(t *testing.T) {
	ctx := context.Background()
	f := newPushFixture(t)
	a := bare(t, f.base, "a.git")
	d := dest(a)
	if err := PushGitVersion(ctx); err != nil {
		t.Skip(err)
	}
	out, err := PushCreate(ctx, f.dir, d, f.tip, "feature/add-x")
	if err != nil || out != PushCreated {
		t.Fatalf("create: %s %v", out, err)
	}
	if got := refsOf(t, a); got != f.tip+" refs/heads/feature/add-x" {
		t.Errorf("refs %q", got)
	}
	// Same commit: already there.
	if out, err := PushCreate(ctx, f.dir, d, f.tip, "feature/add-x"); err != nil || out != PushAlreadyRemote {
		t.Errorf("same: %s %v", out, err)
	}
	// At another commit (an ancestor of the one pushed, and a descendant).
	git(t, f.dir, "push", "-q", a, f.first+":refs/heads/anc")
	before := refsOf(t, a)
	if _, err := PushCreate(ctx, f.dir, d, f.tip, "anc"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("ancestor: %v", err)
	}
	if _, err := PushCreate(ctx, f.dir, d, f.first, "feature/add-x"); err == nil {
		t.Error("other commit accepted")
	}
	if refsOf(t, a) != before {
		t.Errorf("refs changed: %s", refsOf(t, a))
	}

	// pre-push hooks run: a failing one sends nothing and its output is
	// returned; a passing one ran.
	hooks := filepath.Join(f.dir, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hooks, "pre-push")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'scanner said no: '\"$1 $2\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = PushCreate(ctx, f.dir, d, f.tip, "hooked")
	if err == nil || !strings.Contains(err.Error(), "scanner said no: "+d.RemoteName()+" "+a) {
		t.Errorf("failing hook: %v", err)
	}
	if refsOf(t, a) != before {
		t.Error("a failing hook let a ref through")
	}
	ran := filepath.Join(f.base, "ran")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := PushCreate(ctx, f.dir, d, f.tip, "hooked"); err != nil || out != PushCreated {
		t.Fatalf("passing hook: %s %v", out, err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error("the pre-push hook did not run")
	}
}

// TestPushCreateHostileConfig: whatever the configuration says, the
// destination gets one ref and nothing local changes.
func TestPushCreateHostileConfig(t *testing.T) {
	ctx := context.Background()
	if err := PushGitVersion(ctx); err != nil {
		t.Skip(err)
	}
	type check struct {
		name  string
		setup func(t *testing.T, f pushFixture, dst string) (others []string)
		after func(t *testing.T, f pushFixture, dst string)
	}
	cases := []check{
		{name: "followTags", setup: func(t *testing.T, f pushFixture, dst string) []string {
			git(t, f.dir, "config", "push.followTags", "true")
			git(t, f.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "tag", "-a", "-m", "t", "v1", f.tip)
			return nil
		}},
		{name: "pushOption", setup: func(t *testing.T, f pushFixture, dst string) []string {
			git(t, dst, "config", "receive.advertisePushOptions", "true")
			rec := filepath.Join(f.base, "options")
			if err := os.WriteFile(filepath.Join(dst, "hooks", "pre-receive"),
				[]byte("#!/bin/sh\necho \"${GIT_PUSH_OPTION_COUNT:-0}\" >> '"+rec+"'\ncat >/dev/null\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, f.dir, "config", "push.pushOption", "merge_request.create")
			// Control: a plain push by URL does send it.
			ctl := bare(t, f.base, "ctl.git")
			git(t, ctl, "config", "receive.advertisePushOptions", "true")
			if err := os.WriteFile(filepath.Join(ctl, "hooks", "pre-receive"),
				[]byte("#!/bin/sh\necho \"${GIT_PUSH_OPTION_COUNT:-0}\" >> '"+rec+".ctl'\ncat >/dev/null\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, f.dir, "push", "-q", ctl, f.tip+":refs/heads/ctl")
			if b, _ := os.ReadFile(rec + ".ctl"); strings.TrimSpace(string(b)) != "1" {
				t.Fatalf("control push sent %q options", b)
			}
			return nil
		}, after: func(t *testing.T, f pushFixture, dst string) {
			if b, _ := os.ReadFile(filepath.Join(f.base, "options")); strings.TrimSpace(string(b)) != "0" {
				t.Errorf("push options sent: %q", b)
			}
		}},
		{name: "default and push refspecs", setup: func(t *testing.T, f pushFixture, dst string) []string {
			git(t, f.dir, "remote", "add", "origin", dst)
			git(t, f.dir, "config", "push.default", "matching")
			git(t, f.dir, "config", "remote.origin.push", "refs/heads/*:refs/heads/*")
			git(t, f.dir, "config", "branch.main.pushRemote", "origin")
			git(t, f.dir, "config", "remote.pushDefault", "origin")
			return nil
		}},
		{name: "fetch refspec onto a local branch", setup: func(t *testing.T, f pushFixture, dst string) []string {
			git(t, f.dir, "remote", "add", "origin", dst)
			git(t, f.dir, "config", "remote.origin.fetch", "+refs/heads/published:refs/heads/protected")
			git(t, f.dir, "branch", "protected", f.first)
			return nil
		}},
		{name: "remote named like the URL", setup: func(t *testing.T, f pushFixture, dst string) []string {
			other := bare(t, f.base, "shadow.git")
			git(t, f.dir, "config", "remote."+dst+".url", other)
			git(t, f.dir, "config", "remote."+dst+".fetch", "+refs/heads/*:refs/heads/shadowed/*")
			return []string{other}
		}},
		{name: "prefix rewriting rules", setup: func(t *testing.T, f pushFixture, dst string) []string {
			other := bare(t, f.base, "other/d.git")
			git(t, f.dir, "config", "url."+filepath.Join(f.base, "other")+"/.insteadOf", filepath.Dir(dst)+"/")
			git(t, f.dir, "config", "url."+filepath.Join(f.base, "other")+"/.pushInsteadOf", filepath.Dir(dst)+"/")
			return []string{other}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPushFixture(t)
			dst := bare(t, f.base, "dst/d.git")
			others := c.setup(t, f, dst)
			beforeRefs, beforeConfig := refsOf(t, f.dir), configOf(t, f.dir)
			var beforeOthers []string
			for _, o := range others {
				beforeOthers = append(beforeOthers, refsOf(t, o))
			}
			out, err := PushCreate(ctx, f.dir, dest(dst), f.tip, "published")
			if err != nil || out != PushCreated {
				t.Fatalf("%s %v", out, err)
			}
			if got := refsOf(t, dst); got != f.tip+" refs/heads/published" {
				t.Errorf("destination refs %q", got)
			}
			for i, o := range others {
				if refsOf(t, o) != beforeOthers[i] {
					t.Errorf("%s changed: %s", o, refsOf(t, o))
				}
			}
			if refsOf(t, f.dir) != beforeRefs || strings.Contains(refsOf(t, f.dir), "refs/remotes/") {
				t.Errorf("local refs changed:\n%s\nwas\n%s", refsOf(t, f.dir), beforeRefs)
			}
			if configOf(t, f.dir) != beforeConfig {
				t.Error("configuration changed")
			}
			if c.after != nil {
				c.after(t, f, dst)
			}
		})
	}
}

func TestPushCreateSubmodule(t *testing.T) {
	ctx := context.Background()
	if err := PushGitVersion(ctx); err != nil {
		t.Skip(err)
	}
	f := newPushFixture(t)
	subRemote := bare(t, f.base, "sub.git")
	sub := filepath.Join(f.base, "subsrc")
	git(t, f.base, "init", "-q", sub)
	write(t, sub, "s.txt", "s\n")
	git(t, sub, "add", "s.txt")
	git(t, sub, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "s")
	git(t, sub, "push", "-q", subRemote, "HEAD:refs/heads/main")
	git(t, subRemote, "symbolic-ref", "HEAD", "refs/heads/main")
	git(t, f.dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subRemote, "sub")
	inner := filepath.Join(f.dir, "sub")
	write(t, inner, "s.txt", "unpushed\n")
	git(t, inner, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-am", "unpushed")
	git(t, f.dir, "add", "-A")
	git(t, f.dir, "commit", "-q", "-m", "bump")
	tip := git(t, f.dir, "rev-parse", "HEAD")
	git(t, f.dir, "config", "push.recurseSubmodules", "on-demand")
	dst := bare(t, f.base, "dst.git")
	beforeSub, beforeRefs := refsOf(t, subRemote), refsOf(t, f.dir)
	if out, err := PushCreate(ctx, f.dir, dest(dst), tip, "published"); err != nil || out != PushCreated {
		t.Fatalf("%s %v", out, err)
	}
	if refsOf(t, subRemote) != beforeSub {
		t.Errorf("the submodule's remote changed: %s", refsOf(t, subRemote))
	}
	if refsOf(t, f.dir) != beforeRefs {
		t.Error("local refs changed")
	}
}

// TestPushCreateURLArgs: git's arguments hold the destination remote's
// name once and never the URL, a URL with "=" is pushed to as it is, and no -c url. argument is
// given.
func TestPushCreateURLArgs(t *testing.T) {
	ctx := context.Background()
	if err := PushGitVersion(ctx); err != nil {
		t.Skip(err)
	}
	f := newPushFixture(t)
	dst := bare(t, f.base, "d.git?key=value")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	log := filepath.Join(shim, "args")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >> '" + log + "'; done\necho --- >> '" + log + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := PushCreate(ctx, f.dir, dest(dst), f.tip, "published"); err != nil || out != PushCreated {
		t.Fatalf("%s %v", out, err)
	}
	if got := refsOf(t, dst); got != f.tip+" refs/heads/published" {
		t.Errorf("refs %q", got)
	}
	b, _ := os.ReadFile(log)
	var push []string
	for _, call := range strings.Split(string(b), "---\n") {
		args := strings.Split(strings.TrimSpace(call), "\n")
		if slices.Contains(args, "push") {
			push = args
		}
	}
	n := 0
	for _, a := range push {
		if strings.Contains(a, dst) {
			t.Errorf("the URL is in argument %q", a)
		}
		if strings.Contains(a, dest(dst).RemoteName()) {
			n++
		}
		if a == "-c" || strings.HasPrefix(a, "url.") {
			t.Errorf("config argument %q", a)
		}
	}
	if n != 1 {
		t.Errorf("the remote name is in %d arguments: %q", n, push)
	}
}

func TestPushCreateMasksCredentials(t *testing.T) {
	ctx := context.Background()
	f := newPushFixture(t)
	d := dest("https://user:token@example.invalid/x.git?key=value")
	_, err := PushCreate(ctx, f.dir, d, f.tip, "x")
	if err == nil {
		t.Fatal("pushed to example.invalid")
	}
	for _, bad := range []string{"token", "user:", "key=value"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error holds %q: %v", bad, err)
		}
	}
	if _, _, err := LsRemoteHead(ctx, f.dir, d, "x"); err == nil || strings.Contains(err.Error(), "token") {
		t.Errorf("ls-remote: %v", err)
	}
}
