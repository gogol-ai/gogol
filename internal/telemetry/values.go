//go:build unix

package telemetry

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/gitmodel"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// Every exported value is checked against the kind of its attribute (D9):
// records and journal payloads are read as stored, and a damaged or
// hand-edited record must not get arbitrary text into the trace through a
// field meant for an enumeration or a hash. A value that fails its check
// is left out and counted in gogol.export.invalid.

// otherError is error.type for a failure class gogol does not define, as
// the OpenTelemetry conventions name an unknown error type.
const otherError = "_OTHER"

func set(vs ...string) map[string]bool {
	m := map[string]bool{}
	for _, v := range vs {
		m[v] = true
	}
	return m
}

var (
	taskStates = set(string(runmodel.Pending), string(runmodel.Running), string(runmodel.RetryWaiting), string(runmodel.Succeeded),
		string(runmodel.Failed), string(runmodel.Blocked), string(runmodel.Cancelled), string(runmodel.Interrupted), string(runmodel.NeedsHuman))
	runStatuses = set(string(runmodel.RunRunning), string(runmodel.RunSucceeded), string(runmodel.RunFailed), string(runmodel.RunCancelled),
		string(runmodel.RunInterrupted), string(runmodel.RunNeedsHuman))
	outcomes = set(string(executor.OutcomeSucceeded), string(executor.OutcomeFailed), string(executor.OutcomeTimeout),
		string(executor.OutcomeCancelled), string(executor.OutcomeInfraError), string(executor.OutcomeUnknown))
	classes = func() map[string]bool {
		m := map[string]bool{}
		for _, c := range runmodel.ErrorClasses {
			m[string(c)] = true
		}
		return m
	}()
	verdicts = set(string(runmodel.VerdictPass), string(runmodel.VerdictFail), string(runmodel.VerdictHuman),
		string(runmodel.VerdictMissing), string(runmodel.VerdictInvalid))
	// errorTypes: a class, the outcome of an attempt that failed without
	// one, the verdict of a review that gave none, or otherError.
	errorTypes = func() map[string]bool {
		m := set(string(executor.OutcomeFailed), string(executor.OutcomeTimeout), string(executor.OutcomeInfraError),
			string(runmodel.VerdictMissing), string(runmodel.VerdictInvalid), otherError)
		for c := range classes {
			m[c] = true
		}
		return m
	}()
	verifyCounts = set(runmodel.VerifyCountKeys...)

	hex64    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitHash  = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	enumKind = map[string]map[string]bool{
		"gogol.run.status":        runStatuses,
		"gogol.task.state":        taskStates,
		"gogol.task.executor":     set(workflow.Executors()...),
		"gogol.outcome":           outcomes,
		"gogol.error_class":       classes,
		"error.type":              errorTypes,
		"gogol.verdict":           verdicts,
		"gogol.overrides_verdict": verdicts,
		"gogol.spend_stop":        set(executor.SpendLimitTask, executor.SpendLimitRun),
		"gogol.lane.result":       set("merged", "conflict", "unverified"),
		"gogol.reason":            set("operator_approve", "operator_reject", "operator_retry", "operator_fail"),
		"gogol.land.mode":         set(runmodel.LandModeFF, runmodel.LandModeSquash, runmodel.LandModeMerge),
		"gogol.verify.result":     set(runmodel.VerifyVerified, runmodel.VerifyMismatch, runmodel.VerifyUnverifiable),
		"gogol.push.outcome":      set(gitmodel.PushCreated, gitmodel.PushAlreadyRemote),
		"gogol.halt.reason":       set(runmodel.HaltMergeConflict, runmodel.HaltRunTreeChanged),
	}
	hashKind = map[string]*regexp.Regexp{
		"gogol.tree_sha256":     hex64,
		"gogol.workflow.sha256": hex64,
		"gogol.journal.head":    hex64,
		"gogol.commit":          gitHash,
		"gogol.run.base_commit": gitHash,
	}
	// identifiers are the only string attributes that may hold any text:
	// identifiers the workflow's author or gogol chose (D9). Timestamps are
	// formatted by gogol from checked times.
	identifiers = set("gogol.task.id", "gogol.workflow.name", "gogol.runner", "gen_ai.request.model", "gogol.run.id",
		"gogol.wait.until", "gogol.rate_limit.reset_at")
)

// validValue reports whether v may be exported as attribute key. A string
// must be an enumeration value, a hash of the key's format or one of the
// identifiers; a float must be finite; a key named after a value (task
// state counts, verification counts) must name a known one.
func validValue(key string, v any) bool {
	if st, ok := strings.CutPrefix(key, "gogol.tasks."); ok && !taskStates[st] {
		return false
	}
	if k, ok := strings.CutPrefix(key, "gogol.verify.counts."); ok && !verifyCounts[k] {
		return false
	}
	switch x := v.(type) {
	case string:
		if vs, ok := enumKind[key]; ok {
			return vs[x]
		}
		if re, ok := hashKind[key]; ok {
			return re.MatchString(x)
		}
		return identifiers[key]
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case int64, bool:
		return true
	}
	return false
}

// sum is a + b + c, ok false when the sum would overflow int64.
func sum(a, b, c int64) (int64, bool) {
	s := a + b
	if (a > 0 && b > 0 && s < 0) || (a < 0 && b < 0 && s >= 0) {
		return 0, false
	}
	t := s + c
	if (s > 0 && c > 0 && t < 0) || (s < 0 && c < 0 && t >= 0) {
		return 0, false
	}
	return t, true
}

// keep returns the attributes whose values are valid and the number left
// out.
func keep(attrs []attr) ([]attr, int) {
	n := len(attrs)
	attrs = slices.DeleteFunc(attrs, func(a attr) bool { return !validValue(a.key, a.val) })
	return attrs, n - len(attrs)
}

// errorType is the value of error.type and of an error status's message for
// a failure class or outcome: the value itself when gogol defines it, else
// otherError.
func errorType(v string) string {
	if errorTypes[v] {
		return v
	}
	return otherError
}

// maxTime is the latest time gogol exports: the largest signed 64-bit count
// of nanoseconds, which Go's UnixNano returns. This is gogol's own limit;
// OTLP's fixed64 timestamps reach about the year 2554.
var maxTime = time.Unix(0, math.MaxInt64)

// validTime reports whether t can be exported: after the Unix epoch (OTLP
// reads 0 as unset, and its timestamps are unsigned) and no later than
// maxTime. Others are damaged records (D16).
func validTime(t time.Time) bool { return t.After(time.Unix(0, 0)) && !t.After(maxTime) }
