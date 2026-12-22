package workflowfile

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/gogol-ai/gogol/internal/workflow"
)

var tokenPriceKeys = []string{"input", "output", "cache_read", "cache_write"}

// parseTokenPrices reads execution.token_prices: a mapping from model name
// to {input, output, cache_read, cache_write} in USD per million tokens. It
// returns the table (nil when absent or empty) and every problem found.
func parseTokenPrices(n *yaml.Node) (map[string]workflow.TokenPrice, []string) {
	if n.Kind == 0 || (n.Kind == yaml.ScalarNode && n.Tag == "!!null") {
		return nil, nil
	}
	var entries map[string]yaml.Node
	if n.Kind != yaml.MappingNode || n.Decode(&entries) != nil {
		return nil, []string{"execution.token_prices must be a mapping from a model name to its prices ({input, output, cache_read, cache_write} in USD per million tokens)"}
	}
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	models := make([]string, 0, len(entries))
	for m := range entries {
		models = append(models, m)
	}
	sort.Strings(models)
	out := map[string]workflow.TokenPrice{}
	for _, model := range models {
		where := fmt.Sprintf("execution.token_prices[%q]", model)
		switch {
		case model == "":
			add("execution.token_prices: a model name must not be empty")
			continue
		case len(model) > workflow.MaxModelNameBytes:
			add("%s: the model name must be at most %d bytes", where, workflow.MaxModelNameBytes)
			continue
		case strings.IndexFunc(model, unicode.IsControl) >= 0:
			add("%s: the model name must not contain control characters", where)
			continue
		}
		entry := entries[model]
		var fields map[string]yaml.Node
		if entry.Kind != yaml.MappingNode || entry.Decode(&fields) != nil {
			add("%s must be a mapping of prices ({input, output, cache_read, cache_write} in USD per million tokens)", where)
			continue
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		ok := true
		vals := map[string]int64{}
		for _, k := range keys {
			if !slices.Contains(tokenPriceKeys, k) {
				add("%s: unknown key %q (known: %s)", where, k, strings.Join(tokenPriceKeys, ", "))
				ok = false
				continue
			}
			v := fields[k]
			micros, err := parseTokenPrice(&v)
			if err != "" {
				add("%s.%s %s", where, k, err)
				ok = false
				continue
			}
			vals[k] = micros
		}
		for _, k := range []string{"input", "output"} {
			if _, set := fields[k]; !set {
				add("%s: %s is required (USD per million tokens)", where, k)
				ok = false
			}
		}
		if !ok {
			continue
		}
		p := workflow.TokenPrice{Input: vals["input"], Output: vals["output"]}
		if v, set := vals["cache_read"]; set {
			p.CacheRead = &v
		}
		if v, set := vals["cache_write"]; set {
			p.CacheWrite = &v
		}
		out[model] = p
	}
	if len(out) == 0 {
		out = nil
	}
	return out, problems
}

// parseTokenPrice reads one price: a YAML number (not a quoted string),
// finite, from 0 to MaxTokenPrice, with at most TokenPriceDecimals fraction
// digits. It returns the price in millionths of a USD per million tokens,
// or a problem ("must ...").
func parseTokenPrice(n *yaml.Node) (int64, string) {
	bad := fmt.Sprintf("must be a number from 0 to %d (USD per million tokens) with at most %d decimals", workflow.MaxTokenPrice, workflow.TokenPriceDecimals)
	switch {
	case n.Kind == yaml.ScalarNode && n.Tag == "!!str":
		return 0, bad + ", not text"
	case n.Kind != yaml.ScalarNode || (n.Tag != "!!int" && n.Tag != "!!float"):
		return 0, bad
	}
	var f float64
	if n.Decode(&f) != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > workflow.MaxTokenPrice {
		return 0, bad + fmt.Sprintf(", got %s", n.Value)
	}
	// The shortest decimal that reads back as f: what the operator wrote,
	// for any number with few digits.
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if i := strings.IndexByte(s, '.'); i >= 0 && len(s)-i-1 > workflow.TokenPriceDecimals {
		return 0, bad + fmt.Sprintf(", got %s", n.Value)
	}
	return int64(math.Round(f * 1e6)), ""
}
