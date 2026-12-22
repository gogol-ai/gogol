package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Pushing a run's branch: a remote the operator names is resolved
// once to one push URL, the destination. Every later git command that
// contacts the remote is given neither the remote's name nor that URL but
// the name of a remote that exists only in that command's environment,
// gogol-push-<id>, whose one URL is the destination, pinned against git's
// URL rewriting, and which has no fetch refspec. A push to a URL is not
// enough: git matches it against the configured remotes' push URLs and,
// on one match, updates local refs through that remote's fetch refspec; a
// push to a configured remote uses that remote's own refspecs, here none.
// Nothing here knows about runs.

// MinPushGitMajor and MinPushGitMinor are the git version `gogol push`
// needs: GIT_CONFIG_COUNT, which carries the destination's remote and pin,
// appeared in git 2.31; every flag of the transfer is older.
const (
	MinPushGitMajor = 2
	MinPushGitMinor = 31
)

// PushGitVersion returns nil when the installed git can push a run, else
// an error wrapping ErrGitTooOld.
func PushGitVersion(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "git", "version")
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git version: %v", err)
	}
	ma, mi, err := ParseGitVersion(string(out))
	if err != nil {
		return err
	}
	if ma > MinPushGitMajor || (ma == MinPushGitMajor && mi >= MinPushGitMinor) {
		return nil
	}
	return fmt.Errorf("%w: %s is installed, and gogol push needs git %d.%d or later "+
		"(GIT_CONFIG_COUNT, which carries the destination URL to git)", ErrGitTooOld, strings.TrimSpace(string(out)),
		MinPushGitMajor, MinPushGitMinor)
}

// IdentityKey is what a destination's id is the hash of: for a repository
// on this machine that git finds, "file://" and the absolute, link-free
// path of its common git directory, so every spelling of it (relative,
// through links, file:// with any host) is one destination and the same
// spelling in two clones is two; for one git does not find, "file://" and
// the path git would open; for any other URL, the URL itself.
func IdentityKey(ctx context.Context, top, u string) string {
	p, ok := localTarget(top, u)
	if !ok {
		return u
	}
	if dir, ok := repoAt(ctx, p); ok {
		return "file://" + dir
	}
	return "file://" + p
}

// localTarget reports whether git reaches u on this machine and returns
// the path it opens, by git's own rules (connect.c): a file:// URL is
// percent-decoded whole and its path starts at the first "/" after the
// scheme, whatever host comes before it, "?" and "#" included, and no "~"
// in it is expanded; an address with no colon before its first slash is a
// path: "~/" and "~user/" at its start are expanded (homePath), and a
// relative one is taken from top, where git runs. The path is not cleaned: "a/link/.."
// is resolved by the system, through the link, as git's open is.
func localTarget(top, u string) (string, bool) {
	if rest, ok := strings.CutPrefix(u, "file://"); ok {
		rest = gitURLDecode(rest)
		i := strings.Index(rest, "/")
		if i < 0 {
			return "", false
		}
		return rest[i:], true
	}
	if u == "" || strings.Contains(u, "://") {
		return "", false
	}
	if _, _, ok := scpLike(u); ok {
		return "", false
	}
	if strings.HasPrefix(u, "~") {
		return homePath(u)
	}
	if strings.HasPrefix(u, "/") {
		return u, true
	}
	return top + "/" + u, true
}

// homePath expands a leading "~" or "~user" of a local path as git's
// receive-pack does (interpolate_path): "~" is $HOME, "~user" that user's
// home directory. ok is false when there is none, where git fails too.
func homePath(u string) (string, bool) {
	name, rest := u[1:], ""
	if i := strings.Index(name, "/"); i >= 0 {
		name, rest = name[:i], name[i:]
	}
	var home string
	if name == "" {
		home = os.Getenv("HOME")
	} else if usr, err := user.Lookup(name); err == nil {
		home = usr.HomeDir
	}
	if home == "" {
		return "", false
	}
	return strings.TrimSuffix(home, "/") + rest, true
}

// gitURLDecode decodes %XX escapes as git's url_decode does: an escape
// that is not two hexadecimal digits is kept, and "+" is kept.
func gitURLDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// repoAt is the common git directory of the repository git's receive-pack
// opens at the path p, absolute and with links resolved: it tries p/.git,
// p, p.git/.git and p.git in that order, as git's enter_repo does, and
// never a directory above p.
func repoAt(ctx context.Context, p string) (string, bool) {
	for _, cand := range []string{p + "/.git", p, p + ".git/.git", p + ".git"} {
		if _, err := os.Stat(cand); err != nil {
			continue
		}
		out, err := gitIn(ctx, "/", gitEnv(), "--git-dir="+cand, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			continue
		}
		dir := strings.TrimSpace(out)
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			dir = r
		}
		return dir, true
	}
	return "", false
}

// isSSHScheme reports whether scheme is one git reaches over SSH.
func isSSHScheme(s string) bool {
	switch strings.ToLower(s) {
	case "ssh", "git+ssh", "ssh+git":
		return true
	}
	return false
}

// scpLike splits an scp-like address ([user@]host:path) into its user part
// and the rest; ok is false for anything else (a URL, a local path).
func scpLike(u string) (user, rest string, ok bool) {
	if strings.Contains(u, "://") {
		return "", "", false
	}
	colon := strings.Index(u, ":")
	if colon <= 0 {
		return "", "", false
	}
	if slash := strings.Index(u, "/"); slash >= 0 && slash < colon {
		return "", "", false // a local path with a colon after a slash
	}
	host := u[:colon]
	// The user part may itself hold a colon (user:password@host:path).
	if at := strings.LastIndex(u, "@"); at > 0 {
		if c := strings.Index(u[at:], ":"); c > 0 {
			return u[:at], u[at+1:], true
		}
	}
	return "", host + u[colon:], true
}

// DisplayURL is u without secrets: the password, query and
// fragment are removed from every URL; the user is kept for ssh:// and
// scp-like addresses and removed for http, https and other schemes; a local
// path is unchanged, and so is a file:// URL but for a user part, as git
// takes all that follows its host as the path.
func DisplayURL(u string) string {
	if user, rest, ok := scpLike(u); ok {
		if user == "" {
			return rest
		}
		name, _, _ := strings.Cut(user, ":")
		return name + "@" + rest
	}
	if !strings.Contains(u, "://") {
		return u // a local path
	}
	if rest, ok := strings.CutPrefix(u, "file://"); ok {
		// The rest is a path to git, "?" and "#" included: only a user
		// part before the path is dropped.
		host, path := rest, ""
		if i := strings.Index(rest, "/"); i >= 0 {
			host, path = rest[:i], rest[i:]
		}
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		return "file://" + host + path
	}
	p, err := url.Parse(u)
	if err != nil {
		return roughDisplay(u)
	}
	switch {
	case isSSHScheme(p.Scheme):
		if p.User != nil {
			p.User = url.User(p.User.Username())
		}
	default:
		p.User = nil
	}
	p.RawQuery, p.ForceQuery = "", false
	p.Fragment, p.RawFragment = "", ""
	return p.String()
}

// roughDisplay drops the user part and everything from the first ? or #
// of a URL that net/url cannot parse.
func roughDisplay(u string) string {
	scheme, rest, _ := strings.Cut(u, "://")
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	host := rest
	path := ""
	if i := strings.Index(rest, "/"); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return scheme + "://" + host + path
}

// secrets are the parts of u that must not be printed, longest first: the
// URL itself, then its password, its user (where the display drops it), its
// query, each of the query's parameters and each value, whatever its
// length, and its fragment, each also percent-decoded, as git may print
// either. The URL is split by hand, so that one net/url cannot parse is
// masked too. A file:// URL has only its user part: the rest is a path.
func secrets(u string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		for _, v := range []string{s, unescape(s, url.PathUnescape), unescape(s, url.QueryUnescape), gitURLDecode(s)} {
			if v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	add(u)
	authority := func(scheme, rest string) {
		auth, sep := rest, "/?#"
		if scheme == "file" {
			sep = "/"
		}
		if i := strings.IndexAny(rest, sep); i >= 0 {
			auth = rest[:i]
		}
		if at := strings.LastIndex(auth, "@"); at >= 0 {
			user, pw, hasPW := strings.Cut(auth[:at], ":")
			if hasPW {
				add(pw)
			}
			if !isSSHScheme(scheme) {
				add(user)
			}
		}
	}
	if user, _, ok := scpLike(u); ok {
		if _, pw, ok := strings.Cut(user, ":"); ok {
			add(pw)
		}
	} else if scheme, rest, ok := strings.Cut(u, "://"); ok && scheme == "file" {
		authority(scheme, rest)
	} else if ok {
		authority(scheme, rest)
		if i := strings.Index(rest, "#"); i >= 0 {
			add(rest[i+1:])
			rest = rest[:i]
		}
		if i := strings.Index(rest, "?"); i >= 0 {
			q := rest[i+1:]
			add(q)
			for _, pair := range strings.FieldsFunc(q, func(r rune) bool { return r == '&' || r == ';' }) {
				add(pair)
				if _, v, ok := strings.Cut(pair, "="); ok {
					add(v)
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func unescape(s string, f func(string) (string, error)) string {
	if v, err := f(s); err == nil {
		return v
	}
	return s
}

// MaskURL replaces every secret of the URL u in s: the URL by its
// display form, then its password, user (where the display drops it),
// query, query parameters and values, and fragment by "***".
// Every secret is masked wherever it appears, however short; the URL
// itself becomes its display form, which no later replacement touches.
func MaskURL(u, s string) string {
	if u == "" {
		return s
	}
	// One pass, leftmost match first and the URL before any part of it,
	// so no replacement is ever scanned again.
	pairs := []string{u, DisplayURL(u)}
	for _, sec := range secrets(u) {
		if sec != u {
			pairs = append(pairs, sec, "***")
		}
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// gitIn runs git in dir with env and returns its standard output; a
// failure carries git's message.
func gitIn(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("git %s: %s", firstCommand(args), msg)
	}
	return stdout.String(), nil
}

// Remotes lists the remotes configured in the repository of dir.
func Remotes(ctx context.Context, dir string) ([]string, error) {
	out, err := gitIn(ctx, dir, gitEnv(), "remote")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// looksLikeURL reports whether s is a URL or address rather than a remote's
// name.
func looksLikeURL(s string) bool {
	if strings.Contains(s, "://") {
		return true
	}
	_, _, ok := scpLike(s)
	return ok || strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".")
}

// PushDestination resolves remote, a remote configured in the repository
// of dir, to its one push URL, as git resolves it for a push.
// It refuses, with a *DestinationError, a name that is not a configured
// remote (a URL included), a remote with no or several push URLs, a mirror
// remote, a URL that a configured insteadOf or pushInsteadOf rule names
// exactly, and a destination whose remote name is already configured.
func PushDestination(ctx context.Context, dir, remote string) (Destination, error) {
	remotes, err := Remotes(ctx, dir)
	if err != nil {
		return Destination{}, err
	}
	known := false
	for _, r := range remotes {
		if r == remote {
			known = true
		}
	}
	if !known {
		configured := "none"
		if len(remotes) > 0 {
			configured = strings.Join(remotes, ", ")
		}
		if looksLikeURL(remote) {
			return Destination{}, &DestinationError{Kind: DestRemoteUnknown, Msg: fmt.Sprintf(
				"--remote %s is a URL; name a configured remote (configured: %s)", DisplayURL(remote), configured)}
		}
		return Destination{}, &DestinationError{Kind: DestRemoteUnknown, Msg: fmt.Sprintf(
			"no remote named %s in this repository (configured: %s)", remote, configured)}
	}
	out, err := gitIn(ctx, dir, gitEnv(), "remote", "get-url", "--push", "--all", remote)
	if err != nil {
		return Destination{}, err
	}
	urls := strings.FieldsFunc(out, func(r rune) bool { return r == '\n' })
	if len(urls) != 1 {
		shown := make([]string, len(urls))
		for i, u := range urls {
			shown[i] = DisplayURL(u)
		}
		return Destination{}, &DestinationError{Kind: DestRemoteURLs, Msg: fmt.Sprintf(
			"remote %s has %d push URLs (%s); gogol pushes to one repository: give a remote with one push URL",
			remote, len(urls), strings.Join(shown, ", "))}
	}
	u := urls[0]
	key := IdentityKey(ctx, dir, u)
	d := Destination{Remote: remote, URL: u, ID: DestinationID(key), Display: DisplayURL(u)}
	if m, _ := gitIn(ctx, dir, gitEnv(), "config", "--bool", "--get", "remote."+remote+".mirror"); strings.TrimSpace(m) == "true" {
		return Destination{}, &DestinationError{Kind: DestRemoteMirror, Msg: fmt.Sprintf(
			"remote %s is a mirror (remote.%s.mirror is true); gogol pushes one branch, not a mirror", remote, remote)}
	}
	rules, err := exactRules(ctx, dir, u)
	if err != nil {
		return Destination{}, err
	}
	if len(rules) > 0 {
		return Destination{}, &DestinationError{Kind: DestRemoteRewritten, Msg: fmt.Sprintf(
			"the git configuration rewrites the push URL of %s, %s, itself (%s); gogol pushes only to a URL that is used as it is",
			remote, d.Display, strings.Join(rules, ", "))}
	}
	if repo, ok := strings.CutPrefix(key, "file://"); ok {
		if self, err := sameRepository(ctx, dir, repo); err != nil {
			return Destination{}, err
		} else if self {
			return Destination{}, &DestinationError{Kind: DestRemoteSelf, Msg: fmt.Sprintf(
				"the push URL of %s, %s, is this repository itself; a push there would create a local branch: name a remote in another repository",
				remote, d.Display)}
		}
	}
	if used, err := remoteNameUsed(ctx, dir, d.RemoteName(), remotes); err != nil {
		return Destination{}, err
	} else if used {
		return Destination{}, &DestinationError{Kind: DestRemoteShadowed, Msg: fmt.Sprintf(
			"gogol names the remote it pushes %s's push URL %s through %s, and a remote of that name is already configured; remove it",
			remote, d.Display, d.RemoteName())}
	}
	return d, nil
}

// sameRepository reports whether repo, a common git directory as
// IdentityKey gives it, is the one of top: the repository itself, or a
// linked worktree of it.
func sameRepository(ctx context.Context, top, repo string) (bool, error) {
	ours, err := CommonDir(ctx, top)
	if err != nil {
		return false, err
	}
	if r, err := filepath.EvalSymlinks(ours); err == nil {
		ours = r
	}
	return repo == ours, nil
}

// configEntries lists the configuration entries of dir whose key matches
// re, as key and value.
func configEntries(ctx context.Context, dir, re string) ([][2]string, error) {
	cmd := exec.CommandContext(ctx, "git", "config", "-z", "--get-regexp", re)
	cmd.Dir, cmd.Env = dir, gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && stderr.Len() == 0 {
			return nil, nil // no match
		}
		return nil, fmt.Errorf("git config: %s", strings.TrimSpace(stderr.String()))
	}
	var out [][2]string
	for _, rec := range strings.Split(stdout.String(), "\x00") {
		if rec == "" {
			continue
		}
		k, v, _ := strings.Cut(rec, "\n")
		out = append(out, [2]string{k, v})
	}
	return out, nil
}

// remoteNameUsed reports whether name is configured as a remote: a remote
// git lists, a remote.<name>.* key, or a legacy file under remotes/ or
// branches/ of the repository.
func remoteNameUsed(ctx context.Context, dir, name string, remotes []string) (bool, error) {
	for _, r := range remotes {
		if r == name {
			return true, nil
		}
	}
	es, err := configEntries(ctx, dir, `^remote\.`)
	if err != nil {
		return false, err
	}
	for _, e := range es {
		k := strings.TrimPrefix(e[0], "remote.")
		if i := strings.LastIndex(k, "."); i >= 0 && k[:i] == name {
			return true, nil
		}
	}
	common, err := CommonDir(ctx, dir)
	if err != nil {
		return false, err
	}
	for _, sub := range []string{"remotes", "branches"} {
		if _, err := os.Stat(filepath.Join(common, sub, name)); err == nil {
			return true, nil
		}
	}
	return false, nil
}

// exactRules lists, in display form, the configured insteadOf and
// pushInsteadOf rules whose value is exactly u.
func exactRules(ctx context.Context, dir, u string) ([]string, error) {
	es, err := configEntries(ctx, dir, `^url\..*\.(insteadof|pushinsteadof)$`)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		if e[1] != u {
			continue
		}
		k := e[0]
		i, j := strings.Index(k, "."), strings.LastIndex(k, ".")
		if i >= 0 && j > i {
			k = "url." + DisplayURL(k[i+1:j]) + k[j:]
		}
		out = append(out, k)
	}
	return out, nil
}

// destEnv is env with the destination's remote:
// remote.<name>.url=<u> and nothing else of that remote, so it has no fetch
// refspec; u pinned against rewriting, url.<u>.insteadOf=<u> and
// url.<u>.pushInsteadOf=<u>, which outrank every rule for a shorter prefix;
// and push.pushOption reset to empty, so that no push option of the
// configuration is sent (--no-push-option clears only the command line's).
// They are GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n entries after those env
// already holds, GIT_CONFIG_COUNT raised to match; key and value travel
// apart, so a u with "=" is carried intact, and u is in no argument.
func destEnv(env []string, u, name string) []string {
	n := 0
	out := make([]string, 0, len(env)+9)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if c, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && c > 0 {
				n = c
			}
			continue
		}
		out = append(out, kv)
	}
	for i, kv := range [][2]string{{"url." + u + ".insteadOf", u}, {"url." + u + ".pushInsteadOf", u}, {"remote." + name + ".url", u}, {"push.pushOption", ""}} {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n+i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n+i, kv[1]))
	}
	return append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n+4))
}

// netEnv is the environment of a git command that contacts the
// destination: gitEnv (no terminal prompt), destEnv, and no
// prompt by any other way either: GIT_ASKPASS is a program that fails (git
// asks an askpass program even with terminal prompts off; it overrides
// core.askPass and SSH_ASKPASS for git), ssh never asks one
// (SSH_ASKPASS_REQUIRE=never, SSH_ASKPASS removed), Git Credential Manager
// is told not to (GCM_INTERACTIVE=never), and the command has no
// controlling terminal (netCommand). No trace is written: the operator's
// GIT_TRACE* and GIT_CURL_VERBOSE are removed, GIT_TRACE2, _EVENT and
// _PERF are 0 (they override trace2.* targets in the configuration) and
// GIT_TRACE_REDACT is 1, as an HTTP trace holds the credentials git sends
// and git's standard error is printed. SSH runs in batch mode unless the
// operator chose an SSH command (GIT_SSH_COMMAND, GIT_SSH or
// core.sshCommand). Credentials come from a credential helper or an SSH
// agent; a missing one fails at once.
func netEnv(ctx context.Context, d Destination, dir string) []string {
	var env []string
	for _, kv := range destEnv(gitEnv(), d.URL, d.RemoteName()) {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "GIT_ASKPASS", name == "SSH_ASKPASS", name == "SSH_ASKPASS_REQUIRE", name == "GCM_INTERACTIVE",
			strings.HasPrefix(name, "GIT_TRACE"), name == "GIT_CURL_VERBOSE", name == "GIT_REDACT_COOKIES":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_ASKPASS=false", "SSH_ASKPASS_REQUIRE=never", "GCM_INTERACTIVE=never",
		"GIT_TRACE_REDACT=1", "GIT_TRACE2=0", "GIT_TRACE2_EVENT=0", "GIT_TRACE2_PERF=0")
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") || strings.HasPrefix(kv, "GIT_SSH=") {
			return env
		}
	}
	if v, err := gitIn(ctx, dir, gitEnv(), "config", "--get", "core.sshCommand"); err == nil && strings.TrimSpace(v) != "" {
		return env
	}
	return append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
}

// netHooks are called before every git command that contacts a
// destination. A test seam: tests running in parallel each add their own.
var netHooks struct {
	sync.Mutex
	next int
	fns  map[int]func(dir, cmd string)
}

// AddNetHook adds fn, called before every git command that contacts a
// destination with the directory the command runs in and its subcommand
// ("ls-remote", "push"), and returns the function that removes it. For
// tests: every hook sees every such command of the process, so a test
// running in parallel with others counts only those in its own
// directories.
func AddNetHook(fn func(dir, cmd string)) (remove func()) {
	netHooks.Lock()
	defer netHooks.Unlock()
	if netHooks.fns == nil {
		netHooks.fns = map[int]func(dir, cmd string){}
	}
	id := netHooks.next
	netHooks.next++
	netHooks.fns[id] = fn
	return func() {
		netHooks.Lock()
		defer netHooks.Unlock()
		delete(netHooks.fns, id)
	}
}

// netCalled calls the net hooks for cmd run in dir.
func netCalled(dir, cmd string) {
	netHooks.Lock()
	fns := make([]func(dir, cmd string), 0, len(netHooks.fns))
	for _, fn := range netHooks.fns {
		fns = append(fns, fn)
	}
	netHooks.Unlock()
	for _, fn := range fns {
		fn(dir, cmd)
	}
}

// ValidBranch refuses a name git does not accept as a branch name (git
// check-ref-format --branch), and one that git would expand to another
// name (@{-1}).
func ValidBranch(ctx context.Context, dir, name string) error {
	if name == "" {
		return errors.New("the branch name is empty")
	}
	out, err := gitIn(ctx, dir, gitEnv(), "check-ref-format", "--branch", name)
	if err != nil || strings.TrimSpace(out) != name {
		return fmt.Errorf("%q is not a valid branch name", name)
	}
	return nil
}

// LsRemoteHead reads refs/heads/<branch> at the destination, through its
// remote (destEnv): its commit and whether it exists.
func LsRemoteHead(ctx context.Context, dir string, d Destination, branch string) (sha string, exists bool, err error) {
	ref := "refs/heads/" + branch
	netCalled(dir, "ls-remote")
	cmd := netCommand(ctx, dir, netEnv(ctx, d, dir), "ls-remote", d.RemoteName(), ref)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", false, errors.New(MaskURL(d.URL, "git ls-remote: "+nonEmptyMsg(strings.TrimSpace(stderr.String()), err.Error())))
	}
	out := stdout.String()
	for _, line := range strings.Split(out, "\n") {
		s, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name == ref {
			return s, true, nil
		}
	}
	return "", false, nil
}

// PushError is a transfer that failed or was rejected; Msg holds git's
// output with the destination's secrets masked.
type PushError struct{ Msg string }

func (e *PushError) Error() string { return e.Msg }

// PushCreate creates refs/heads/<branch> at sha at the destination and
// sends nothing else: through the destination's remote
// (destEnv), never a configured remote or the URL, so no fetch refspec
// applies and no local ref changes; with a lease
// that the branch does not exist, so nothing is ever overwritten; no tag,
// no submodule, no push option, whatever the configuration says. The
// pre-push hook runs. The outcome is read from the porcelain line of the
// one ref: created, or already_remote when the branch is there at sha.
func PushCreate(ctx context.Context, dir string, d Destination, sha, branch string) (string, error) {
	ref := "refs/heads/" + branch
	netCalled(dir, "push")
	cmd := netCommand(ctx, dir, netEnv(ctx, d, dir), "push", "--porcelain", "--no-follow-tags", "--recurse-submodules=no", "--no-push-option",
		"--force-with-lease="+ref+":", d.RemoteName(), sha+":"+ref)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	flag, summary := "", ""
	for _, line := range strings.Split(stdout.String(), "\n") {
		f := strings.Split(line, "\t")
		if len(f) >= 3 && len(f[0]) == 1 {
			if _, to, ok := strings.Cut(f[1], ":"); ok && to == ref {
				flag, summary = f[0], f[2]
			}
		}
	}
	gitMsg := strings.TrimSpace(MaskURL(d.URL, stderr.String()))
	switch {
	case runErr == nil && flag == "*":
		return PushCreated, nil
	case runErr == nil && flag == "=":
		return PushAlreadyRemote, nil
	case flag == "!":
		return "", &PushError{Msg: fmt.Sprintf("git push rejected %s: %s%s", branch, MaskURL(d.URL, summary), withOutput(gitMsg))}
	case runErr != nil:
		return "", &PushError{Msg: "git push failed" + withOutput(nonEmptyMsg(gitMsg, runErr.Error()))}
	}
	return "", &PushError{Msg: fmt.Sprintf("git push reported %q for %s (%s)%s", flag, branch, MaskURL(d.URL, summary), withOutput(gitMsg))}
}

func withOutput(s string) string {
	if s == "" {
		return ""
	}
	return ":\n" + s
}

func nonEmptyMsg(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}
