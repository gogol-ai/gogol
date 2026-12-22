// Package yamlerr puts the errors of the YAML decoder in the terms of the
// file it read.
package yamlerr

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Type names a Go type a file is decoded into, for Explain: where it
// is in the file ("a task") and the fields it allows.
type Type struct {
	Value any    // a value of the type
	Where string // "a task", "the top level", ...
}

var (
	unknownFieldRe = regexp.MustCompile(`field (\S+) not found in type (\S+)`)
	wrongKindRe    = regexp.MustCompile("cannot unmarshal !!\\w+ `(.*)` into (\\S+)")
)

// Explain rewrites a YAML decoding error, whose messages name Go types
// ("field comand not found in type workflow.rawTask", "cannot unmarshal
// !!str `a` into []string"), in the terms of the file: the unknown field,
// where it is, the field it may be a misspelling of, and what kind of
// value was expected. Other errors are returned as they are.
func Explain(err error, types []Type) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	byName := map[string]Type{}
	for _, t := range types {
		byName[reflect.TypeOf(t.Value).String()] = t
	}
	out := make([]string, 0, len(te.Errors))
	for _, msg := range te.Errors {
		if m := unknownFieldRe.FindStringSubmatchIndex(msg); m != nil {
			field, typ := msg[m[2]:m[3]], msg[m[4]:m[5]]
			text := fmt.Sprintf("unknown field %q", field)
			if t, ok := byName[typ]; ok {
				text += " in " + t.Where
				if s := closest(field, yamlFields(t.Value)); s != "" {
					text += fmt.Sprintf(" (did you mean %q?)", s)
				} else {
					for _, other := range types {
						if other.Where != t.Where && slices.Contains(yamlFields(other.Value), field) {
							text += fmt.Sprintf(" (%s belongs in %s)", field, other.Where)
							break
						}
					}
				}
			}
			msg = msg[:m[0]] + text + msg[m[1]:]
		} else if m := wrongKindRe.FindStringSubmatchIndex(msg); m != nil {
			value, typ := msg[m[2]:m[3]], msg[m[4]:m[5]]
			msg = msg[:m[0]] + fmt.Sprintf("%q is not %s", value, kindOf(typ, byName)) + msg[m[1]:]
		}
		out = append(out, msg)
	}
	return errors.New(strings.Join(out, "; "))
}

// kindOf describes the value a Go type takes, as the file writes it.
func kindOf(typ string, byName map[string]Type) string {
	t := strings.TrimPrefix(typ, "*")
	switch {
	case t == "string":
		return "text"
	case t == "bool":
		return "true or false"
	case strings.HasPrefix(t, "int") || strings.HasPrefix(t, "uint"):
		return "a whole number"
	case strings.HasPrefix(t, "float"):
		return "a number"
	case strings.HasPrefix(t, "[]"):
		if el, ok := byName[t[2:]]; ok {
			return "a list of " + strings.TrimPrefix(el.Where, "a ") + "s"
		}
		return "a list (write [a, b] or one \"- item\" per line)"
	case strings.HasPrefix(t, "map["):
		return "a mapping (key: value)"
	}
	if el, ok := byName[t]; ok {
		return "a mapping of " + el.Where + "'s fields"
	}
	return "of the expected kind"
}

// yamlFields lists the YAML names of a struct's fields.
func yamlFields(v any) []string {
	t := reflect.TypeOf(v)
	var out []string
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// closest returns the name in names within two edits of s, if one is.
func closest(s string, names []string) string {
	best, bestD := "", 3
	for _, n := range names {
		if d := editDistance(s, n); d < bestD {
			best, bestD = n, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
