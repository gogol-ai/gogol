package runmodel

import (
	"slices"
	"testing"
)

func TestClassSets(t *testing.T) {
	if !ClassSchemaUnmet.Valid() {
		t.Error("schema_unmet is not a valid class")
	}
	for c, want := range map[ErrorClass]bool{ClassUnmet: true, ClassSchemaUnmet: true, ClassTransient: false, ClassViolation: false, ClassUnknown: false, "": false} {
		if got := c.EndsIteration(); got != want {
			t.Errorf("%q.EndsIteration() = %v, want %v", c, got, want)
		}
	}
	for c, want := range map[ErrorClass]bool{ClassSchemaUnmet: true, ClassViolation: true, ClassUnmet: false, ClassFatal: false} {
		if got := c.GogolOnly(); got != want {
			t.Errorf("%q.GogolOnly() = %v, want %v", c, got, want)
		}
	}
}

func TestStalledClass(t *testing.T) {
	if !ClassStalled.Valid() {
		t.Error("stalled is not a valid class")
	}
	if !ClassStalled.GogolOnly() {
		t.Error("stalled is not gogol-only")
	}
	if ClassStalled.EndsIteration() {
		t.Error("stalled ends an iteration")
	}
	for c, want := range map[ErrorClass]bool{"": true, ClassTransient: true, ClassStalled: true,
		ClassFatal: false, ClassBudget: false, ClassUnmet: false, ClassSchemaUnmet: false, ClassViolation: false, ClassUnknown: false} {
		if got := c.Retryable(); got != want {
			t.Errorf("%q.Retryable() = %v, want %v", c, got, want)
		}
	}
}

func TestRateLimitedClass(t *testing.T) {
	if !ClassRateLimited.Valid() {
		t.Error("rate_limited is not a valid class")
	}
	if ClassRateLimited.GogolOnly() {
		t.Error("rate_limited is gogol-only; a runner rule must be able to name it")
	}
	if ClassRateLimited.EndsIteration() {
		t.Error("rate_limited ends an iteration")
	}
	if !ClassRateLimited.Retryable() {
		t.Error("rate_limited is not retryable")
	}
	if !slices.Contains(ErrorClasses, ClassRateLimited) {
		t.Errorf("ErrorClasses = %v", ErrorClasses)
	}
}

// anchor_failed: set only by gogol, never retried, never ends an
// iteration.
func TestAnchorFailedClass(t *testing.T) {
	c := ClassAnchorFailed
	if c != "anchor_failed" || !c.Valid() || !slices.Contains(ErrorClasses, c) {
		t.Errorf("anchor_failed not a valid class: %v", ErrorClasses)
	}
	if !c.GogolOnly() || !slices.Contains(GogolClasses, c) {
		t.Error("anchor_failed is not gogol-only")
	}
	if c.Retryable() {
		t.Error("anchor_failed is retryable")
	}
	if c.EndsIteration() {
		t.Error("anchor_failed ends an iteration")
	}
}

// rollback_failed: set only by gogol, never retried, never ends an
// iteration.
func TestRollbackFailedClass(t *testing.T) {
	c := ClassRollbackFailed
	if c != "rollback_failed" || !c.Valid() || !slices.Contains(ErrorClasses, c) {
		t.Errorf("rollback_failed not a valid class: %v", ErrorClasses)
	}
	if !c.GogolOnly() || !slices.Contains(GogolClasses, c) {
		t.Error("rollback_failed is not gogol-only")
	}
	if c.Retryable() {
		t.Error("rollback_failed is retryable")
	}
	if c.EndsIteration() {
		t.Error("rollback_failed ends an iteration")
	}
}
