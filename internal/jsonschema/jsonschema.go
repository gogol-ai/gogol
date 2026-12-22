// Package jsonschema checks JSON values against a small subset of JSON
// Schema, using only the standard library. The subset is the
// shapes agents and scripts return as a task's result: types, objects with
// required properties, arrays, enums and simple bounds.
//
// Compile rejects every keyword outside the subset instead of ignoring it:
// a schema must not promise more than gogol checks.
package jsonschema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxErrors caps the errors Validate reports.
const MaxErrors = 20

// maxExponent bounds the decimal exponent of a number that is compared
// exactly; larger ones are compared as floats (a number such as 1e999999
// would otherwise cost a huge integer).
const maxExponent = 400

// Schema is a compiled schema.
type Schema struct {
	types      []string // empty: any type
	properties map[string]*Schema
	required   []string
	// additional is the schema for properties not in properties; nil with
	// noAdditional false means any.
	additional   *Schema
	noAdditional bool
	items        *Schema
	enum         []any
	hasEnum      bool
	constVal     any
	hasConst     bool

	minItems, maxItems, minLength, maxLength *int
	minimum, maximum                         *json.Number
}

// Error is one way a value does not match a schema.
type Error struct {
	Path string // JSON path of the value, e.g. $.issues[0].file
	Msg  string // the rule broken
}

func (e Error) String() string { return e.Path + ": " + e.Msg }

// FormatErrors joins errors into one line.
func FormatErrors(errs []Error) string {
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = e.String()
	}
	s := strings.Join(parts, "; ")
	if len(errs) >= MaxErrors {
		s += "; (further errors are not shown)"
	}
	return s
}

var typeNames = map[string]bool{"object": true, "array": true, "string": true, "number": true,
	"integer": true, "boolean": true, "null": true}

// Decode parses one JSON value with numbers kept as json.Number (exact
// integers). Anything after the value is an error.
func Decode(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON value")
	}
	return v, nil
}

// Compile parses and checks a schema document. Any keyword outside the
// supported subset is an error naming it and its location.
func Compile(doc []byte) (*Schema, error) {
	v, err := Decode(doc)
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	return compile(v, "#")
}

func pointer(base, key string) string {
	key = strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
	return base + "/" + key
}

func compile(v any, at string) (*Schema, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: a schema must be a JSON object", at)
	}
	s := &Schema{}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val, here := m[k], pointer(at, k)
		switch k {
		case "title", "description", "$comment":
			if _, ok := val.(string); !ok {
				return nil, fmt.Errorf("%s: must be a string", here)
			}
		case "type":
			list, err := stringList(val, here)
			if err != nil {
				return nil, err
			}
			if len(list) == 0 {
				return nil, fmt.Errorf("%s: must name at least one type", here)
			}
			seen := map[string]bool{}
			for _, t := range list {
				switch {
				case !typeNames[t]:
					return nil, fmt.Errorf("%s: unknown type %q (want object, array, string, number, integer, boolean or null)", here, t)
				case seen[t]:
					return nil, fmt.Errorf("%s: type %q listed twice", here, t)
				}
				seen[t] = true
			}
			s.types = list
		case "properties":
			pm, ok := val.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: must be an object of schemas", here)
			}
			s.properties = map[string]*Schema{}
			names := make([]string, 0, len(pm))
			for name := range pm {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				sub, err := compile(pm[name], pointer(here, name))
				if err != nil {
					return nil, err
				}
				s.properties[name] = sub
			}
		case "required":
			if _, ok := val.([]any); !ok {
				return nil, fmt.Errorf("%s: must be an array of property names", here)
			}
			list, err := stringList(val, here)
			if err != nil {
				return nil, err
			}
			seen := map[string]bool{}
			for _, r := range list {
				if seen[r] {
					return nil, fmt.Errorf("%s: %q listed twice", here, r)
				}
				seen[r] = true
			}
			s.required = list
		case "additionalProperties":
			switch a := val.(type) {
			case bool:
				s.noAdditional = !a
			case map[string]any:
				sub, err := compile(a, here)
				if err != nil {
					return nil, err
				}
				s.additional = sub
			default:
				return nil, fmt.Errorf("%s: must be true, false or a schema", here)
			}
		case "items":
			sub, err := compile(val, here)
			if err != nil {
				return nil, fmt.Errorf("%w (items takes one schema; tuples are not supported)", err)
			}
			s.items = sub
		case "enum":
			list, ok := val.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("%s: must be a non-empty array", here)
			}
			s.enum, s.hasEnum = list, true
		case "const":
			s.constVal, s.hasConst = val, true
		case "minItems", "maxItems", "minLength", "maxLength":
			n, err := count(val, here)
			if err != nil {
				return nil, err
			}
			switch k {
			case "minItems":
				s.minItems = &n
			case "maxItems":
				s.maxItems = &n
			case "minLength":
				s.minLength = &n
			case "maxLength":
				s.maxLength = &n
			}
		case "minimum", "maximum":
			n, ok := val.(json.Number)
			if !ok {
				return nil, fmt.Errorf("%s: must be a number", here)
			}
			if k == "minimum" {
				s.minimum = &n
			} else {
				s.maximum = &n
			}
		default:
			return nil, fmt.Errorf("%s: unsupported keyword %q (supported: type, properties, required, additionalProperties, items, enum, const, minItems, maxItems, minLength, maxLength, minimum, maximum, title, description, $comment)", here, k)
		}
	}
	if s.minItems != nil && s.maxItems != nil && *s.minItems > *s.maxItems {
		return nil, fmt.Errorf("%s: minItems %d is above maxItems %d", at, *s.minItems, *s.maxItems)
	}
	if s.minLength != nil && s.maxLength != nil && *s.minLength > *s.maxLength {
		return nil, fmt.Errorf("%s: minLength %d is above maxLength %d", at, *s.minLength, *s.maxLength)
	}
	if s.minimum != nil && s.maximum != nil && compareNumbers(*s.minimum, *s.maximum) > 0 {
		return nil, fmt.Errorf("%s: minimum %s is above maximum %s", at, *s.minimum, *s.maximum)
	}
	return s, nil
}

func stringList(v any, at string) ([]string, error) {
	switch x := v.(type) {
	case string:
		return []string{x}, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("%s: entries must be strings", at)
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s: must be a string or an array of strings", at)
}

func count(v any, at string) (int, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s: must be a non-negative integer", at)
	}
	i, err := strconv.Atoi(n.String())
	if err != nil || i < 0 {
		return 0, fmt.Errorf("%s: must be a non-negative integer", at)
	}
	return i, nil
}

// Validate checks v, a value decoded with Decode (numbers as json.Number),
// and returns at most MaxErrors errors; none means v matches.
func (s *Schema) Validate(v any) []Error {
	c := collector{limit: MaxErrors}
	s.validate(v, "$", &c)
	return c.errs
}

// ValidateMore is Validate that also reports whether v breaks further
// rules beyond the MaxErrors returned.
func (s *Schema) ValidateMore(v any) (errs []Error, more bool) {
	c := collector{limit: MaxErrors + 1}
	s.validate(v, "$", &c)
	if len(c.errs) > MaxErrors {
		return c.errs[:MaxErrors], true
	}
	return c.errs, false
}

// collector gathers errors up to its limit.
type collector struct {
	errs  []Error
	limit int
}

func (c *collector) full() bool { return len(c.errs) >= c.limit }

func (c *collector) add(e Error) {
	if !c.full() {
		c.errs = append(c.errs, e)
	}
}

func (s *Schema) validate(v any, path string, c *collector) {
	add := func(format string, a ...any) {
		c.add(Error{Path: path, Msg: fmt.Sprintf(format, a...)})
	}
	if c.full() {
		return
	}
	if len(s.types) > 0 && !s.typeMatches(v) {
		if len(s.types) == 1 {
			add("expected %s, got %s", s.types[0], typeOf(v))
		} else {
			add("expected one of %s, got %s", strings.Join(s.types, ", "), typeOf(v))
		}
		return
	}
	if s.hasEnum {
		found := false
		for _, e := range s.enum {
			if equal(e, v) {
				found = true
				break
			}
		}
		if !found {
			add("not one of the allowed values")
		}
	}
	if s.hasConst && !equal(s.constVal, v) {
		add("does not equal the required constant")
	}
	switch x := v.(type) {
	case map[string]any:
		for _, r := range s.required {
			if _, ok := x[r]; !ok {
				c.add(Error{Path: join(path, r), Msg: "required property is missing"})
			}
		}
		names := make([]string, 0, len(x))
		for k := range x {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if sub, ok := s.properties[k]; ok {
				sub.validate(x[k], join(path, k), c)
			} else if s.noAdditional {
				c.add(Error{Path: join(path, k), Msg: "additional property is not allowed"})
			} else if s.additional != nil {
				s.additional.validate(x[k], join(path, k), c)
			}
		}
	case []any:
		if s.minItems != nil && len(x) < *s.minItems {
			add("has %d items, at least %d required", len(x), *s.minItems)
		}
		if s.maxItems != nil && len(x) > *s.maxItems {
			add("has %d items, at most %d allowed", len(x), *s.maxItems)
		}
		if s.items != nil {
			for i, e := range x {
				s.items.validate(e, fmt.Sprintf("%s[%d]", path, i), c)
			}
		}
	case string:
		n := utf8.RuneCountInString(x)
		if s.minLength != nil && n < *s.minLength {
			add("is %d characters long, at least %d required", n, *s.minLength)
		}
		if s.maxLength != nil && n > *s.maxLength {
			add("is %d characters long, at most %d allowed", n, *s.maxLength)
		}
	case json.Number:
		if s.minimum != nil && compareNumbers(x, *s.minimum) < 0 {
			add("%s is below the minimum %s", x, *s.minimum)
		}
		if s.maximum != nil && compareNumbers(x, *s.maximum) > 0 {
			add("%s is above the maximum %s", x, *s.maximum)
		}
	}
}

func join(path, key string) string {
	if isIdent(key) {
		return path + "." + key
	}
	return path + "[" + strconv.Quote(key) + "]"
}

func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		if isInteger(x) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

func (s *Schema) typeMatches(v any) bool {
	for _, t := range s.types {
		switch t {
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "null":
			if v == nil {
				return true
			}
		case "number":
			if _, ok := v.(json.Number); ok {
				return true
			}
		case "integer":
			if n, ok := v.(json.Number); ok && isInteger(n) {
				return true
			}
		}
	}
	return false
}

// isInteger reports whether n has an integral value (1, 1.0 and 1e2 do).
func isInteger(n json.Number) bool {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return true
	}
	if r, ok := toRat(s); ok {
		return r.IsInt()
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsInf(f, 0) && f == math.Trunc(f)
}

// toRat parses a JSON number exactly, unless its exponent is large.
func toRat(s string) (*big.Rat, bool) {
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return nil, false
		}
	}
	return new(big.Rat).SetString(s)
}

func compareNumbers(a, b json.Number) int {
	ra, okA := toRat(a.String())
	rb, okB := toRat(b.String())
	if okA && okB {
		return ra.Cmp(rb)
	}
	fa, _ := strconv.ParseFloat(a.String(), 64)
	fb, _ := strconv.ParseFloat(b.String(), 64)
	switch {
	case fa < fb:
		return -1
	case fa > fb:
		return 1
	}
	return 0
}

// equal is JSON equality: numbers by value, objects and arrays deeply.
func equal(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		return ok && compareNumbers(x, y) == 0
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !equal(xv, yv) {
				return false
			}
		}
		return true
	}
	return false
}
