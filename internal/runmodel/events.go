package runmodel

// Events of judgements: EventJudged seals the judgement of a
// returned attempt before the attempt is finished and changes no state;
// EventProtocol marks, once per run, from where attempts are judged.
const (
	EventJudged   = "task.judged"
	EventProtocol = "run.protocol"
)

// EventLanded is the journal event of a landing.
const EventLanded = "run.landed"

// Landing modes.
const (
	LandModeFF     = "ff"
	LandModeSquash = "squash" // gitmodel.KindSquash
	LandModeMerge  = "merge"  // gitmodel.KindMerge
)

// Keys of the live spend stop in an attempt's completion event: the work's
// spend stop and meter notes, and the review's.
const (
	EventSpendStop       = "spend_stop"
	EventLiveMeter       = "live_meter"
	EventReviewSpendStop = "review_spend_stop"
	EventReviewLiveMeter = "review_live_meter"
)

// Events of run notifications (execution.notify). Both are run-level
// events: EventNotifyStarted is appended before the command starts and
// names the event it notifies; EventNotifyFinished records how it ended.
// A start reserves the delivery, it does not say that the command ran: an
// event with a start is never notified again, whether or not its command
// finished, unless its EventNotifyFinished has result not_run, which
// gives the reservation back. A command is run at most once per event.
const (
	EventNotifyStarted  = "notify.started"
	EventNotifyFinished = "notify.finished"
)

// EventPROpened is the journal event of a pull request opened or found.
const EventPROpened = "run.pr_opened"

// EventPushed is the journal event of a push.
const EventPushed = "run.pushed"

// EventRolledBack is the journal event of a completed rollback.
const EventRolledBack = "task.rolled_back"

// Events of a checkout's setup (execution.setup). EventSetupStarted is
// committed before the command starts and carries the checkout's identity
// and its base hash; its sequence number is the setup's id.
// EventSetupProcess records the command's process group, before the command
// is released; EventSetupFinished names the start it ends. The store
// refuses a process or an end that names no start of the run, and a second
// end of one start.
const (
	EventSetupStarted  = "setup.started"
	EventSetupProcess  = "setup.process"
	EventSetupFinished = "setup.finished"
)
