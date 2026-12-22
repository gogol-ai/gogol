package runmodel

import "strings"

// Kinds of a result that failed its check.
const (
	ResultMissing     = "missing"      // no result where one was declared
	ResultTooLarge    = "too_large"    // over MaxResultBytes, or a last line too long to read
	ResultInvalidJSON = "invalid_json" // not valid JSON
	ResultMismatch    = "mismatch"     // valid JSON that does not match the schema
)

// ResultViolation is one rule of the schema a result broke.
type ResultViolation struct {
	Path string `json:"path"` // JSON path of the value, e.g. $.issues[0].file
	Rule string `json:"rule"` // the rule broken, in gogol's words
}

// ResultCheck is what the check of a task's result found when it failed:
// the typed record stored with the attempt. Decisions and the
// feedback of a continued session read it, never the error text.
type ResultCheck struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"` // gogol's one-line text
	// Violations are the rules a mismatching result broke, at most
	// jsonschema.MaxErrors; More says that further ones were left out.
	Violations []ResultViolation `json:"violations,omitempty"`
	More       bool              `json:"more,omitempty"`
}

// Reason is the check's finding as one line, as stored in the attempt's
// error after "result: ".
func (r ResultCheck) Reason() string {
	switch r.Kind {
	case ResultMismatch:
		parts := make([]string, len(r.Violations))
		for i, v := range r.Violations {
			parts[i] = v.Path + ": " + v.Rule
		}
		s := "does not match its schema: " + strings.Join(parts, "; ")
		if r.More {
			s += "; (further errors are not shown)"
		}
		return s
	case ResultTooLarge:
		return "too large: " + r.Detail
	case ResultInvalidJSON:
		return "invalid: " + r.Detail
	}
	return r.Kind + ": " + r.Detail
}
