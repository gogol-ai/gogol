//go:build unix

package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Every executor type that workflow declares capabilities for has an
// implementation, and every implementation has declared capabilities.
func TestExecutorsMatchDeclaredCapabilities(t *testing.T) {
	t.Parallel()
	built := buildExecutors(implementations, executorSettings{})
	got := slices.Sorted(maps.Keys(built.byType))
	want := slices.Sorted(slices.Values(workflow.Executors()))
	if !slices.Equal(got, want) {
		t.Fatalf("implemented executors %v, declared %v", got, want)
	}
	if len(implementations) != len(built.byType) {
		t.Fatalf("an executor type is implemented twice: %d rows, %d types", len(implementations), len(built.byType))
	}
}

// Exactly one implementation runs gogol's own commands and exactly one the
// reviews, and each is the executor that runs its type's tasks.
func TestExecutorRolesAreTaken(t *testing.T) {
	t.Parallel()
	var checks, reviews []string
	for _, im := range implementations {
		if im.checks {
			checks = append(checks, im.name)
		}
		if im.reviews {
			reviews = append(reviews, im.name)
		}
	}
	if len(checks) != 1 || len(reviews) != 1 {
		t.Fatalf("checks taken by %v, reviews by %v; want one implementation each", checks, reviews)
	}
	built := buildExecutors(implementations, executorSettings{})
	if built.checks == nil || built.checks != built.byType[checks[0]] {
		t.Errorf("checks executor %v, want the %s executor %v", built.checks, checks[0], built.byType[checks[0]])
	}
	if built.reviewer == nil || built.reviewer != built.byType[reviews[0]] {
		t.Errorf("reviewer %v, want the %s executor %v", built.reviewer, reviews[0], built.byType[reviews[0]])
	}
	// verify, land and push take theirs from the same row.
	if got, want := fmt.Sprintf("%T", checksExecutor()), fmt.Sprintf("%T", built.byType[checks[0]]); got != want {
		t.Errorf("checksExecutor is a %s, want the %s executor, a %s", got, checks[0], want)
	}
}

type namedExec string

func (namedExec) Execute(context.Context, executor.Request) (executor.Result, error) {
	return executor.Result{}, nil
}

// A new executor type is one row: it runs its tasks and takes the roles
// its row names, with no type named anywhere else.
func TestExecutorTypeIsOneRow(t *testing.T) {
	t.Parallel()
	row := func(name string, checks, reviews bool) implementation {
		return implementation{name: name, checks: checks, reviews: reviews,
			build: func(executorSettings) engine.Executor { return namedExec(name) }}
	}
	built := buildExecutors([]implementation{row("a", false, false), row("b", true, true)}, executorSettings{})
	if built.byType["a"] != namedExec("a") || built.byType["b"] != namedExec("b") {
		t.Fatalf("task executors %v", built.byType)
	}
	if built.checks != namedExec("b") || built.reviewer != namedExec("b") {
		t.Fatalf("checks %v, reviewer %v; want b for both", built.checks, built.reviewer)
	}
	if none := buildExecutors([]implementation{row("a", false, false)}, executorSettings{}); none.checks != nil || none.reviewer != nil {
		t.Fatalf("roles nobody takes: checks %v, reviewer %v", none.checks, none.reviewer)
	}
}
