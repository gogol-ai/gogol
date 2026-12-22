package guard

import "github.com/gogol-ai/gogol/internal/glob"

// MatchAny is glob.MatchAny.
func MatchAny(globs []string, p string) bool { return glob.MatchAny(globs, p) }
