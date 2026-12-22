//go:build unix

// Package github is the GitHub implementation of internal/forge, through
// the gh CLI and the operator's own gh login.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gogol-ai/gogol/internal/forge"
)

// Name is the implementation's name for --forge and the journal.
const Name = "github"

// GitHub runs gh. Program is the command, "gh" when empty, looked up on
// PATH.
type GitHub struct {
	Program string
}

func (GitHub) Name() string    { return Name }
func (GitHub) Hosts() []string { return []string{"github.com"} }

// Repository is the OWNER/NAME repository the push URL names.
func (GitHub) Repository(raw string) (forge.Repo, error) {
	host, path, ok := forge.SplitURL(raw)
	if !ok {
		return forge.Repo{}, fmt.Errorf("%w: not a hosting URL", forge.ErrNotRepository)
	}
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return forge.Repo{}, fmt.Errorf("%w: %s is not OWNER/NAME", forge.ErrNotRepository, path)
	}
	return forge.Repo{Host: host, Path: path}, nil
}

func (g GitHub) program() string {
	if g.Program != "" {
		return g.Program
	}
	return "gh"
}

// Client finds gh on PATH.
func (g GitHub) Client() error {
	if _, err := exec.LookPath(g.program()); err != nil {
		return forge.Unavailable("%s is not on PATH; install the GitHub CLI (https://cli.github.com) and sign in with gh auth login", g.program())
	}
	return nil
}

// Ready checks that gh is signed in to the repository's host and that its
// account can see the repository.
func (g GitHub) Ready(ctx context.Context, r forge.Repo) error {
	if err := g.Client(); err != nil {
		return err
	}
	if _, err := g.run(ctx, nil, "auth", "status", "--hostname", r.Host); err != nil {
		return forge.Unavailable("gh is not signed in to %s (%v); run gh auth login --hostname %s", r.Host, err, r.Host)
	}
	// git and gh may hold different credentials: the account gh uses must
	// see this repository.
	out, err := g.run(ctx, nil, "repo", "view", r.String(), "--json", "viewerPermission")
	if err != nil {
		return forge.Unavailable("the account gh uses on %s cannot see %s (%v); sign gh in to an account that can, with gh auth login or gh auth switch", r.Host, r, err)
	}
	var v struct {
		ViewerPermission string `json:"viewerPermission"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.ViewerPermission == "" || v.ViewerPermission == "NONE" {
		return forge.Unavailable("the account gh uses on %s has no access to %s; sign gh in to an account that has, with gh auth login or gh auth switch", r.Host, r)
	}
	return nil
}

// listLimit bounds gh pr list; a list that reaches it is refused.
const listLimit = 1000

// pullFields are the fields read of a pull request.
const pullFields = "number,url,baseRefName,headRefName,headRefOid,isDraft,isCrossRepository"

type ghPull struct {
	Number            int    `json:"number"`
	URL               string `json:"url"`
	BaseRefName       string `json:"baseRefName"`
	HeadRefName       string `json:"headRefName"`
	HeadRefOid        string `json:"headRefOid"`
	IsDraft           bool   `json:"isDraft"`
	IsCrossRepository bool   `json:"isCrossRepository"`
}

func (p ghPull) pull() forge.Pull {
	return forge.Pull{Number: p.Number, URL: p.URL, Base: p.BaseRefName, Head: p.HeadRefName, HeadCommit: p.HeadRefOid, Draft: p.IsDraft}
}

// OpenPulls lists the open pull requests from branch of r itself.
func (g GitHub) OpenPulls(ctx context.Context, r forge.Repo, branch string) ([]forge.Pull, error) {
	out, err := g.run(ctx, nil, "pr", "list", "--repo", r.String(), "--head", branch, "--state", "open", "--json", pullFields,
		"--limit", strconv.Itoa(listLimit))
	if err != nil {
		return nil, err
	}
	var all []ghPull
	if err := json.Unmarshal(out, &all); err != nil {
		return nil, fmt.Errorf("gh pr list: unexpected output: %v", err)
	}
	// gh filters by the branch name only, forks included: a full page may
	// hide the one from r itself, so it is not taken as "none open".
	if len(all) >= listLimit {
		return nil, fmt.Errorf("gh pr list: %d or more open pull requests from branches named %s (forks included); gogol cannot tell whether %s has one and opens none",
			listLimit, branch, r)
	}
	var keep []forge.Pull
	for _, p := range all {
		if !p.IsCrossRepository && p.HeadRefName == branch {
			keep = append(keep, p.pull())
		}
	}
	return keep, nil
}

// Create opens a pull request, the description on gh's standard input, and
// reads it back.
func (g GitHub) Create(ctx context.Context, req forge.Request) (forge.Pull, error) {
	args := []string{"pr", "create", "--repo", req.Repo.String(), "--head", req.Head, "--title", req.Title, "--body-file", "-"}
	if req.Base != "" {
		args = append(args, "--base", req.Base)
	}
	if req.Draft {
		args = append(args, "--draft")
	}
	out, err := g.run(ctx, req.Body, args...)
	if err != nil {
		return forge.Pull{}, err
	}
	link := ""
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") {
			link = l
		}
	}
	if link == "" {
		return forge.Pull{}, fmt.Errorf("gh pr create printed no pull request URL: %s", strings.TrimSpace(string(out)))
	}
	out, err = g.run(ctx, nil, "pr", "view", link, "--repo", req.Repo.String(), "--json", pullFields)
	if err != nil {
		return forge.Pull{URL: link}, fmt.Errorf("opened %s, but it cannot be read back: %w", link, err)
	}
	var p ghPull
	if err := json.Unmarshal(out, &p); err != nil || p.Number == 0 {
		return forge.Pull{URL: link}, fmt.Errorf("opened %s, but gh pr view gave unexpected output", link)
	}
	if p.IsCrossRepository {
		return forge.Pull{URL: link}, fmt.Errorf("opened %s, but gh reports it from another repository than %s; it is not recorded", link, req.Repo)
	}
	return p.pull(), nil
}

// env is gh's environment: no prompt, no update notice, no
// debug output, and no repository or host but the ones on the command line.
func env() []string {
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GH_REPO", "GH_HOST", "GH_DEBUG", "DEBUG", "GH_PROMPT_DISABLED", "GH_NO_UPDATE_NOTIFIER",
			"GH_NO_EXTENSION_UPDATE_NOTIFIER", "GH_SPINNER_DISABLED", "NO_COLOR", "CLICOLOR_FORCE", "GH_FORCE_TTY", "GH_PAGER":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1",
		"GH_SPINNER_DISABLED=1", "NO_COLOR=1", "GH_PAGER=cat")
}

// run runs gh in a session of its own, without a controlling terminal, so
// that nothing can prompt on the operator's terminal; cancelling kills its
// process group.
func (g GitHub) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, g.program(), args...)
	cmd.Env = env()
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			return nil, fmt.Errorf("gh %s: %s", args[0]+" "+args[1], nonEmpty(msg, ee.String()))
		}
		return nil, fmt.Errorf("gh %s: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}
