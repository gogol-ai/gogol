package executor

import "github.com/gogol-ai/gogol/internal/runmodel"

// How an attempt ended, why it failed and what it used and spent are
// entities of a run: package runmodel declares them. An executor reports
// them, so this package keeps the names as aliases.
type (
	Outcome     = runmodel.Outcome
	ErrorClass  = runmodel.ErrorClass
	Usage       = runmodel.Usage
	SpendStop   = runmodel.SpendStop
	LiveMeter   = runmodel.LiveMeter
	PromptDrift = runmodel.PromptDrift
)

const (
	OutcomeSucceeded       = runmodel.OutcomeSucceeded
	OutcomeFailed          = runmodel.OutcomeFailed
	OutcomeTimeout         = runmodel.OutcomeTimeout
	OutcomeCancelled       = runmodel.OutcomeCancelled
	OutcomeInfraError      = runmodel.OutcomeInfraError
	OutcomeUnknown         = runmodel.OutcomeUnknown
	SpendLimitTask         = runmodel.SpendLimitTask
	SpendLimitRun          = runmodel.SpendLimitRun
	ClassTransient         = runmodel.ClassTransient
	ClassFatal             = runmodel.ClassFatal
	ClassBudget            = runmodel.ClassBudget
	ClassUnmet             = runmodel.ClassUnmet
	ClassUnknown           = runmodel.ClassUnknown
	ClassViolation         = runmodel.ClassViolation
	ClassSchemaUnmet       = runmodel.ClassSchemaUnmet
	ClassStalled           = runmodel.ClassStalled
	ClassRateLimited       = runmodel.ClassRateLimited
	ClassAnchorFailed      = runmodel.ClassAnchorFailed
	ClassRollbackFailed    = runmodel.ClassRollbackFailed
	ClassMergeConflict     = runmodel.ClassMergeConflict
	ClassMergeUnverified   = runmodel.ClassMergeUnverified
	ClassBranchMoved       = runmodel.ClassBranchMoved
	ClassCommitMissing     = runmodel.ClassCommitMissing
	ClassCheckpointMissing = runmodel.ClassCheckpointMissing
	ClassSetupFailed       = runmodel.ClassSetupFailed
)

// ErrorClasses and GogolClasses are runmodel's lists.
var (
	ErrorClasses = runmodel.ErrorClasses
	GogolClasses = runmodel.GogolClasses
)

// MicrosUSD renders an amount in micro-USD as USD (runmodel.MicrosUSD).
func MicrosUSD(m int64) string { return runmodel.MicrosUSD(m) }
