package plan

import "testing"

func TestWithArticle(t *testing.T) {
	for noun, want := range map[string]string{"group": "a group", "phase": "a phase", "item": "an item", "epic": "an epic", "unit": "a unit"} {
		if got := withArticle(noun); got != want {
			t.Errorf("withArticle(%q) = %q, want %q", noun, got, want)
		}
	}
}
