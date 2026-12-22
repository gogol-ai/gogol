// Package forge is gogol's extension point for hosting services:
// what `gogol push --open-pr` needs from a service that hosts the
// destination repository, and a registry of implementations. It knows
// nothing of runs; GitHub through the gh CLI is in internal/forge/github.
package forge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
)

// ErrUnavailable: the service's client is not installed or not signed in.
var ErrUnavailable = errors.New("hosting service client unavailable")

// Unavailable is an error that says what is missing and is ErrUnavailable.
func Unavailable(format string, a ...any) error {
	return &unavailable{msg: fmt.Sprintf(format, a...)}
}

type unavailable struct{ msg string }

func (u *unavailable) Error() string        { return u.msg }
func (u *unavailable) Is(target error) bool { return target == ErrUnavailable }

// ErrNotRepository: a push URL that names no repository of the service.
var ErrNotRepository = errors.New("not a repository of the hosting service")

// Repo is a repository on a hosting service.
type Repo struct {
	Host string // e.g. github.com, without user or port
	Path string // e.g. acme/app, without .git
}

func (r Repo) String() string { return r.Host + "/" + r.Path }

// Pull is a pull request as the service reports it.
type Pull struct {
	Number     int
	URL        string
	Base       string // the base branch
	Head       string // the head branch
	HeadCommit string
	Draft      bool
}

// Request is a pull request to open, from Head into Base of Repo.
type Request struct {
	Repo  Repo
	Head  string
	Base  string // "" for the repository's default branch
	Title string
	Body  []byte
	Draft bool
}

// Forge is what gogol needs from a hosting service.
type Forge interface {
	// Name is the service's name for --forge and the journal.
	Name() string
	// Hosts are the hosts the service is chosen for without --forge.
	Hosts() []string
	// Repository maps a push URL to the repository; ErrNotRepository if it
	// names none.
	Repository(url string) (Repo, error)
	// Client checks, without network, that the service's client is
	// installed; ErrUnavailable if not.
	Client() error
	// Ready checks that the client is signed in to r.Host and that its
	// account can see r; ErrUnavailable if not. It may contact the service.
	Ready(ctx context.Context, r Repo) error
	// OpenPulls lists the open pull requests of r whose head is branch in
	// r itself, not in a fork.
	OpenPulls(ctx context.Context, r Repo, branch string) ([]Pull, error)
	// Create opens a pull request and returns it as the service reports it.
	Create(ctx context.Context, req Request) (Pull, error)
}

// Registry is a set of hosting services by name, complete once NewRegistry
// has made it: it is only read afterwards, so any number of goroutines may.
type Registry struct {
	byName map[string]Forge
	names  []string // sorted
}

// NewRegistry is the registry of forges. Of several with the same name the
// last one counts.
func NewRegistry(forges ...Forge) *Registry {
	r := &Registry{byName: make(map[string]Forge, len(forges))}
	for _, f := range forges {
		r.byName[f.Name()] = f
	}
	r.names = slices.Sorted(maps.Keys(r.byName))
	return r
}

// Lookup is the implementation named name.
func (r *Registry) Lookup(name string) (Forge, bool) {
	f, ok := r.byName[name]
	return f, ok
}

// Names are the implementations' names, sorted.
func (r *Registry) Names() []string { return slices.Clone(r.names) }

// ForHost is the implementation chosen for host without --forge: the first
// by name of those that have it among their Hosts.
func (r *Registry) ForHost(host string) (Forge, bool) {
	for _, n := range r.names {
		for _, h := range r.byName[n].Hosts() {
			if strings.EqualFold(h, host) {
				return r.byName[n], true
			}
		}
	}
	return nil, false
}

// SplitURL splits a hosting URL into its host, lowercase and without user,
// password or port, and its path, without a leading or trailing slash and
// without a final .git. It accepts http, https, ssh and git URLs and
// scp-like addresses (user@host:path); a local path or a file URL is not a
// hosting URL (ok false).
func SplitURL(raw string) (host, path string, ok bool) {
	if i := strings.Index(raw, "://"); i > 0 {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ssh", "git", "git+ssh", "ssh+git":
		default:
			return "", "", false
		}
		host, path = u.Hostname(), u.Path
	} else {
		// scp-like: [user@]host:path, where no slash comes before the colon.
		c := strings.Index(raw, ":")
		if b := strings.Index(raw, "["); b >= 0 && b < c {
			// [user@][ipv6]:path
			if e := strings.Index(raw, "]:"); e > b {
				c = e + 1
			}
		}
		if c <= 0 || strings.Contains(raw[:c], "/") {
			return "", "", false
		}
		host, path = raw[:c], raw[c+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
		}
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimRight(path, "/")
	if host == "" || path == "" {
		return "", "", false
	}
	return strings.ToLower(host), path, true
}
