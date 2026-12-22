//go:build unix

package engine_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/guard"
)

// The cost of a tier 1 anchor: one guard.Scan and Hash of the
// working directory per anchored attempt. Run with
//
//	go test -run '^$' -bench Anchor ./internal/engine/

func benchScan(b *testing.B, dir string) {
	b.Helper()
	ctx := context.Background()
	s, err := guard.Scan(ctx, dir, "")
	if err != nil {
		b.Fatal(err)
	}
	n := len(s.Files)
	for b.Loop() {
		s, err := guard.Scan(ctx, dir, "")
		if err != nil {
			b.Fatal(err)
		}
		_ = s.Hash()
	}
	b.ReportMetric(float64(n), "files")
}

// gogol's own tree: the repository this package is in.
func BenchmarkAnchorOwnTree(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git is not installed")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		b.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree").Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		b.Skip("not in a git work tree")
	}
	benchScan(b, root)
}

// A generated tree of 20 000 tracked files of 1 KiB in 200 directories.
func BenchmarkAnchor20000Files(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git is not installed")
	}
	dir := b.TempDir()
	content := []byte(strings.Repeat("x", 1023) + "\n")
	for d := 0; d < 200; d++ {
		sub := filepath.Join(dir, fmt.Sprintf("d%03d", d))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			b.Fatal(err)
		}
		for f := 0; f < 100; f++ {
			if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("f%03d.txt", f)), content, 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	benchScan(b, dir)
}
