// Command openspec-program is a specification provider program, protocol
// 1, that reads an OpenSpec change on its own: it imports nothing of gogol.
// The tests plan the same changes with it and with the built-in openspec
// provider and require the same plans.
//
// It reads the request from standard input, finds the units "## N. Title"
// of tasks.md (outside fenced code, a unit ending at the next heading of
// level 1 or 2), their "Depends on:" lines (in the first column, before the
// unit's first checkbox), and names proposal.md, design.md and every
// specs/**/spec.md that is a regular file.
//
// With OPENSPEC_PROGRAM_BREAK set it gets its reply wrong in the way the
// variable names, so that tests can show the reply is refused.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type unit struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Heading   string `json:"heading"`
	DependsOn []int  `json:"depends_on,omitempty"`
	// declared keeps "Depends on: none" ([]) apart from no line (absent).
	declared bool
}

type file struct {
	Path string `json:"path"`
	Note string `json:"note"`
}

var (
	unitRE    = regexp.MustCompile(`^##[ \t]+([0-9]+)\.(?:[ \t]+(.*))?$`)
	headingRE = regexp.MustCompile(`^#{1,2}([ \t]|$)`)
	boxRE     = regexp.MustCompile(`^[ \t]*[-*][ \t]+\[[^\]]*\]([ \t]|$)`)
)

func main() {
	var req struct {
		Protocol      int    `json:"protocol"`
		Provider      string `json:"provider"`
		Specification string `json:"specification"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		fail("cannot read the request: %v", err)
	}
	if req.Protocol != 1 || os.Getenv("GOGOL_PROVIDER_PROTOCOL") != "1" {
		fail("protocol %d is not spoken here", req.Protocol)
	}
	dir := filepath.FromSlash(req.Specification)
	units := readUnits(filepath.Join(dir, "tasks.md"))

	var files []file
	for _, f := range []struct{ name, note string }{
		{"proposal.md", "why the change is made and what it changes"},
		{"design.md", "the decisions the implementation must follow"},
	} {
		if regular(filepath.Join(dir, f.name)) {
			files = append(files, file{f.name, f.note})
		}
	}
	var specs []string
	root := filepath.Join(dir, "specs")
	if info, err := os.Lstat(root); err == nil && info.IsDir() {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() && d.Name() == "spec.md" {
				rel, _ := filepath.Rel(dir, p)
				specs = append(specs, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			fail("%v", err)
		}
	}
	sort.Strings(specs)
	for _, s := range specs {
		files = append(files, file{s, "requirements and scenarios the result must satisfy"})
	}

	reply := map[string]any{"protocol": 1, "noun": "group", "tasks": []string{"tasks.md"}, "units": encode(units)}
	if len(files) > 0 {
		reply["files"] = files
	}
	breakReply(reply, units)
	out, err := json.Marshal(reply)
	if err != nil {
		fail("%v", err)
	}
	os.Stdout.Write(append(out, '\n'))
}

// readUnits reads the units of a tasks file of an OpenSpec change.
func readUnits(path string) []*unit {
	f, err := os.Open(path)
	if err != nil {
		fail("%s: %v", path, err)
	}
	defer f.Close()
	var units []*unit
	var cur *unit
	boxes := false
	fence := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(strings.TrimSuffix(sc.Text(), "\r"), " \t")
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "```") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		if headingRE.MatchString(line) {
			cur, boxes = nil, false
			if m := unitRE.FindStringSubmatch(line); m != nil {
				n, err := strconv.Atoi(m[1])
				if err != nil || strconv.Itoa(n) != m[1] {
					fail("%s: %q: write the number without leading zeros", path, line)
				}
				cur = &unit{Number: n, Title: strings.TrimSpace(m[2]), Heading: line}
				units = append(units, cur)
			}
			continue
		}
		if cur == nil {
			continue
		}
		if boxRE.MatchString(line) {
			boxes = true
			continue
		}
		if value, ok := strings.CutPrefix(line, "Depends on:"); ok && !boxes {
			cur.declared = true
			cur.DependsOn = []int{}
			value = strings.Trim(value, " \t")
			if value == "none" {
				continue
			}
			for _, part := range strings.Split(value, ",") {
				n, err := strconv.Atoi(strings.Trim(part, " \t"))
				if err != nil {
					fail("%s: %q is not a group number", path, part)
				}
				cur.DependsOn = append(cur.DependsOn, n)
			}
		}
	}
	if err := sc.Err(); err != nil {
		fail("%s: %v", path, err)
	}
	if len(units) == 0 {
		fail("%s: no group (a heading like \"## 1. Title\") found", path)
	}
	return units
}

// encode writes the units as protocol 1 has them: depends_on absent when
// nothing is declared, [] for "none".
func encode(units []*unit) []map[string]any {
	out := make([]map[string]any, len(units))
	for i, u := range units {
		m := map[string]any{"number": u.Number, "title": u.Title, "heading": u.Heading}
		if u.declared {
			m["depends_on"] = u.DependsOn
		}
		out[i] = m
	}
	return out
}

// breakReply gets the reply wrong as OPENSPEC_PROGRAM_BREAK says.
func breakReply(reply map[string]any, units []*unit) {
	list := reply["units"].([]map[string]any)
	switch os.Getenv("OPENSPEC_PROGRAM_BREAK") {
	case "":
	case "missing-heading":
		list[0]["heading"] = "## 99. Nowhere"
	case "one-heading-twice":
		list[1]["heading"] = list[0]["heading"]
	case "two-levels":
		list[1]["heading"] = "### Notes"
	case "out-of-order":
		list[0], list[1] = list[1], list[0]
		delete(list[0], "depends_on")
		delete(list[1], "depends_on")
	case "drop-unit":
		// The second unit's section is no unit: its checkboxes stand
		// outside every unit.
		reply["units"] = append(list[:1:1], list[2:]...)
		for _, u := range reply["units"].([]map[string]any) {
			delete(u, "depends_on")
		}
	default:
		fail("unknown OPENSPEC_PROGRAM_BREAK")
	}
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "openspec-program: "+format+"\n", a...)
	os.Exit(1)
}
