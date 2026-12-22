package glob

import (
	"strings"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		glob, path string
		want       bool
	}{
		{"**/*_test.go", "a_test.go", true},
		{"**/*_test.go", "internal/x/a_test.go", true},
		{"**/*_test.go", "internal/x/a.go", false},
		{"internal/**", "internal/a/b.go", true},
		{"internal/**", "internal/a.go", true},
		{"internal/**", "cmd/a.go", false},
		{"internal/**", "internalx/a.go", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/y/c", false},
		{"Makefile", "Makefile", true},
		{"Makefile", "sub/Makefile", false},
		{"*.go", "a.go", true},
		{"*.go", "dir/a.go", false}, // * does not cross /
		{"?.go", "a.go", true},
		{"?.go", "ab.go", false},
		{"[ab].txt", "a.txt", true},
		{"[ab].txt", "c.txt", false},
		{"[^ab].txt", "c.txt", true},
		{"tests/**", "tests", true},
		{"**", "any/thing", true},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/b/x/c", false},
	}
	for _, c := range cases {
		if got := Match(c.glob, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.glob, c.path, got, c.want)
		}
	}
}

func TestValidateGlob(t *testing.T) {
	for _, g := range []string{"**/*_test.go", "Makefile", "a/**/b", "[ab]/x?", "tests/**"} {
		if err := Validate(g); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", g, err)
		}
	}
	for _, g := range []string{"", "  ", "/abs/path", "../x", "a/../b", "./a", "a/./b", "a//b", "tests/", "[a", "a/[", `a\b`} {
		if err := Validate(g); err == nil {
			t.Errorf("Validate(%q) = nil, want an error", g)
		}
	}
}

func TestOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"src/**", "src/a/b.go", true},
		{"src/a/**", "src/b/**", false},
		{"internal/parser/**", "internal/format/**", false},
		{"**", "x", true},
		{"**/*.go", "docs/**", true}, // docs/x.go
		{"**/*.go", "docs/a.md", false},
		{"src/*/x.go", "src/a*/**", true},
		{"src/*.go", "src/doc.md", false},
		{"src/*.go", "src/doc.go", true},
		{"a/b", "a/b/**", true}, // ** matches nothing
		{"a/b", "a/b/c", false},
		{"a/**/z", "a/b/c/z", true},
		{"a/**/z", "a/b/c/y", false},
		{"**/a/**/a/**/a/**/x.go", "**/a/**/a/**/a/**/y.go", false},
		{"**/a/**/a/**/a/**/x.go", "**/a/**/a/**/a/**/x.go", true},
	} {
		for _, pair := range [][2]string{{c.a, c.b}, {c.b, c.a}} {
			if got := Overlap(pair[0], pair[1]); got != c.want {
				t.Errorf("Overlap(%s, %s) = %v, want %v", pair[0], pair[1], got, c.want)
			}
		}
	}
}

// For a path without pattern characters, Overlap is Match: the planner and
// the write boundary read a glob the same way.
func TestOverlapAgreesWithMatch(t *testing.T) {
	globs := []string{"**", "a/**", "**/b", "a/*/c", "a/**/c", "*.go", "a/b?", "a/[bc]/d", "**/x/**", "a/b", "*/*"}
	paths := []string{"a", "b", "a/b", "a/b/c", "a/x/c", "a/x/y/c", "x.go", "a/bc", "a/c/d", "q/x/r", "x", "a/b/x/c"}
	for _, g := range globs {
		for _, p := range paths {
			if Overlap(g, p) != Match(g, p) {
				t.Errorf("Overlap(%s, %s) = %v, Match = %v", g, p, Overlap(g, p), Match(g, p))
			}
		}
	}
}

// Many "**" in both globs are decided in time proportional to the product
// of their lengths, not exponentially.
func TestOverlapRepeatedGlobstars(t *testing.T) {
	a := strings.Repeat("**/a/", 40) + "x.go"
	b := strings.Repeat("**/a/", 40) + "y.go"
	done := make(chan bool, 1)
	go func() { done <- Overlap(a, b) }()
	select {
	case got := <-done:
		if got {
			t.Errorf("Overlap = true for globs ending in different files")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Overlap of repeated globstars did not finish in 5s")
	}
}
