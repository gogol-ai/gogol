package jsonschema

import (
	"fmt"
	"strings"
	"testing"
)

func mustCompile(t *testing.T, doc string) *Schema {
	t.Helper()
	s, err := Compile([]byte(doc))
	if err != nil {
		t.Fatalf("compile %s: %v", doc, err)
	}
	return s
}

func check(t *testing.T, s *Schema, value string) []Error {
	t.Helper()
	v, err := Decode([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(v)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name, schema, value string
		want                []string // "path: msg" fragments; none: valid
	}{
		{"type string ok", `{"type":"string"}`, `"x"`, nil},
		{"type string wrong", `{"type":"string"}`, `1`, []string{"$: expected string, got integer"}},
		{"type boolean", `{"type":"boolean"}`, `"yes"`, []string{"expected boolean, got string"}},
		{"type null", `{"type":"null"}`, `null`, nil},
		{"type list", `{"type":["string","null"]}`, `null`, nil},
		{"type list wrong", `{"type":["string","null"]}`, `true`, []string{"expected one of string, null, got boolean"}},
		{"integer exact", `{"type":"integer"}`, `3`, nil},
		{"integer 1.0", `{"type":"integer"}`, `1.0`, nil},
		{"integer 1e2", `{"type":"integer"}`, `1e2`, nil},
		{"integer fraction", `{"type":"integer"}`, `1.5`, []string{"expected integer, got number"}},
		{"integer huge exact", `{"type":"integer"}`, `12345678901234567890123`, nil},
		{"number accepts integer", `{"type":"number"}`, `7`, nil},
		{"number rejects string", `{"type":"number"}`, `"7"`, []string{"expected number"}},
		{"object ok", `{"type":"object","required":["a"],"properties":{"a":{"type":"integer"}}}`, `{"a":1}`, nil},
		{"required missing", `{"type":"object","required":["a"]}`, `{}`, []string{"$.a: required property is missing"}},
		{"nested property", `{"properties":{"a":{"properties":{"b":{"type":"boolean"}}}}}`, `{"a":{"b":1}}`, []string{"$.a.b: expected boolean"}},
		{"array of objects", `{"properties":{"issues":{"type":"array","items":{"type":"object","required":["file"]}}}}`,
			`{"issues":[{"file":"a"},{"line":3}]}`, []string{"$.issues[1].file: required property is missing"}},
		{"issue 0", `{"properties":{"issues":{"items":{"required":["file"]}}}}`, `{"issues":[{}]}`, []string{"$.issues[0].file"}},
		{"additional false", `{"properties":{"a":{}},"additionalProperties":false}`, `{"a":1,"b":2}`, []string{"$.b: additional property is not allowed"}},
		{"additional true default", `{"properties":{"a":{}}}`, `{"a":1,"b":2}`, nil},
		{"additional schema", `{"additionalProperties":{"type":"string"}}`, `{"x":"s","y":1}`, []string{"$.y: expected string"}},
		{"additional schema skips declared", `{"properties":{"a":{"type":"integer"}},"additionalProperties":{"type":"string"}}`, `{"a":1}`, nil},
		{"odd property name", `{"required":["a b"]}`, `{}`, []string{`$["a b"]: required`}},
		{"enum ok", `{"enum":["a","b",null,1]}`, `1.0`, nil},
		{"enum bad", `{"enum":["a","b"]}`, `"c"`, []string{"not one of the allowed values"}},
		{"enum object", `{"enum":[{"a":[1,2]}]}`, `{"a":[1,2]}`, nil},
		{"const", `{"const":{"k":true}}`, `{"k":false}`, []string{"does not equal the required constant"}},
		{"minItems", `{"minItems":2}`, `[1]`, []string{"has 1 items, at least 2 required"}},
		{"maxItems", `{"maxItems":1}`, `[1,2]`, []string{"at most 1 allowed"}},
		{"minLength runes", `{"minLength":2}`, `"é"`, []string{"is 1 characters long, at least 2"}},
		{"maxLength ok runes", `{"maxLength":2}`, `"éé"`, nil},
		{"maxLength", `{"maxLength":2}`, `"abc"`, []string{"at most 2"}},
		{"minimum", `{"minimum":0}`, `-1`, []string{"-1 is below the minimum 0"}},
		{"minimum equal", `{"minimum":0.5}`, `0.5`, nil},
		{"maximum", `{"maximum":10}`, `10.5`, []string{"above the maximum 10"}},
		{"maximum huge exact", `{"maximum":9007199254740992}`, `9007199254740993`, []string{"above the maximum"}},
		{"keywords skip other types", `{"minLength":5,"minItems":3,"required":["a"]}`, `1`, nil},
		{"annotations", `{"title":"t","description":"d","$comment":"c","type":"string"}`, `"x"`, nil},
		{"huge exponent compared as float", `{"maximum":1e999999}`, `5`, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := check(t, mustCompile(t, tc.schema), tc.value)
			if len(tc.want) == 0 {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			got := FormatErrors(errs)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("errors %q lack %q", got, w)
				}
			}
		})
	}
}

func TestErrorsCapped(t *testing.T) {
	s := mustCompile(t, `{"items":{"type":"string"}}`)
	errs := check(t, s, "["+strings.Repeat("1,", 49)+"1]")
	if len(errs) != MaxErrors {
		t.Fatalf("%d errors, want %d", len(errs), MaxErrors)
	}
	if !strings.Contains(FormatErrors(errs), "further errors") {
		t.Error("capped output should say so")
	}
	if got := FormatErrors(errs[:2]); strings.Contains(got, "further") {
		t.Errorf("uncapped output must not say so: %s", got)
	}
}

func TestCompileRejects(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"pattern", `{"pattern":"^a"}`, `#/pattern: unsupported keyword "pattern"`},
		{"nested property", `{"properties":{"a":{"properties":{"b":{"format":"date"}}}}}`, `#/properties/a/properties/b/format: unsupported keyword "format"`},
		{"items", `{"items":{"oneOf":[]}}`, `#/items/oneOf`},
		{"ref", `{"$ref":"#/x"}`, `unsupported keyword "$ref"`},
		{"$schema", `{"$schema":"http://json-schema.org/draft-07/schema#"}`, `unsupported keyword "$schema"`},
		{"additional schema", `{"additionalProperties":{"allOf":[]}}`, `#/additionalProperties/allOf`},
		{"escaped pointer", `{"properties":{"a/b":{"not":{}}}}`, `#/properties/a~1b/not`},
		{"not json", `{`, "not valid JSON"},
		{"trailing", `{} {}`, "not valid JSON"},
		{"array root", `[]`, "must be a JSON object"},
		{"bool schema", `{"items":true}`, "must be a JSON object"},
		{"tuple items", `{"items":[{}]}`, "tuples are not supported"},
		{"type unknown", `{"type":"date"}`, `unknown type "date"`},
		{"type empty", `{"type":[]}`, "at least one type"},
		{"type twice", `{"type":["string","string"]}`, "listed twice"},
		{"type number", `{"type":1}`, "string or an array of strings"},
		{"required string", `{"required":"a"}`, "array of property names"},
		{"required twice", `{"required":["a","a"]}`, "listed twice"},
		{"properties array", `{"properties":[]}`, "object of schemas"},
		{"additional number", `{"additionalProperties":1}`, "true, false or a schema"},
		{"enum empty", `{"enum":[]}`, "non-empty array"},
		{"minItems negative", `{"minItems":-1}`, "non-negative integer"},
		{"minItems fraction", `{"minItems":1.5}`, "non-negative integer"},
		{"minItems order", `{"minItems":3,"maxItems":2}`, "above maxItems"},
		{"minLength order", `{"minLength":3,"maxLength":2}`, "above maxLength"},
		{"minimum string", `{"minimum":"1"}`, "must be a number"},
		{"minimum order", `{"minimum":3,"maximum":2}`, "above maximum"},
		{"title number", `{"title":1}`, "must be a string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Compile([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Compile(%s) = %v, want %q", tc.doc, err, tc.want)
			}
		})
	}
}

func TestEmptySchemaAcceptsAnything(t *testing.T) {
	s := mustCompile(t, `{}`)
	for _, v := range []string{`null`, `1`, `"s"`, `[1]`, `{"a":{}}`} {
		if errs := check(t, s, v); len(errs) != 0 {
			t.Errorf("%s: %v", v, errs)
		}
	}
}

func TestDecodeRejectsTrailingData(t *testing.T) {
	if _, err := Decode([]byte(`{"a":1} x`)); err == nil {
		t.Fatal("trailing data accepted")
	}
}

// ValidateMore tells exactly MaxErrors violations apart from more.
func TestValidateMore(t *testing.T) {
	s, err := Compile([]byte(`{"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	obj := func(n int) any {
		m := map[string]any{}
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("k%02d", i)] = true
		}
		return m
	}
	for n, want := range map[int]bool{0: false, 2: false, MaxErrors: false, MaxErrors + 1: true, 30: true} {
		errs, more := s.ValidateMore(obj(n))
		if len(errs) != min(n, MaxErrors) || more != want {
			t.Errorf("%d violations: got %d, more %v", n, len(errs), more)
		}
		if v := s.Validate(obj(n)); len(v) != len(errs) {
			t.Errorf("%d violations: Validate returned %d", n, len(v))
		}
	}
}
