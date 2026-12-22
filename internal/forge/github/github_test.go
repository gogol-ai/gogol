//go:build unix

package github_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/forge/github"
)

// fakeGH writes a stand-in gh that appends its arguments, a few variables
// and its standard input to log, and answers from FAKE_GH_* files.
func fakeGH(t *testing.T) (prog, dir string) {
	t.Helper()
	dir = t.TempDir()
	prog = filepath.Join(dir, "gh")
	script := `#!/bin/sh
d=` + dir + `
{ printf 'ARGS'; for a in "$@"; do printf ' [%s]' "$a"; done; echo
  echo "ENV GH_REPO=${GH_REPO-unset} GH_HOST=${GH_HOST-unset} GH_DEBUG=${GH_DEBUG-unset} GH_PROMPT_DISABLED=$GH_PROMPT_DISABLED"
} >> "$d/log"
case "$1 $2" in
"pr create") cat > "$d/stdin" ;;
esac
key=$(printf '%s-%s' "$1" "$2")
if [ -f "$d/$key.exit" ]; then cat "$d/$key.err" >&2 2>/dev/null; exit $(cat "$d/$key.exit"); fi
cat "$d/$key.out" 2>/dev/null
exit 0
`
	if err := os.WriteFile(prog, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return prog, dir
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func logOf(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "log"))
	return string(b)
}

var repo = forge.Repo{Host: "github.com", Path: "acme/app"}

func TestRepository(t *testing.T) {
	g := github.GitHub{}
	r, err := g.Repository("https://x:y@github.com/acme/app.git")
	if err != nil || r != repo {
		t.Fatalf("%v %v", r, err)
	}
	for _, u := range []string{"/srv/app.git", "https://github.com/acme", "https://github.com/acme/app/extra"} {
		if _, err := g.Repository(u); !errors.Is(err, forge.ErrNotRepository) {
			t.Errorf("%s: %v", u, err)
		}
	}
	if f, ok := forge.NewRegistry(g).ForHost("github.com"); !ok || f.Name() != "github" {
		t.Error("github not chosen for github.com")
	}
}

func TestClientMissing(t *testing.T) {
	g := github.GitHub{Program: "gogol-no-such-gh"}
	if err := g.Client(); !errors.Is(err, forge.ErrUnavailable) || !strings.Contains(err.Error(), "not on PATH") {
		t.Fatal(err)
	}
	if err := g.Ready(context.Background(), repo); !errors.Is(err, forge.ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestReady(t *testing.T) {
	prog, dir := fakeGH(t)
	t.Setenv("GH_REPO", "evil/repo")
	t.Setenv("GH_HOST", "evil.example")
	t.Setenv("GH_DEBUG", "api")
	put(t, dir, "repo-view.out", `{"viewerPermission":"WRITE"}`)
	g := github.GitHub{Program: prog}
	if err := g.Ready(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	l := logOf(t, dir)
	if !strings.Contains(l, "ARGS [repo] [view] [github.com/acme/app] [--json] [viewerPermission]") {
		t.Fatal(l)
	}
	if !strings.Contains(l, "ARGS [auth] [status] [--hostname] [github.com]") ||
		!strings.Contains(l, "GH_REPO=unset GH_HOST=unset GH_DEBUG=unset GH_PROMPT_DISABLED=1") {
		t.Fatal(l)
	}
	put(t, dir, "auth-status.exit", "1")
	put(t, dir, "auth-status.err", "You are not logged into any GitHub hosts.")
	err := g.Ready(context.Background(), repo)
	if !errors.Is(err, forge.ErrUnavailable) || !strings.Contains(err.Error(), "not logged into") || !strings.Contains(err.Error(), "gh auth login --hostname github.com") {
		t.Fatal(err)
	}
}

func TestOpenPulls(t *testing.T) {
	prog, dir := fakeGH(t)
	put(t, dir, "pr-list.out", `[
 {"number":3,"url":"https://github.com/acme/app/pull/3","baseRefName":"main","headRefName":"gogol/r1","headRefOid":"aaa","isDraft":true,"isCrossRepository":false},
 {"number":4,"url":"u4","baseRefName":"main","headRefName":"gogol/r1","headRefOid":"bbb","isDraft":false,"isCrossRepository":true},
 {"number":5,"url":"u5","baseRefName":"main","headRefName":"gogol/r1-x","headRefOid":"ccc","isDraft":false,"isCrossRepository":false}]`)
	got, err := github.GitHub{Program: prog}.OpenPulls(context.Background(), repo, "gogol/r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (forge.Pull{Number: 3, URL: "https://github.com/acme/app/pull/3", Base: "main", Head: "gogol/r1", HeadCommit: "aaa", Draft: true}) {
		t.Fatalf("%+v", got)
	}
	if l := logOf(t, dir); !strings.Contains(l, "ARGS [pr] [list] [--repo] [github.com/acme/app] [--head] [gogol/r1] [--state] [open] [--json] [number,url,baseRefName,headRefName,headRefOid,isDraft,isCrossRepository] [--limit] [1000]") {
		t.Fatal(l)
	}
	put(t, dir, "pr-list.out", "not json")
	if _, err := (github.GitHub{Program: prog}).OpenPulls(context.Background(), repo, "gogol/r1"); err == nil {
		t.Fatal("bad output accepted")
	}
}

func TestCreate(t *testing.T) {
	prog, dir := fakeGH(t)
	put(t, dir, "pr-create.out", "Warning: something\nhttps://github.com/acme/app/pull/7\n")
	put(t, dir, "pr-view.out", `{"number":7,"url":"https://github.com/acme/app/pull/7","baseRefName":"dev","headRefName":"gogol/r1","headRefOid":"abc","isDraft":true,"isCrossRepository":false}`)
	g := github.GitHub{Program: prog}
	p, err := g.Create(context.Background(), forge.Request{Repo: repo, Head: "gogol/r1", Base: "dev", Title: "gogol run r1", Body: []byte("# body\n"), Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if p != (forge.Pull{Number: 7, URL: "https://github.com/acme/app/pull/7", Base: "dev", Head: "gogol/r1", HeadCommit: "abc", Draft: true}) {
		t.Fatalf("%+v", p)
	}
	l := logOf(t, dir)
	for _, want := range []string{"ARGS [pr] [create] [--repo] [github.com/acme/app] [--head] [gogol/r1] [--title] [gogol run r1] [--body-file] [-] [--base] [dev] [--draft]",
		"ARGS [pr] [view] [https://github.com/acme/app/pull/7] [--repo] [github.com/acme/app] [--json]"} {
		if !strings.Contains(l, want) {
			t.Errorf("log lacks %q:\n%s", want, l)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(b) != "# body\n" {
		t.Errorf("stdin %q", b)
	}

	// No base, no draft: neither flag.
	os.Remove(filepath.Join(dir, "log"))
	g.Create(context.Background(), forge.Request{Repo: repo, Head: "gogol/r1", Title: "t", Body: []byte("b")})
	if l := logOf(t, dir); strings.Contains(l, "--base") || strings.Contains(l, "--draft") {
		t.Error(l)
	}

	// gh fails: its message is returned.
	put(t, dir, "pr-create.exit", "1")
	put(t, dir, "pr-create.err", "a pull request for branch \"gogol/r1\" into branch \"dev\" already exists")
	if _, err := g.Create(context.Background(), forge.Request{Repo: repo, Head: "gogol/r1", Title: "t"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
}

// git may publish with credentials gh does not have: Ready refuses when
// gh's account cannot see the repository.
func TestReadyRepositoryInaccessible(t *testing.T) {
	prog, dir := fakeGH(t)
	g := github.GitHub{Program: prog}
	put(t, dir, "repo-view.exit", "1")
	put(t, dir, "repo-view.err", "GraphQL: Could not resolve to a Repository with the name 'acme/app'. (repository)")
	err := g.Ready(context.Background(), repo)
	if !errors.Is(err, forge.ErrUnavailable) || !strings.Contains(err.Error(), "cannot see github.com/acme/app") || !strings.Contains(err.Error(), "Could not resolve") {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(dir, "repo-view.exit"))
	put(t, dir, "repo-view.out", `{"viewerPermission":""}`)
	if err := g.Ready(context.Background(), repo); !errors.Is(err, forge.ErrUnavailable) || !strings.Contains(err.Error(), "no access") {
		t.Fatal(err)
	}
}

// A full page of open pull requests from same-named branches may hide the
// repository's own: OpenPulls refuses rather than answer "none".
func TestOpenPullsAtTheLimit(t *testing.T) {
	prog, dir := fakeGH(t)
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < 1000; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"number":1,"headRefName":"gogol/r1","isCrossRepository":true}`)
	}
	b.WriteString("]")
	put(t, dir, "pr-list.out", b.String())
	if _, err := (github.GitHub{Program: prog}).OpenPulls(context.Background(), repo, "gogol/r1"); err == nil || !strings.Contains(err.Error(), "opens none") {
		t.Fatal(err)
	}
}

// gh reports the opened pull request from a fork: not taken.
func TestCreateCrossRepository(t *testing.T) {
	prog, dir := fakeGH(t)
	put(t, dir, "pr-create.out", "https://github.com/acme/app/pull/8\n")
	put(t, dir, "pr-view.out", `{"number":8,"url":"https://github.com/acme/app/pull/8","baseRefName":"main","headRefName":"gogol/r1","headRefOid":"abc","isCrossRepository":true}`)
	_, err := github.GitHub{Program: prog}.Create(context.Background(), forge.Request{Repo: repo, Head: "gogol/r1", Title: "t", Body: []byte("b")})
	if err == nil || !strings.Contains(err.Error(), "another repository") {
		t.Fatal(err)
	}
}
