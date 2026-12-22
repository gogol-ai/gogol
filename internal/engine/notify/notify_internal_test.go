package notify

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// GOGOL_REASON is at most 1000 bytes, cut at a rune.
func TestEnvValueBound(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]string{
		"ascii":     strings.Repeat("a", 5000),
		"two-byte":  strings.Repeat("я", 900),
		"three":     strings.Repeat("€", 700),
		"four":      strings.Repeat("😀", 600),
		"mixed":     "a" + strings.Repeat("€", 400),
		"just over": strings.Repeat("a", maxReason+1),
	} {
		got := envValue(s)
		if len(got) > maxReason || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
			t.Errorf("%s: %d bytes, valid %t: %q…", name, len(got), utf8.ValidString(got), got[max(0, len(got)-12):])
		}
		if !strings.HasPrefix(s, strings.TrimSuffix(got, "…")) {
			t.Errorf("%s: not a prefix", name)
		}
	}
	exact := strings.Repeat("a", maxReason)
	if got := envValue(exact); got != exact {
		t.Errorf("a value of exactly %d bytes was cut", maxReason)
	}
	if got := envValue("a\x00b"); got != "ab" {
		t.Errorf("NUL kept: %q", got)
	}
}
