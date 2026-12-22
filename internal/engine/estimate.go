package engine

import (
	"math"
	"math/big"
	"slices"
	"sort"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// estimateRun estimates the cost of an agent attempt or review whose task
// (or review) Config is cfg, from the run's frozen token prices: the model
// is the Config's model when the frozen runner definition can pass it, as
// runners reads it. nil means no estimate.
func estimateRun(runners Runners, prices map[string]workflow.TokenPrice, cfg map[string]string, cost *float64, usage *executor.Usage) *int64 {
	if len(prices) == 0 || cost != nil || usage == nil {
		return nil
	}
	f, ok := runners.Facts(cfg)
	if !ok {
		return nil
	}
	micros, ok := estimate(prices, f.Model, f.ModelPassed, cost, usage)
	if !ok {
		return nil
	}
	return &micros
}

// estimate returns the cost of an agent run estimated from the operator's
// token prices, in whole micro-USD rounded up. It gives
// none when the run reported a cost (zero included: a reported cost always
// wins), when its usage or its input or output count is unknown, when the
// model was not passed (modelPassed false: no model, or a runner that cannot
// pass one) or has no entry, or when a known count above zero has no price.
// An unknown cache count counts as zero; reasoning is never priced on its
// own (the built-in CLIs count it inside output). Prices are in millionths
// of a USD per million tokens, so the sum of count × price is in 10^-12 USD
// and is divided by 10^6, in math/big: no overflow, no float drift.
func estimate(prices map[string]workflow.TokenPrice, model string, modelPassed bool, cost *float64, usage *executor.Usage) (int64, bool) {
	if cost != nil || usage == nil || usage.Input == nil || usage.Output == nil || !modelPassed || model == "" {
		return 0, false
	}
	p, ok := prices[model]
	if !ok {
		return 0, false
	}
	input, output := p.Input, p.Output
	terms := []struct {
		count *int64
		price *int64
	}{
		{usage.Input, &input},
		{usage.Output, &output},
		{usage.CacheRead, p.CacheRead},
		{usage.CacheWrite, p.CacheWrite},
	}
	sum := new(big.Int)
	for _, t := range terms {
		if t.count == nil || *t.count == 0 {
			continue
		}
		if t.price == nil || *t.count < 0 {
			return 0, false
		}
		sum.Add(sum, new(big.Int).Mul(big.NewInt(*t.count), big.NewInt(*t.price)))
	}
	// Ceil division by 10^6.
	million := big.NewInt(1_000_000)
	q, r := new(big.Int).QuoRem(sum, million, new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// liveNotes is what pricing a live usage could not see (live spend stop):
// models without an entry, per priced model the kinds reported above zero
// without a price, and whether tokens had no known model.
type liveNotes struct {
	unpricedModels []string
	unpricedKinds  map[string][]string
	unknownModel   bool
}

// liveEstimate prices a running agent run's live usage with the run's
// frozen token prices, as a lower bound: the arithmetic of estimate (counts
// times prices in millionths of a USD per million tokens, summed in
// math/big and rounded up once over the whole sum), except that whatever is
// unknown counts as zero instead of giving no figure, and a sum beyond the
// range of int64 saturates at the largest amount instead of giving none.
// Tokens under "" have no known model: when the runner's mapping declares
// no model (modelDeclared false) they are priced as priced, the model an
// estimate would use, if passed; otherwise they count zero and are noted.
// A model without an entry, and a kind without a price, count zero and are
// noted; reasoning is never priced.
func liveEstimate(prices map[string]workflow.TokenPrice, u executor.LiveUsage, modelDeclared bool, priced string, passed bool) (int64, liveNotes) {
	var notes liveNotes
	sum := new(big.Int)
	names := make([]string, 0, len(u.Models))
	for name := range u.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c := u.Models[name]
		if c == (executor.LiveCounts{}) {
			continue
		}
		model := name
		if name == "" {
			if modelDeclared || !passed || priced == "" {
				notes.unknownModel = true
				continue
			}
			model = priced
		}
		p, ok := prices[model]
		if !ok {
			if !slices.Contains(notes.unpricedModels, model) {
				notes.unpricedModels = append(notes.unpricedModels, model)
			}
			continue
		}
		input, output := p.Input, p.Output
		for _, t := range []struct {
			kind  string
			count int64
			price *int64
		}{
			{"input", c.Input, &input},
			{"output", c.Output, &output},
			{"cache_read", c.CacheRead, p.CacheRead},
			{"cache_write", c.CacheWrite, p.CacheWrite},
		} {
			if t.count <= 0 {
				continue
			}
			if t.price == nil {
				if notes.unpricedKinds == nil {
					notes.unpricedKinds = map[string][]string{}
				}
				if !slices.Contains(notes.unpricedKinds[model], t.kind) {
					notes.unpricedKinds[model] = append(notes.unpricedKinds[model], t.kind)
				}
				continue
			}
			sum.Add(sum, new(big.Int).Mul(big.NewInt(t.count), big.NewInt(*t.price)))
		}
	}
	million := big.NewInt(1_000_000)
	q, r := new(big.Int).QuoRem(sum, million, new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return math.MaxInt64, notes
	}
	return q.Int64(), notes
}
