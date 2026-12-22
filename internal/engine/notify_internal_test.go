package engine

import "testing"

// Package notify cannot import the engine: it reads a setup.finished whose
// result is "ok" as a setup that succeeded, which must stay SetupOK.
func TestNotifySetupOK(t *testing.T) {
	t.Parallel()
	if SetupOK != "ok" {
		t.Fatalf("SetupOK is %q; package notify reads \"ok\"", SetupOK)
	}
}
