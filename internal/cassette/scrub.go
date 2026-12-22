package cassette

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// Placeholders of the run-specific values a cassette replaces.
const (
	PhWorktree = "@@GOGOL_WORKTREE@@"
	PhState    = "@@GOGOL_STATE@@"
	PhRepo     = "@@GOGOL_REPO@@"
	PhHome     = "@@GOGOL_HOME@@"
	PhRun      = "@@GOGOL_RUN@@"
	// PhScrubbed replaces a value given to export --scrub; it is never
	// restored.
	PhScrubbed = "@@GOGOL_SCRUBBED@@"
)

// MinScrubLen is the shortest value export --scrub accepts: a shorter one
// would replace common text.
const MinScrubLen = 4

// CheckScrub checks values for export --scrub and returns them longest
// first, without duplicates: each must be at least MinScrubLen bytes, hold
// no character a JSON encoder may escape and no placeholder.
func CheckScrub(values []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		switch {
		case len(v) < MinScrubLen:
			return nil, fmt.Errorf("--scrub %q is shorter than %d bytes: it would replace common text", v, MinScrubLen)
		case unsafeValue(v):
			return nil, &UnsafeValueError{"--scrub value", v}
		case strings.Contains(v, "@@GOGOL_"):
			return nil, fmt.Errorf("--scrub %q holds a gogol placeholder", v)
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out, nil
}

// ScrubValues replaces each of values (longest first) by PhScrubbed.
func ScrubValues(b []byte, values []string) []byte {
	s := string(b)
	for _, v := range values {
		s = strings.ReplaceAll(s, v, PhScrubbed)
	}
	return []byte(s)
}

func unsafeValue(v string) bool {
	return strings.ContainsAny(v, "\"\\<>&") || strings.IndexFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
}

// AllPlaceholders lists the placeholders, as the manifest names them.
var AllPlaceholders = []string{PhWorktree, PhState, PhRepo, PhHome, PhRun}

// Values are the run-specific values of one run: its worktree root, the
// state directory, the top level of the repository gogol runs in, the
// operator's home directory and the run id. MoreState are further names of
// the state directory the run's files may hold (where it was when the run
// was recorded, for a state directory copied since).
type Values struct {
	Worktree, State, Repo, Home, Run string
	MoreState                        []string
}

type pair struct{ value, ph string }

// Placeholders replaces the values of one run by placeholders and back.
type Placeholders struct {
	pairs   []pair // longest value first
	restore *strings.Replacer
}

// UnsafeValueError is a value that contains a character a JSON encoder may
// escape, so that replacing it inside a JSON stream would be unreliable.
type UnsafeValueError struct{ What, Value string }

func (e *UnsafeValueError) Error() string {
	return fmt.Sprintf("the %s %q contains a character a JSON encoder may escape (\", \\, <, >, & or a control character), so it cannot be replaced reliably in recorded streams", e.What, e.Value)
}

// NewPlaceholders builds the replacement of v's values: each value and, if
// it differs, the same path with its symbolic links resolved, longest first;
// an empty value or "/" is never replaced.
func NewPlaceholders(v Values) (*Placeholders, error) {
	p := &Placeholders{}
	seen := map[string]bool{}
	add := func(what, value, ph string) error {
		if value == "" || value == "/" || value == string(filepath.Separator) {
			return nil
		}
		if strings.ContainsAny(value, "\"\\<>&") || strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return &UnsafeValueError{what, value}
		}
		forms := []string{value}
		if ph != PhRun {
			if real, err := filepath.EvalSymlinks(value); err == nil && real != value {
				forms = append(forms, real)
			}
		}
		for _, f := range forms {
			if f == "/" || seen[f] {
				continue
			}
			if strings.ContainsAny(f, "\"\\<>&") || strings.IndexFunc(f, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				return &UnsafeValueError{what, f}
			}
			seen[f] = true
			p.pairs = append(p.pairs, pair{f, ph})
		}
		return nil
	}
	for _, x := range []struct{ what, value, ph string }{
		{"worktree root", v.Worktree, PhWorktree}, {"state directory", v.State, PhState},
		{"repository top level", v.Repo, PhRepo}, {"home directory", v.Home, PhHome}, {"run id", v.Run, PhRun},
	} {
		if err := add(x.what, x.value, x.ph); err != nil {
			return nil, err
		}
	}
	for _, s := range v.MoreState {
		if err := add("state directory", s, PhState); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(p.pairs, func(i, j int) bool { return len(p.pairs[i].value) > len(p.pairs[j].value) })
	// Back: each placeholder to the first form of its value.
	var back []string
	for _, x := range []struct{ value, ph string }{{v.Worktree, PhWorktree}, {v.State, PhState}, {v.Repo, PhRepo}, {v.Home, PhHome}, {v.Run, PhRun}} {
		if x.value != "" && x.value != "/" {
			back = append(back, x.ph, x.value)
		}
	}
	p.restore = strings.NewReplacer(back...)
	return p, nil
}

// Scrub replaces the run's values by their placeholders, longest first.
func (p *Placeholders) Scrub(b []byte) []byte {
	s := string(b)
	for _, x := range p.pairs {
		s = strings.ReplaceAll(s, x.value, x.ph)
	}
	return []byte(s)
}

// Restore replaces the placeholders by the run's values.
func (p *Placeholders) Restore(b []byte) []byte {
	return []byte(p.restore.Replace(string(b)))
}

// NormalizePrompt is the prompt as sent with the run's values replaced, as
// it is stored in and hashed for a cassette (D8).
func (p *Placeholders) NormalizePrompt(prompt string) string { return string(p.Scrub([]byte(prompt))) }

// PromptSHA256 is the SHA-256 of a normalized prompt.
func PromptSHA256(normalized string) string { return sha256Hex([]byte(normalized)) }

// firstDifference is the 1-based number of the first line where a and b
// differ.
func firstDifference(a, b string) int {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(la) && i < len(lb); i++ {
		if la[i] != lb[i] {
			return i + 1
		}
	}
	return min(len(la), len(lb)) + 1
}
