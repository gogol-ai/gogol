// Package glob matches the slash-separated relative paths of a working
// directory against the globs of a workflow's write rules and outputs.
package glob

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// Validate reports why g is not a usable path glob, or nil. A glob is a
// relative, slash-separated path whose elements may use *, ? and [...]; an
// element of exactly ** stands for any number of directories.
func Validate(g string) error {
	if strings.TrimSpace(g) == "" {
		return errors.New("empty glob")
	}
	if strings.HasPrefix(g, "/") {
		return errors.New("must be relative to the working directory, not absolute")
	}
	if strings.Contains(g, `\`) {
		// Windows separators; also the escape of path.Match, which would make
		// "\.." read as an element that is not "..".
		return errors.New(`must use "/" as separator and no backslash`)
	}
	if strings.ContainsRune(g, 0) {
		return errors.New("must not contain a NUL byte")
	}
	for _, el := range strings.Split(g, "/") {
		switch el {
		case "":
			return errors.New(`has an empty path element (a trailing or doubled "/"); use "dir/**" for everything under dir`)
		case ".", "..":
			return fmt.Errorf("must not contain a %q element", el)
		case "**":
			continue
		}
		if _, err := path.Match(el, "x"); err != nil {
			return fmt.Errorf("malformed element %q: %v", el, err)
		}
	}
	return nil
}

// Match reports whether the slash-separated relative path p matches glob.
// The glob must be valid (Validate); an invalid one matches nothing.
func Match(glob, p string) bool {
	return matchElems(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchElems(g, p []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			// Collapse a run of ** and try every split point.
			for len(g) > 0 && g[0] == "**" {
				g = g[1:]
			}
			if len(g) == 0 {
				return true
			}
			for i := 0; i <= len(p); i++ {
				if matchElems(g, p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 {
			return false
		}
		if ok, err := path.Match(g[0], p[0]); err != nil || !ok {
			return false
		}
		g, p = g[1:], p[1:]
	}
	return len(p) == 0
}

// MatchAny reports whether p matches any of the globs.
func MatchAny(globs []string, p string) bool {
	for _, g := range globs {
		if Match(g, p) {
			return true
		}
	}
	return false
}

// Overlap reports whether some relative path could match both globs a and
// b, with the meaning Match gives them: "**" stands for any number of
// elements, and the other elements are path.Match patterns. Two literal
// elements overlap when equal, a literal and a pattern when the pattern
// matches the literal, and two patterns are taken to overlap: that is not
// worked out, so a doubt says yes. For a b without pattern characters it is
// Match(a, b). Each pair of positions is decided once, so the cost is the
// product of the two lengths, however many "**" there are.
func Overlap(a, b string) bool {
	ga, gb := strings.Split(a, "/"), strings.Split(b, "/")
	// memo[i][j]: 0 not decided, 1 no, 2 yes, for ga[i:] against gb[j:].
	memo := make([][]uint8, len(ga)+1)
	for i := range memo {
		memo[i] = make([]uint8, len(gb)+1)
	}
	var from func(i, j int) bool
	from = func(i, j int) bool {
		if m := memo[i][j]; m != 0 {
			return m == 2
		}
		var ok bool
		switch {
		case i == len(ga) && j == len(gb):
			ok = true
		case i < len(ga) && ga[i] == "**":
			ok = from(i+1, j) || j < len(gb) && from(i, j+1)
		case j < len(gb) && gb[j] == "**":
			ok = from(i, j+1) || i < len(ga) && from(i+1, j)
		case i == len(ga) || j == len(gb):
			ok = false
		default:
			ok = elemsOverlap(ga[i], gb[j]) && from(i+1, j+1)
		}
		memo[i][j] = 1
		if ok {
			memo[i][j] = 2
		}
		return ok
	}
	return from(0, 0)
}

// elemsOverlap reports whether one path element could match both x and y,
// neither of them "**".
func elemsOverlap(x, y string) bool {
	px, py := hasMeta(x), hasMeta(y)
	switch {
	case !px && !py:
		return x == y
	case px && py:
		return true
	case px:
		ok, err := path.Match(x, y)
		return ok || err != nil
	default:
		ok, err := path.Match(y, x)
		return ok || err != nil
	}
}

// hasMeta reports whether a glob element has a pattern character of
// path.Match.
func hasMeta(el string) bool { return strings.ContainsAny(el, `*?[\`) }
