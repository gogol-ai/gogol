package runmodel

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// MaxVerdictReason caps the stored reason.
const MaxVerdictReason = 2000

// ParseVerdict reads the verdict an agent wrote as a JSON object on the last
// non-empty line of its reply, e.g. {"verdict":"pass","reason":"tests added"}.
// A last line that is not a JSON object is Missing: a verdict on an earlier
// line does not count. A JSON object that does not hold a valid verdict is
// Invalid. Unknown fields are ignored.
func ParseVerdict(reply string) (Verdict, string) {
	v, reason, _ := ParseVerdictResult(reply)
	return v, reason
}

// LastLine is the last non-empty line of text, trimmed.
func LastLine(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// ParseVerdictResult is ParseVerdict that also returns the "result" value of
// the verdict line, as written; nil when the line has none or is
// not a valid verdict. A JSON null is a result (the text "null").
func ParseVerdictResult(reply string) (Verdict, string, json.RawMessage) {
	v, reason, result, _ := ParseVerdictLine(reply)
	return v, reason, result
}

// ParseVerdictLine is ParseVerdictResult that also returns the
// "assumptions" value of the verdict line, as written; nil when
// the line has none or is not a valid verdict. A JSON null is a value (the
// text "null"). ReadAssumptions validates it.
func ParseVerdictLine(reply string) (verdict Verdict, reason string, result, assumptions json.RawMessage) {
	last := LastLine(reply)
	if !strings.HasPrefix(last, "{") {
		return VerdictMissing, "", nil, nil
	}
	var v struct {
		Verdict     *string         `json:"verdict"`
		Reason      *string         `json:"reason"`
		Result      json.RawMessage `json:"result"`
		Assumptions json.RawMessage `json:"assumptions"`
	}
	if !SingleObject(last) {
		return VerdictInvalid, "", nil, nil
	}
	if err := json.Unmarshal([]byte(last), &v); err != nil || v.Verdict == nil {
		return VerdictInvalid, "", nil, nil
	}
	if v.Reason != nil {
		reason = strings.TrimSpace(*v.Reason)
		if len(reason) > MaxVerdictReason {
			n := MaxVerdictReason
			for n > 0 && !utf8.RuneStart(reason[n]) {
				n-- // do not cut a character in half
			}
			reason = reason[:n]
		}
	}
	switch got := Verdict(*v.Verdict); got {
	case VerdictPass, VerdictFail, VerdictHuman:
		return got, reason, v.Result, v.Assumptions
	}
	return VerdictInvalid, "", nil, nil
}

// SingleObject reports whether line is exactly one JSON object with no key
// given twice. Keys are compared ignoring case, as encoding/json matches
// them: {"verdict":"fail","Verdict":"pass"} must not read as a pass.
// Anything after the object ("}", "]", another value) makes it invalid.
func SingleObject(line string) bool {
	dec := json.NewDecoder(bytes.NewReader([]byte(line)))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || seen[strings.ToLower(key)] {
			return false
		}
		seen[strings.ToLower(key)] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}
