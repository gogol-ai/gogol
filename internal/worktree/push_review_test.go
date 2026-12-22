//go:build unix

package worktree

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// Local destinations are what git reaches: the transport URL is given to
// git as it is, and the identity is the git directory git opens.

func commitIn(t *testing.T, dir string) string {
	t.Helper()
	git(t, dir, "-c", "user.name=op", "-c", "user.email=op@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	return git(t, dir, "rev-parse", "HEAD")
}

// realDir is p with links resolved.
func realDir(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A relative push URL is taken from the checkout's top: the same spelling
// in two clones is two destinations, and every spelling of one repository
// is one.
func TestPushDestinationLocalPaths(t *testing.T) {
	ctx := context.Background()
	base := realDir(t, t.TempDir())
	one, two := filepath.Join(base, "one", "repo"), filepath.Join(base, "two", "repo")
	for _, d := range []string{one, two} {
		os.MkdirAll(d, 0o755)
		git(t, d, "init", "-q")
		bare(t, filepath.Dir(d), "origin.git")
		git(t, d, "remote", "add", "origin", "../origin.git")
	}
	d1, err := PushDestination(ctx, one, "origin")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := PushDestination(ctx, two, "origin")
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(base, "one", "origin.git")
	if d1.URL != "../origin.git" || d1.Display != "../origin.git" || d1.ID != DestinationID("file://"+abs) {
		t.Errorf("relative: %+v", d1)
	}
	if d1.ID == d2.ID {
		t.Error("the same relative URL in two clones has one identity")
	}
	for name, u := range map[string]string{"abs": abs, "file": "file://" + abs, "host": "file://elsewhere" + abs,
		"dot": abs + "/.", "pct": "file://" + strings.ReplaceAll(abs, "/", "%2F")} {
		git(t, one, "remote", "add", name, u)
		if d, err := PushDestination(ctx, one, name); err != nil || d.ID != d1.ID || d.URL != u {
			t.Errorf("%s: %+v %v", name, d, err)
		}
	}
	sha := commitIn(t, one)
	if out, err := PushCreate(ctx, one, d1, sha, "b"); err != nil || out != PushCreated {
		t.Fatalf("push: %s %v", out, err)
	}
	if got, ok, err := LsRemoteHead(ctx, one, d1, "b"); err != nil || !ok || got != sha {
		t.Errorf("read back: %s %v %v", got, ok, err)
	}
	if refsOf(t, filepath.Join(base, "two", "origin.git")) != "" {
		t.Error("the other clone's origin got the branch")
	}
}

// Review P1: a link followed by ".." is resolved through the link, as git
// resolves it, never cleaned away.
func TestPushDestinationLinkDotDot(t *testing.T) {
	ctx := context.Background()
	base := realDir(t, t.TempDir())
	dir := filepath.Join(base, "w")
	os.MkdirAll(dir, 0o755)
	git(t, dir, "init", "-q")
	os.MkdirAll(filepath.Join(base, "real", "sub"), 0o755)
	target := bare(t, filepath.Join(base, "real"), "t.git")
	decoy := bare(t, base, "t.git") // where a lexical clean of the URL lands
	if err := os.Symlink(filepath.Join(base, "real", "sub"), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "remote", "add", "origin", "../link/../t.git")
	d, err := PushDestination(ctx, dir, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if d.URL != "../link/../t.git" || d.ID != DestinationID("file://"+target) {
		t.Errorf("destination %+v, want the identity of %s", d, target)
	}
	sha := commitIn(t, dir)
	if out, err := PushCreate(ctx, dir, d, sha, "b"); err != nil || out != PushCreated {
		t.Fatalf("push: %s %v", out, err)
	}
	if refsOf(t, target) != sha+" refs/heads/b" || refsOf(t, decoy) != "" {
		t.Errorf("target %q decoy %q", refsOf(t, target), refsOf(t, decoy))
	}
	if got, ok, err := LsRemoteHead(ctx, dir, d, "b"); err != nil || !ok || got != sha {
		t.Errorf("read back: %s %v %v", got, ok, err)
	}
}

// Review P1: in a file:// URL git takes "?" and "#" as part of the path
// and decodes escapes; the identity, display and transfer follow it.
func TestPushDestinationFileURLPath(t *testing.T) {
	ctx := context.Background()
	base := realDir(t, t.TempDir())
	dir := filepath.Join(base, "w")
	os.MkdirAll(dir, 0o755)
	git(t, dir, "init", "-q")
	sha := commitIn(t, dir)
	for i, c := range []struct{ name, url, decoy string }{
		{"q?x.git", "file://" + base + "/q?x.git", "q"},
		{"h#x.git", "file://" + base + "/h#x.git", "h"},
		{"p x.git", "file://" + base + "/p%20x.git", "p%20x.git"},
	} {
		target := bare(t, base, c.name)
		decoy := bare(t, base, c.decoy)
		remote := "r" + string(rune('a'+i))
		git(t, dir, "remote", "add", remote, c.url)
		d, err := PushDestination(ctx, dir, remote)
		if err != nil {
			t.Fatal(err)
		}
		if d.URL != c.url || d.Display != c.url || d.ID != DestinationID("file://"+target) {
			t.Errorf("%s: %+v", c.name, d)
		}
		if out, err := PushCreate(ctx, dir, d, sha, "b"); err != nil || out != PushCreated {
			t.Fatalf("%s: push: %s %v", c.name, out, err)
		}
		if refsOf(t, target) != sha+" refs/heads/b" || refsOf(t, decoy) != "" {
			t.Errorf("%s: target %q decoy %q", c.name, refsOf(t, target), refsOf(t, decoy))
		}
		if got := MaskURL(c.url, "x "+c.url); got != "x "+c.url {
			t.Errorf("%s: the path was masked: %q", c.name, got)
		}
	}
}

// Review P2: a remote that is the repository itself, its git directory or
// one of its worktrees, by any spelling, a file:// URL with any host and
// a path through a link included, is refused.
func TestPushDestinationSelf(t *testing.T) {
	ctx := context.Background()
	dir := realDir(t, repo(t))
	wt := filepath.Join(realDir(t, t.TempDir()), "wt")
	git(t, dir, "worktree", "add", "-q", "-b", "side", wt)
	gitDir := git(t, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	os.MkdirAll(filepath.Join(dir, "d"), 0o755)
	links := realDir(t, t.TempDir())
	os.MkdirAll(filepath.Join(dir, "d", "e"), 0o755)
	if err := os.Symlink(filepath.Join(dir, "d", "e"), filepath.Join(links, "l")); err != nil {
		t.Fatal(err)
	}
	for name, u := range map[string]string{"dot": ".", "abs": dir, "file": "file://" + dir, "anyhost": "file://evil.example" + dir,
		"localhost": "file://localhost" + dir, "worktree": wt, "gitdir": gitDir, "sub": "./d/..", "pct": "file://" + dir + "%2F.",
		"link": filepath.Join(links, "l") + "/../.."} {
		git(t, dir, "remote", "add", name, u)
		destKind(t, mustFail(PushDestination(ctx, dir, name)), DestRemoteSelf)
	}
	// From the linked worktree too.
	destKind(t, mustFail(PushDestination(ctx, wt, "abs")), DestRemoteSelf)
	// Another repository nearby is not the same one.
	other := bare(t, t.TempDir(), "other.git")
	git(t, dir, "remote", "add", "other", other)
	if _, err := PushDestination(ctx, dir, "other"); err != nil {
		t.Errorf("other: %v", err)
	}
}

func TestDisplayURLQueries(t *testing.T) {
	for in, want := range map[string]string{
		"ssh://git@example.com/x.git?token=s3cret":   "ssh://git@example.com/x.git",
		"git+ssh://git@example.com/x.git#s3cret":     "git+ssh://git@example.com/x.git",
		"https://example.com:99999/x.git?k=s3cretxx": "https://example.com:99999/x.git",
		"file://u:pw@host/srv/x.git?y":               "file://host/srv/x.git?y",
	} {
		if got := DisplayURL(in); got != want {
			t.Errorf("DisplayURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// Review P2: every secret is masked, however short, and the display form
// stays whole.
func TestMaskURLQueries(t *testing.T) {
	u := "https://example.com/x.git?token=s3cr%2Fet&v=1"
	got := MaskURL(u, "fatal: 'https://example.com/x.git/info/refs?service=git-upload-pack&token=s3cr%2Fet&v=1' s3cr/et s3cr%2Fet v=1 version 1 "+u)
	for _, bad := range []string{"s3cr", "token=", "v=1", "1"} {
		if strings.Contains(got, bad) {
			t.Errorf("masked %q still holds %q", got, bad)
		}
	}
	if !strings.HasSuffix(got, " https://example.com/x.git") {
		t.Errorf("the display form was not kept whole: %q", got)
	}
	// A secret that is also in the display form: masked elsewhere, the
	// display form kept.
	u = "https://ex:ex@ex.example/x.git"
	if got := MaskURL(u, u+" ex"); got != "https://ex.example/x.git ***" {
		t.Errorf("got %q", got)
	}
	// One net/url cannot parse (a bad port) is masked by hand.
	u = "https://alice:pa55word@example.com:99999/x.git?k=s3cretvalue"
	got = MaskURL(u, "fatal: alice pa55word s3cretvalue example.com:99999/x.git")
	for _, bad := range []string{"alice", "pa55word", "s3cretvalue"} {
		if strings.Contains(got, bad) {
			t.Errorf("masked %q still holds %q", got, bad)
		}
	}
	// ssh keeps its user, drops the query.
	u = "ssh://git@example.com/x.git?token=s3cretvalue"
	if got := MaskURL(u, "ssh: "+u+" s3cretvalue"); strings.Contains(got, "s3cretvalue") || !strings.Contains(got, "ssh://git@example.com/x.git") {
		t.Errorf("ssh: %q", got)
	}
}

// Review P2: the operator's trace settings do not reach git's output or a
// trace file: an HTTP trace would print the credentials git sends.
func TestNetCommandsDoNotTrace(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	tmp := t.TempDir()
	trace2 := filepath.Join(tmp, "trace2.json")
	git(t, dir, "config", "trace2.eventTarget", trace2)
	git(t, dir, "config", "trace2.normalTarget", trace2)
	for k, v := range map[string]string{"GIT_TRACE_CURL": "1", "GIT_CURL_VERBOSE": "1", "GIT_TRACE_REDACT": "0", "GIT_TRACE": "1",
		"GIT_TRACE_PACKET": "1"} {
		t.Setenv(k, v)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	u := strings.Replace(srv.URL, "http://", "http://alice:pa55word@", 1) + "/x.git"
	_, _, err := LsRemoteHead(ctx, dir, Destination{URL: u}, "main")
	if err == nil {
		t.Fatal("no error")
	}
	basic := base64.StdEncoding.EncodeToString([]byte("alice:pa55word"))
	for _, bad := range []string{basic, "pa55word", "Authorization", "trace:"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("the error holds %q: %s", bad, err)
		}
	}
	if _, err := os.Stat(trace2); err == nil {
		t.Error("a trace2 file was written")
	}
}

// No prompt: an askpass program the operator configured is not run, ssh is
// told never to ask one, and the command has no controlling terminal, also
// with an SSH command the operator chose.
func TestNetCommandsDoNotPrompt(t *testing.T) {
	ctx := context.Background()
	dir := repo(t)
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "asked")
	askpass := filepath.Join(tmp, "askpass")
	os.WriteFile(askpass, []byte("#!/bin/sh\ntouch "+marker+"\necho secret\n"), 0o755)
	t.Setenv("GIT_ASKPASS", askpass)
	t.Setenv("SSH_ASKPASS", askpass)
	git(t, dir, "config", "core.askPass", askpass)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	if _, _, err := LsRemoteHead(ctx, dir, Destination{URL: srv.URL + "/x.git"}, "main"); err == nil {
		t.Fatal("no error without credentials")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the operator's askpass program was run")
	}

	report := filepath.Join(tmp, "ssh.txt")
	ssh := filepath.Join(tmp, "ssh")
	os.WriteFile(ssh, []byte("#!/bin/sh\n{ echo \"require=$SSH_ASKPASS_REQUIRE askpass=$SSH_ASKPASS\"; if (: </dev/tty) 2>/dev/null; then echo tty; else echo notty; fi; } > "+report+"\nexit 255\n"), 0o755)
	t.Setenv("GIT_SSH_COMMAND", ssh)
	if _, _, err := LsRemoteHead(ctx, dir, Destination{URL: "ssh://git@example.invalid/x.git"}, "main"); err == nil {
		t.Fatal("no error from the failing ssh")
	}
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(got); !strings.Contains(s, "require=never askpass=\n") || !strings.Contains(s, "notty") {
		t.Errorf("ssh ran with %q", s)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("an askpass program was run")
	}
}

// Review P2: "~/" and "~user/" at the start of a local path are expanded
// as git's receive-pack expands them, never taken from the checkout's top;
// a file:// URL's "~" is not expanded.
func TestPushDestinationHome(t *testing.T) {
	ctx := context.Background()
	base := realDir(t, t.TempDir())
	home := filepath.Join(base, "home")
	dir := filepath.Join(base, "w")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(dir, 0o755)
	git(t, dir, "init", "-q")
	t.Setenv("HOME", home)
	target := bare(t, home, "t.git")
	os.MkdirAll(filepath.Join(dir, "~"), 0o755)
	decoy := bare(t, filepath.Join(dir, "~"), "t.git") // the checkout-relative reading
	git(t, dir, "remote", "add", "origin", "~/t.git")
	d, err := PushDestination(ctx, dir, "origin")
	if err != nil {
		t.Fatal(err)
	}
	if d.URL != "~/t.git" || d.ID != DestinationID("file://"+target) {
		t.Errorf("destination %+v, want the identity of %s", d, target)
	}
	sha := commitIn(t, dir)
	if out, err := PushCreate(ctx, dir, d, sha, "b"); err != nil || out != PushCreated {
		t.Fatalf("push: %s %v", out, err)
	}
	if refsOf(t, target) != sha+" refs/heads/b" || refsOf(t, decoy) != "" {
		t.Errorf("target %q decoy %q", refsOf(t, target), refsOf(t, decoy))
	}

	// The repository itself through "~": refused.
	t.Setenv("HOME", dir)
	git(t, dir, "remote", "add", "self", "~")
	destKind(t, mustFail(PushDestination(ctx, dir, "self")), DestRemoteSelf)
	git(t, dir, "remote", "add", "selfslash", "~/")
	destKind(t, mustFail(PushDestination(ctx, dir, "selfslash")), DestRemoteSelf)

	// "~user": that user's home directory; an unknown user is no path.
	if me, err := user.Current(); err == nil {
		if p, ok := localTarget(dir, "~"+me.Username+"/x.git"); !ok || p != strings.TrimSuffix(me.HomeDir, "/")+"/x.git" {
			t.Errorf("~%s: %q %v", me.Username, p, ok)
		}
	}
	if p, ok := localTarget(dir, "~no-such-user-9z/x.git"); ok {
		t.Errorf("unknown user: %q", p)
	}
	// file:// expands nothing.
	if p, ok := localTarget(dir, "file:///~/x.git"); !ok || p != "/~/x.git" {
		t.Errorf("file URL: %q %v", p, ok)
	}
}

// Review P3: masking is one pass, so a secret that is part of the display
// form, or of anything masking itself writes, cannot alter it.
func TestMaskURLOnePass(t *testing.T) {
	for _, c := range []struct{ u, in, want string }{
		{"https://x.example/r.git?k=o", "https://x.example/r.git?k=o o", "https://x.example/r.git ***"},
		{"https://x.example/r.git?k=gogol-display", "at https://x.example/r.git?k=gogol-display: gogol-display", "at https://x.example/r.git: ***"},
		{"https://x.example/r.git?k=*", "https://x.example/r.git?k=* *", "https://x.example/r.git ***"},
		{"https://u:x@x.example/r.git", "https://u:x@x.example/r.git x u", "https://x.example/r.git *** ***"},
	} {
		if got := MaskURL(c.u, c.in); got != c.want {
			t.Errorf("MaskURL(%q, %q) = %q, want %q", c.u, c.in, got, c.want)
		}
	}
}
