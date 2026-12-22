package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
)

// priceWF parses a workflow with execution block exec and one codex task
// carrying taskExtra, reviewed by a codex reviewer with reviewExtra when it
// is not "-".
func priceWF(t *testing.T, exec, taskExtra, reviewExtra string) (*workflow.Workflow, string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	y := "version: v1\nname: x\n" + exec + "tasks:\n  - id: a\n    executor: agent\n    runner: codex\n    prompt: p.md\n    permission_mode: workspace-write\n" + taskExtra
	if reviewExtra != "-" {
		y += "    review:\n      runner: codex\n      prompt: p.md\n      permission_mode: read-only\n" + reviewExtra
	}
	w, err := workflowfile.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return w, dir
}

const gptXPrices = "execution:\n  token_prices:\n    gpt-x: {input: 1.25, cache_read: 0.125, output: 10}\n"

func priceWarningsOf(warn []string) []string {
	var out []string
	for _, w := range warn {
		if strings.Contains(w, "token_prices") || strings.Contains(w, "estimated") {
			out = append(out, w)
		}
	}
	return out
}

// Token price warnings.
func TestPrepareTokenPriceWarnings(t *testing.T) {
	// Every run has a model with a price: no warning.
	w, dir := priceWF(t, gptXPrices, "    model: gpt-x\n", "      model: gpt-x\n")
	warn, probs := Prepare(w, dir, New("", ""))
	if len(probs) != 0 || len(priceWarningsOf(warn)) != 0 {
		t.Fatalf("warn=%q probs=%q", warn, probs)
	}

	// Reviewer without a model.
	w, dir = priceWF(t, gptXPrices, "    model: gpt-x\n", "")
	warn, _ = Prepare(w, dir, New("", ""))
	if got := priceWarningsOf(warn); len(got) != 1 || !strings.Contains(got[0], `task "a": review: its cost cannot be estimated: it sets no model, so it runs runner "codex"'s default model`) {
		t.Fatalf("reviewer without model: %q", got)
	}

	// Model without a price.
	w, dir = priceWF(t, gptXPrices, "    model: gpt-y\n", "-")
	warn, _ = Prepare(w, dir, New("", ""))
	if got := priceWarningsOf(warn); len(got) != 1 || !strings.Contains(got[0], `task "a": its cost cannot be estimated: execution.token_prices has no entry for model "gpt-y"`) {
		t.Fatalf("model without price: %q", got)
	}

	// Cache price above input.
	w, dir = priceWF(t, "execution:\n  token_prices:\n    gpt-x: {input: 1, cache_read: 2, cache_write: 3, output: 4}\n", "    model: gpt-x\n", "-")
	warn, probs = Prepare(w, dir, New("", ""))
	if got := priceWarningsOf(warn); len(probs) != 0 || len(got) != 1 || !strings.Contains(got[0], `execution.token_prices["gpt-x"]: cache_read price 2 is above the input price 1`) {
		t.Fatalf("cache above input: %q %q", got, probs)
	}

	// No prices, no warning.
	w, dir = priceWF(t, "", "", "")
	warn, _ = Prepare(w, dir, New("", ""))
	if got := priceWarningsOf(warn); len(got) != 0 {
		t.Fatalf("no prices: %q", got)
	}
}

// A runner that reports a cost (claude) never gets a price warning, and a
// runner that cannot pass the model gets one saying so.
func TestPrepareTokenPriceWarningsRunners(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "p.md"), []byte("x"), 0o644)
	w, err := workflowfile.Parse(strings.NewReader("version: v1\nname: x\n" + gptXPrices +
		"tasks:\n  - id: a\n    executor: agent\n    runner: claude\n    prompt: p.md\n    allowed_tools: [Read]\n"))
	if err != nil {
		t.Fatal(err)
	}
	warn, _ := Prepare(w, dir, New("", ""))
	if got := priceWarningsOf(warn); len(got) != 0 {
		t.Fatalf("claude: %q", got)
	}

	os.MkdirAll(filepath.Join(dir, "runners"), 0o755)
	os.WriteFile(filepath.Join(dir, "runners", "tok.yaml"), []byte(`name: tok
custom_program: true
command: [tok, "{prompt}"]
output: {format: json, text: r, usage: {input: u.i, output: u.o}}
`), 0o644)
	w, err = workflowfile.Parse(strings.NewReader("version: v1\nname: x\n" + gptXPrices +
		"tasks:\n  - id: a\n    executor: agent\n    runner: tok\n    prompt: p.md\n    model: gpt-x\n"))
	if err != nil {
		t.Fatal(err)
	}
	warn, _ = Prepare(w, dir, New(filepath.Join(dir, "runners"), ""))
	if got := priceWarningsOf(warn); len(got) != 1 || !strings.Contains(got[0], `runner "tok" cannot pass model "gpt-x"`) {
		t.Fatalf("no model option: %q (all: %q)", got, warn)
	}
}

func TestPricedModel(t *testing.T) {
	codex := builtin(t, "codex")
	if m, ok := PricedModel(codex, "gpt-x"); !ok || m != "gpt-x" {
		t.Fatal("codex with model")
	}
	if _, ok := PricedModel(codex, ""); ok {
		t.Fatal("no model")
	}
	s := mustDecode(t, "name: x\ncustom_program: true\ncommand: [x, \"{prompt}\"]\noutput: {format: text}\n")
	if _, ok := PricedModel(s, "gpt-x"); ok {
		t.Fatal("runner without options.model")
	}
}
