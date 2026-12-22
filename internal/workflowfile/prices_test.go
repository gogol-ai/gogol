package workflowfile

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/workflow"
)

func pricesWorkflow(prices string) string {
	return "version: v1\nname: p\nexecution:\n  token_prices:\n" + prices + "tasks:\n  - id: a\n    executor: shell\n    command: echo a\n"
}

func pi64(v int64) *int64 { return &v }

// Valid prices, and the snapshot round trip.
func TestTokenPricesValid(t *testing.T) {
	w, err := Parse(strings.NewReader(pricesWorkflow("    gpt-x: {input: 1.25, cache_read: 0.125, output: 10}\n    free: {input: 0, output: 0, cache_write: 0.000001}\n")))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]workflow.TokenPrice{
		"gpt-x": {Input: 1250000, Output: 10000000, CacheRead: pi64(125000)},
		"free":  {Input: 0, Output: 0, CacheWrite: pi64(1)},
	}
	if !reflect.DeepEqual(w.TokenPrices, want) {
		t.Fatalf("prices = %+v", w.TokenPrices)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back workflow.Workflow
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back.TokenPrices, want) {
		t.Fatalf("round trip = %+v", back.TokenPrices)
	}
	if !strings.Contains(string(b), `"token_prices":{"free":{"input":0,"output":0,"cache_write":1},"gpt-x":{"input":1250000,"output":10000000,"cache_read":125000}}`) {
		t.Fatalf("snapshot json: %s", b)
	}
}

// No token_prices: nothing in the snapshot, as before the setting.
func TestTokenPricesAbsent(t *testing.T) {
	w, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(w)
	if w.TokenPrices != nil || strings.Contains(string(b), "token_prices") {
		t.Fatalf("prices %v json %s", w.TokenPrices, b)
	}
}

// Negative price, Unknown key, Missing output price,
// Price given as text, and the other bounds.
func TestTokenPricesInvalid(t *testing.T) {
	cases := []struct{ name, prices, want string }{
		{"negative", "    gpt-x: {input: 1, output: -1}\n", `execution.token_prices["gpt-x"].output must be a number from 0 to 1000`},
		{"unknown key", "    gpt-x: {input: 1, output: 1, cached_input: 0.1}\n", `execution.token_prices["gpt-x"]: unknown key "cached_input"`},
		{"missing output", "    gpt-x: {input: 1}\n", `execution.token_prices["gpt-x"]: output is required`},
		{"missing input", "    gpt-x: {output: 1}\n", `execution.token_prices["gpt-x"]: input is required`},
		{"text", "    gpt-x: {input: \"1.25\", output: 1}\n", `execution.token_prices["gpt-x"].input must be a number from 0 to 1000 (USD per million tokens) with at most 6 decimals, not text`},
		{"above 1000", "    gpt-x: {input: 1000.5, output: 1}\n", `.input must be a number from 0 to 1000`},
		{"seven decimals", "    gpt-x: {input: 0.0000001, output: 1}\n", `.input must be a number`},
		{"infinite", "    gpt-x: {input: .inf, output: 1}\n", `.input must be a number`},
		{"nan", "    gpt-x: {input: .nan, output: 1}\n", `.input must be a number`},
		{"null price", "    gpt-x: {input: null, output: 1}\n", `.input must be a number`},
		{"empty name", "    \"\": {input: 1, output: 1}\n", "a model name must not be empty"},
		{"control name", "    \"a\\tb\": {input: 1, output: 1}\n", "must not contain control characters"},
		{"long name", "    " + strings.Repeat("m", 201) + ": {input: 1, output: 1}\n", "at most 200 bytes"},
		{"not a mapping", "    - gpt-x\n", "execution.token_prices must be a mapping"},
		{"entry not a mapping", "    gpt-x: 1.25\n", `execution.token_prices["gpt-x"] must be a mapping`},
	}
	for _, c := range cases {
		_, err := Parse(strings.NewReader(pricesWorkflow(c.prices)))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// Exactly 6 decimals and exactly 1000 are allowed.
	w, err := Parse(strings.NewReader(pricesWorkflow("    m: {input: 0.000001, output: 1000}\n")))
	if err != nil || w.TokenPrices["m"].Input != 1 || w.TokenPrices["m"].Output != 1000000000 {
		t.Fatalf("bounds: %+v %v", w, err)
	}
}

func TestTokenPriceUSD(t *testing.T) {
	for micros, want := range map[int64]string{1250000: "1.25", 125000: "0.125", 0: "0", 1: "0.000001", 1000000000: "1000"} {
		if got := workflow.TokenPriceUSD(micros); got != want {
			t.Errorf("%d: %s, want %s", micros, got, want)
		}
	}
}
