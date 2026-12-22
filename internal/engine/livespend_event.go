package engine

import (
	"github.com/gogol-ai/gogol/internal/runmodel"
)

// metersExcess is the measured excess the attempt's work and review recorded.
func metersExcess(a runmodel.AttemptMeters) micros {
	var e micros
	for _, m := range []*runmodel.LiveMeterDetail{a.LiveMeter, a.ReviewLiveMeter} {
		if m != nil {
			e = satAdd(e, toMicros(m.ExcessUSD))
		}
	}
	return e
}

// measuredExcess is the run's measured excess: the sum of the excesses its
// completion events recorded.
func measuredExcess(evs []runmodel.EventRecord) micros {
	var e micros
	for _, a := range runmodel.CompletionMeters(evs) {
		e = satAdd(e, metersExcess(a))
	}
	return e
}

// MeasuredExcessUSD is the run's measured excess in USD, from its events.
func MeasuredExcessUSD(evs []runmodel.EventRecord) float64 { return measuredExcess(evs).usd() }
