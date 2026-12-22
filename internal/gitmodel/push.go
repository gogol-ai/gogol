package gitmodel

import (
	"crypto/sha256"
	"encoding/hex"
)

// DestinationError says why a remote cannot be resolved to one
// destination. Its message holds URLs in display form only.
type DestinationError struct {
	Kind string
	Msg  string
}

func (e *DestinationError) Error() string { return e.Msg }

// Destination is a remote resolved to its one push URL.
type Destination struct {
	// Remote is the name the operator gave, for the reader only.
	Remote string
	// URL is the transport address: the push URL exactly as git prints
	// it, credentials included, and given to git unchanged from the top of
	// the checkout, so git reaches what it would reach itself. Never
	// printed or recorded.
	URL string
	// ID is the destination's identity, the SHA-256 of IdentityKey in
	// lowercase hexadecimal: of the URL itself, or, for a repository on
	// this machine, of the git directory git opens there.
	ID string
	// Display is URL without secrets, safe to print and record; not an
	// identity.
	Display string
}

// RemoteName is the name of the remote git is given for the destination:
// gogol-push- and the first 16 digits of the id. The remote exists only in
// the environment of gogol's commands, with URL as its one URL; the
// pre-push hook gets this name as its first argument and URL as its
// second, and finds the URL under remote.<name>.url in git's
// configuration, as the hook inherits that environment.
func (d Destination) RemoteName() string {
	id := d.ID
	if id == "" {
		id = DestinationID(d.URL)
	}
	return "gogol-push-" + id[:16]
}

// DestinationID is the SHA-256 of key, lowercase hexadecimal.
func DestinationID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

const (
	DestRemoteUnknown = "remote_unknown"
	DestRemoteURLs    = "remote_urls"
	DestRemoteMirror  = "remote_mirror"
	// DestRemoteShadowed: the name of the destination's remote is already
	// configured.
	DestRemoteShadowed = "remote_shadowed"
	// DestRemoteRewritten: a configured insteadOf or pushInsteadOf rule
	// names the destination URL exactly, so the pin cannot keep it.
	DestRemoteRewritten = "remote_rewritten"
	// DestRemoteSelf: the destination is the repository being pushed from,
	// where a push would create a local branch.
	DestRemoteSelf = "remote_self"
)

const (
	PushCreated       = "created"
	PushAlreadyRemote = "already_remote"
)
