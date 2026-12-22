package plan

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/gogol-ai/gogol/internal/lookup"
)

//go:embed builtin/*.yaml
var builtinProviders embed.FS

// Where a provider can come from, in the order they are looked up.
const (
	SourceProject = "project"
	SourceUser    = "user"
	SourceBuiltin = "builtin"
)

// ProviderDir is where a project keeps its provider files, relative to the
// directory a plan is made in.
var ProviderDir = filepath.Join(".gogol", "providers")

// Providers is the registry of specification providers by name: the
// project's provider files, then the user's, then the providers built into
// the binary. The first match wins and shadows the rest.
type Providers = lookup.Registry[*ProviderFile]

// NewProviders returns a registry over the given project and user
// directories. An empty directory string skips that level.
func NewProviders(projectDir, userDir string) *Providers {
	r := &Providers{
		What:  "provider",
		Valid: ValidProviderName,
		Decode: func(f io.Reader) (*ProviderFile, string, error) {
			p, err := DecodeProvider(f)
			if err != nil {
				return nil, "", err
			}
			return p, p.Name, nil
		},
	}
	for _, l := range []struct{ kind, dir string }{{SourceProject, projectDir}, {SourceUser, userDir}} {
		if l.dir != "" {
			r.Levels = append(r.Levels, lookup.Dir(l.kind, l.dir))
		}
	}
	sub, _ := fs.Sub(builtinProviders, "builtin")
	r.Levels = append(r.Levels, lookup.Level{Kind: SourceBuiltin, Dir: "built-in", FS: sub, Builtin: true})
	return r
}

// DefaultProviders is the registry for a plan made in the current
// directory: .gogol/providers there, the user's config directory, the
// built-ins.
func DefaultProviders() *Providers {
	return NewProviders(ProviderDir, UserProviderDir())
}

// UserProviderDir is $XDG_CONFIG_HOME/gogol/providers, or
// ~/.config/gogol/providers when that variable is unset. It returns "" if
// neither can be determined.
func UserProviderDir() string {
	return lookup.UserDir(os.Getenv("XDG_CONFIG_HOME"), os.UserHomeDir, "providers")
}

// Sum is the SHA-256 of the provider file, as the header of a plan made
// with it gives it.
func (p *ProviderFile) Sum() string {
	d := sha256.Sum256(p.Data)
	return hex.EncodeToString(d[:])
}
