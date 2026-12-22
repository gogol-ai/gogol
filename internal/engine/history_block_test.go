//go:build unix

package engine

import "testing"

// HistoryBlock: the block from its header line through its end line; none
// in a prompt without one or where the header is not at a line start.
func TestHistoryBlock(t *testing.T) {
	t.Parallel()
	block := historyHeader + historyData + "## attempt 1\n" + historyEnd
	for prompt, want := range map[string]string{
		"Do it.\n\n" + block + "\nmore\n": block,
		block:                             block,
		"Do it.\n":                        "",
		"x" + block:                       "",
	} {
		if got := HistoryBlock(prompt); got != want {
			t.Errorf("HistoryBlock(%q) = %q, want %q", prompt, got, want)
		}
	}
	if p := FailureNotePath("r", "t", 3); p != "runs/r/artifacts/t/notes/failure/attempt-3.txt" {
		t.Errorf("FailureNotePath = %q", p)
	}
}
