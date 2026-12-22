package rules

import (
	"reflect"
	"testing"
)

func TestResolveEnv(t *testing.T) {
	t.Parallel()
	vars := map[string]string{"PATH": "/bin", "SECRET": "s3cret", "EMPTY": ""}
	lookup := func(k string) (string, bool) { v, ok := vars[k]; return v, ok }

	if got := ResolveEnv(nil, lookup); got != nil {
		t.Errorf("no allowlist must mean inherit (nil), got %#v", got)
	}
	// An empty allowlist starts clean, but for a PATH without "." (found by
	// review, eleventh round: /bin/sh's own default ends in ".").
	if got := ResolveEnv([]string{}, lookup); !reflect.DeepEqual(got, []string{"PATH=" + DefaultPath}) {
		t.Errorf("empty allowlist: got %#v", got)
	}
	got := ResolveEnv([]string{"PATH", "MISSING", "EMPTY"}, lookup)
	want := []string{"PATH=/bin", "EMPTY="}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}
