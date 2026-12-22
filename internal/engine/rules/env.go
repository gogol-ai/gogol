package rules

// ResolveEnv turns a task's env allowlist into an environment for the
// executor. nil (no allowlist) stays nil, meaning "inherit"; listed names
// that are not set in gogol's environment are skipped. Without PATH the
// task gets the system directories only: /bin/sh would otherwise use its
// own default, which ends in "." (the working directory, where an agent
// can put a program named like a real one). gogol verify gives re-run
// checks the same.
func ResolveEnv(allow []string, lookup func(string) (string, bool)) []string {
	if allow == nil {
		return nil
	}
	out := make([]string, 0, len(allow)+1)
	path := false
	for _, name := range allow {
		if v, ok := lookup(name); ok {
			out = append(out, name+"="+v)
			path = path || name == "PATH"
		}
	}
	if !path {
		out = append(out, "PATH="+DefaultPath)
	}
	return out
}

// DefaultPath is the PATH of a task whose env allowlist does not pass one.
const DefaultPath = "/usr/bin:/bin"
