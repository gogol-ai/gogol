package runmodel

import "encoding/json"

// AttemptMeters is what the completion event of one attempt records about
// the live spend stop, for the work and the review; nil fields when none.
type AttemptMeters struct {
	SpendStop, ReviewSpendStop *SpendStopDetail
	LiveMeter, ReviewLiveMeter *LiveMeterDetail
}

// Any reports whether the event recorded anything of the live spend stop.
func (a AttemptMeters) Any() bool {
	return a.SpendStop != nil || a.ReviewSpendStop != nil || a.LiveMeter != nil || a.ReviewLiveMeter != nil
}

// MetersOf reads the live spend stop's fields from an event's detail.
func MetersOf(detail map[string]any) AttemptMeters {
	var a AttemptMeters
	read := func(key string, dst any) bool {
		v, ok := detail[key]
		if !ok {
			return false
		}
		b, err := json.Marshal(v)
		return err == nil && json.Unmarshal(b, dst) == nil
	}
	for _, f := range []struct {
		key string
		dst **SpendStopDetail
	}{{EventSpendStop, &a.SpendStop}, {EventReviewSpendStop, &a.ReviewSpendStop}} {
		var d SpendStopDetail
		if read(f.key, &d) {
			*f.dst = &d
		}
	}
	for _, f := range []struct {
		key string
		dst **LiveMeterDetail
	}{{EventLiveMeter, &a.LiveMeter}, {EventReviewLiveMeter, &a.ReviewLiveMeter}} {
		var d LiveMeterDetail
		if read(f.key, &d) {
			*f.dst = &d
		}
	}
	return a
}

// AttemptKey names an attempt of a task.
type AttemptKey struct {
	Task    string
	Attempt int
}

// CompletionMeters reads, from the run's journal, what the completion event
// of every attempt recorded about the live spend stop. The completion event
// of an attempt is its first event with an outcome; later events about it
// (an operator's decision) do not replace it.
func CompletionMeters(evs []EventRecord) map[AttemptKey]AttemptMeters {
	out := map[AttemptKey]AttemptMeters{}
	seen := map[AttemptKey]bool{}
	for _, ev := range evs {
		if ev.TaskID == "" || ev.Type == EventRolledBack {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(ev.Payload), &m) != nil || m["outcome"] == nil {
			continue
		}
		n, ok := m["attempt"].(float64)
		if !ok {
			continue
		}
		k := AttemptKey{Task: ev.TaskID, Attempt: int(n)}
		if seen[k] {
			continue
		}
		seen[k] = true
		if a := MetersOf(m); a.Any() {
			out[k] = a
		}
	}
	return out
}
