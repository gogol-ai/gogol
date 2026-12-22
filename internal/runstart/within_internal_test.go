//go:build unix

package runstart

import (
	"os"
	"path/filepath"
	"testing"
)

// within once compared paths as text, missing
// a state directory inside the workdir named through a symlink.
func TestWithinThroughSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	os.MkdirAll(filepath.Join(real, "st"), 0o755)
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip(err)
	}
	os.Mkdir(filepath.Join(base, "elsewhere"), 0o755)
	os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(real, "out"))
	for _, c := range []struct {
		path, dir string
		want      bool
	}{
		{filepath.Join(link, "st"), real, true},
		{filepath.Join(real, "st"), link, true},
		{real, real, true},
		{base, real, false},
		{filepath.Join(real, "out"), real, true}, // a symlink in real pointing out of it
		{filepath.Join(base, "elsewhere"), real, false},
	} {
		if got := within(c.path, c.dir); got != c.want {
			t.Errorf("within(%s, %s) = %v", c.path, c.dir, got)
		}
	}
}
