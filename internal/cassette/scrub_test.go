package cassette

import (
	"strings"
	"testing"
)

// CheckScrub refuses short, unsafe and placeholder values and returns the
// rest longest first without duplicates; ScrubValues replaces them so.
func TestCheckScrub(t *testing.T) {
	for _, bad := range []string{"abc", "a<bcd", "ab\ncd", "@@GOGOL_SCRUBBED@@x"} {
		if _, err := CheckScrub([]string{"fine", bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	got, err := CheckScrub([]string{"host", "build-host", "host"})
	if err != nil || strings.Join(got, ",") != "build-host,host" {
		t.Fatalf("%v %v", got, err)
	}
	if s := string(ScrubValues([]byte("on build-host and host"), got)); s != "on @@GOGOL_SCRUBBED@@ and @@GOGOL_SCRUBBED@@" {
		t.Errorf("%q", s)
	}
}
