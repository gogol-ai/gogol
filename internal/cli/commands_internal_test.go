//go:build unix

package cli

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The usage text and the command table name the same commands, in the
// same order: a command cannot be added to one and left out of the other.
func TestCommandsMatchUsage(t *testing.T) {
	t.Parallel()
	var used []string
	for _, m := range regexp.MustCompile(`(?m)^  gogol (--help|[a-z]+)`).FindAllStringSubmatch(usageText, -1) {
		name := m[1]
		if name == "--help" {
			// "gogol --help | --version": the two commands the line names.
			used = append(used, "help", "version")
			continue
		}
		if !slices.Contains(used, name) {
			used = append(used, name)
		}
	}
	var table []string
	for _, c := range commands {
		table = append(table, c.name)
	}
	if !slices.Equal(used, table) {
		t.Fatalf("usage names\n  %v\nthe command table\n  %v", used, table)
	}
}

// No word names two commands, and every command has a handler.
func TestCommandWordsAreUnique(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for _, c := range commands {
		if c.run == nil {
			t.Errorf("command %q has no handler", c.name)
		}
		for _, w := range append([]string{c.name}, c.aliases...) {
			if other, ok := seen[w]; ok {
				t.Errorf("%q names both %q and %q", w, other, c.name)
			}
			seen[w] = c.name
		}
	}
}

// A command is found by its name and by each alias, and gets the words
// after it.
func TestFindCommand(t *testing.T) {
	t.Parallel()
	var got []string
	cmds := []cmdEntry{
		{name: "one", run: func(*env, context.Context, []string) int { return 1 }},
		{name: "two", aliases: []string{"--two", "-2"}, run: func(_ *env, _ context.Context, args []string) int {
			got = args
			return 2
		}},
	}
	for _, w := range []string{"two", "--two", "-2"} {
		c, ok := findCommand(cmds, w)
		if !ok || c.name != "two" {
			t.Fatalf("%q found %q, %v", w, c.name, ok)
		}
	}
	if _, ok := findCommand(cmds, "three"); ok {
		t.Fatal("an unknown word names a command")
	}
	c, _ := findCommand(cmds, "-2")
	if code := c.run(nil, context.Background(), []string{"a", "b"}); code != 2 || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("code %d, args %v", code, got)
	}
}

// Every spelling of help and version still answers on stdout with exit 0.
func TestHelpAndVersionSpellings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"help", "--help", "-h", "-help"}, usageText},
		{[]string{"version", "--version", "-version"}, "gogol " + Version + "\n"},
	} {
		for _, w := range tc.words {
			var out, errb bytes.Buffer
			if code := Run(context.Background(), []string{w}, &out, &errb); code != ExitOK || out.String() != tc.want || errb.Len() != 0 {
				t.Errorf("%s: exit %d, stdout %d bytes, stderr %q", w, code, out.Len(), errb.String())
			}
		}
	}
}

// usageNames are the words that follow prefix at the start of a usage
// line of text, each once, in order.
func usageNames(text, prefix string) []string {
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^  `+regexp.QuoteMeta(prefix)+` ([a-z]+)`).FindAllStringSubmatch(text, -1) {
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	return names
}

func tableNames(cmds []cmdEntry, except ...string) []string {
	var names []string
	for _, c := range cmds {
		if !slices.Contains(except, c.name) {
			names = append(names, c.name)
		}
	}
	return names
}

// The subcommands of a command group are the ones its usage names, in the
// same order, in "gogol --help" and in the group's own usage.
func TestSubcommandsMatchUsage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		what, text, prefix string
		table              []string
	}{
		{"group in gogol --help", usageText, "gogol group", tableNames(groupCommands, "help")},
		{"group in its own usage", groupUsage, "gogol group", tableNames(groupCommands, "help")},
		{"cassette in gogol --help", usageText, "gogol cassette", tableNames(cassetteCommands)},
	} {
		if used := usageNames(tc.text, tc.prefix); !slices.Equal(used, tc.table) {
			t.Errorf("%s: usage names %v, the table %v", tc.what, used, tc.table)
		}
	}
	// The usage "gogol cassette" prints on a wrong subcommand is built from
	// one line per subcommand.
	var errb bytes.Buffer
	if code := Run(context.Background(), []string{"cassette", "frobnicate"}, &bytes.Buffer{}, &errb); code != ExitUsage {
		t.Fatalf("cassette frobnicate: exit %d", code)
	}
	var used []string
	for _, m := range regexp.MustCompile(`gogol cassette ([a-z]+)`).FindAllStringSubmatch(errb.String(), -1) {
		used = append(used, m[1])
	}
	if want := tableNames(cassetteCommands); !slices.Equal(used, want) {
		t.Errorf("cassette usage names %v, the table %v", used, want)
	}
}

// No word names two subcommands of a group, and each has a handler.
func TestSubcommandWordsAreUnique(t *testing.T) {
	t.Parallel()
	for group, cmds := range map[string][]cmdEntry{"group": groupCommands, "cassette": cassetteCommands} {
		seen := map[string]bool{}
		for _, c := range cmds {
			if c.run == nil {
				t.Errorf("%s %s has no handler", group, c.name)
			}
			for _, w := range append([]string{c.name}, c.aliases...) {
				if seen[w] {
					t.Errorf("%s: %q names two subcommands", group, w)
				}
				seen[w] = true
			}
		}
	}
}

// A command group answers as before to no subcommand, an unknown one and,
// for group, each spelling of help.
func TestCommandGroupUsage(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, string, int) {
		var out, errb bytes.Buffer
		code := Run(context.Background(), args, &out, &errb)
		return out.String(), errb.String(), code
	}
	if out, errOut, code := run("group"); code != ExitUsage || out != "" || errOut != groupUsage {
		t.Errorf("group: exit %d, stdout %q, stderr %d bytes", code, out, len(errOut))
	}
	if _, errOut, code := run("group", "frobnicate"); code != ExitUsage || errOut != "gogol: unknown group command \"frobnicate\"\n\n"+groupUsage {
		t.Errorf("group frobnicate: exit %d, stderr %q", code, errOut)
	}
	for _, w := range []string{"help", "-h", "--help"} {
		if out, errOut, code := run("group", w); code != ExitOK || out != groupUsage || errOut != "" {
			t.Errorf("group %s: exit %d, stdout %d bytes, stderr %q", w, code, len(out), errOut)
		}
	}
	_, none, code := run("cassette")
	_, unknown, code2 := run("cassette", "frobnicate")
	if code != ExitUsage || code2 != ExitUsage || none != unknown || none == "" {
		t.Errorf("cassette: exit %d and %d, stderr %q and %q", code, code2, none, unknown)
	}
}

// The commands that pass signals on are the ones whose rows say so: the
// group commands that start a member's command and wait for it. Nothing
// else does, and words after the command do not matter.
func TestForwardsSignals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"group", "run", "group.yaml"}, true},
		{[]string{"group", "resume", "g1", "--", "--approve", "t"}, true},
		{[]string{"group", "land", "g1"}, true},
		{[]string{"group", "status", "g1"}, false},
		{[]string{"group", "list"}, false},
		{[]string{"group", "help"}, false},
		{[]string{"group"}, false},
		{[]string{"group", "frobnicate", "run"}, false},
		{[]string{"run", "w.yaml"}, false},
		{[]string{"resume", "r1"}, false},
		{[]string{"land", "r1"}, false},
		{[]string{"cassette", "export", "run", "dir"}, false},
		{[]string{"frobnicate", "group", "run"}, false},
		{nil, false},
	} {
		if got := ForwardsSignals(tc.args); got != tc.want {
			t.Errorf("ForwardsSignals(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
	// A row's flag is what decides, at any depth.
	cmds := []cmdEntry{
		{name: "a", forwardsSignals: true},
		{name: "b", sub: []cmdEntry{{name: "c", sub: []cmdEntry{{name: "d", aliases: []string{"-d"}, forwardsSignals: true}}}, {name: "e"}}},
	}
	for args, want := range map[string]bool{"a": true, "a x": true, "b": false, "b c": false, "b c d": true, "b c -d": true, "b e": false, "b e d": false} {
		if got := forwardsSignals(cmds, strings.Fields(args)); got != want {
			t.Errorf("forwardsSignals(%q) = %v, want %v", args, got, want)
		}
	}
}

// A command group's handler and its row name the same subcommands.
func TestCommandGroupsNameTheirSubcommands(t *testing.T) {
	t.Parallel()
	for name, want := range map[string][]cmdEntry{"group": groupCommands, "cassette": cassetteCommands} {
		c, ok := findCommand(commands, name)
		if !ok || !slices.Equal(tableNames(c.sub), tableNames(want)) {
			t.Errorf("%s: its row names %v, its handler looks up %v", name, tableNames(c.sub), tableNames(want))
		}
	}
}

var (
	commandWordsRE = regexp.MustCompile(`^gogol((?: [a-z]+)*)`)
	flagRE         = regexp.MustCompile(`(?:^|[\s|\[])(--?[a-z][a-z-]*)`)
)

// addFlags adds the flags a synopsis names to its command's. --state-dir
// is left out: the reference says once which commands take it.
func addFlags(to map[string]map[string]bool, synopsis string) {
	name := strings.TrimSpace(commandWordsRE.FindStringSubmatch(synopsis)[1])
	if to[name] == nil {
		to[name] = map[string]bool{}
	}
	for _, m := range flagRE.FindAllStringSubmatch(synopsis, -1) {
		if m[1] != "--state-dir" {
			to[name][m[1]] = true
		}
	}
}

// The command reference in docs/commands.md and gogol --help name the same
// commands with the same flags.
func TestCommandReferenceMatchesUsage(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "commands.md"))
	if err != nil {
		t.Fatal(err)
	}
	usage, doc := map[string]map[string]bool{}, map[string]map[string]bool{}
	_, synopses, _ := strings.Cut(usageText, "Usage:\n")
	synopses, _, _ = strings.Cut(synopses, "\n\n")
	for _, s := range strings.Split(strings.TrimPrefix(synopses, "  gogol"), "\n  gogol") {
		if !strings.HasPrefix(s, " --help") {
			addFlags(usage, "gogol"+s)
		}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "| `gogol ") {
			continue
		}
		cell, _, _ := strings.Cut(strings.TrimPrefix(line, "| "), " | ")
		for _, m := range regexp.MustCompile("`(gogol [^`]*)`").FindAllStringSubmatch(cell, -1) {
			addFlags(doc, strings.ReplaceAll(m[1], `\|`, "|"))
		}
	}
	for name, flags := range usage {
		if doc[name] == nil {
			t.Errorf("docs/commands.md lacks gogol %s", name)
			continue
		}
		if got, want := slices.Sorted(maps.Keys(doc[name])), slices.Sorted(maps.Keys(flags)); !slices.Equal(got, want) {
			t.Errorf("gogol %s: docs/commands.md has the flags\n  %v\ngogol --help\n  %v", name, got, want)
		}
	}
	for name := range doc {
		if usage[name] == nil {
			t.Errorf("docs/commands.md names gogol %s, which gogol --help lacks", name)
		}
	}
}
