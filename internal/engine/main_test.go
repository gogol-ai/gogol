//go:build unix

package engine_test

import (
	"fmt"
	"os"
	"testing"
)

// TestMain isolates git from the developer's configuration and from any
// identity in the environment, once for the whole package: no system or
// global configuration, a HOME and XDG_CONFIG_HOME of the test binary's
// own, no author or committer. The tests leave no identity anywhere, so a
// run commit proves gogol's own identity is enough. Doing it
// here rather than with t.Setenv in each test lets tests run in parallel.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "gogol-engine-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"HOME": home, "XDG_CONFIG_HOME": home,
	} {
		os.Setenv(k, v)
	}
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
