package sqlite

// migrations are applied in order, all pending ones in one transaction. Never edit
// an applied migration; append a new one. The latest is 31 (interrupted-attempt rollbacks).
var migrations = []string{
	// 1: initial schema
	`
CREATE TABLE workflow_snapshots (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    sha256     TEXT NOT NULL UNIQUE,
    definition TEXT NOT NULL
);
CREATE TABLE workflow_runs (
    id            TEXT PRIMARY KEY,
    workflow_name TEXT NOT NULL,
    snapshot_id   INTEGER NOT NULL REFERENCES workflow_snapshots(id),
    workdir       TEXT NOT NULL,
    status        TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    finished_at   TEXT
);
CREATE TABLE task_runs (
    run_id        TEXT NOT NULL REFERENCES workflow_runs(id),
    task_id       TEXT NOT NULL,
    state         TEXT NOT NULL,
    attempts      INTEGER NOT NULL DEFAULT 0,
    next_retry_at TEXT,
    PRIMARY KEY (run_id, task_id)
);
CREATE TABLE task_attempts (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id      TEXT NOT NULL,
    task_id     TEXT NOT NULL,
    n           INTEGER NOT NULL,
    outcome     TEXT,
    exit_code   INTEGER,
    started_at  TEXT NOT NULL,
    finished_at TEXT,
    error       TEXT NOT NULL DEFAULT '',
    truncated   INTEGER NOT NULL DEFAULT 0,
    stdout_path TEXT NOT NULL,
    stderr_path TEXT NOT NULL,
    UNIQUE (run_id, task_id, n),
    FOREIGN KEY (run_id, task_id) REFERENCES task_runs(run_id, task_id)
);
CREATE TABLE execution_events (
    seq     INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id  TEXT NOT NULL REFERENCES workflow_runs(id),
    task_id TEXT,
    type    TEXT NOT NULL,
    payload TEXT NOT NULL,
    at      TEXT NOT NULL
);
CREATE INDEX execution_events_run ON execution_events(run_id, seq);
CREATE TABLE artifacts (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    attempt_id INTEGER NOT NULL REFERENCES task_attempts(id),
    kind       TEXT NOT NULL,
    path       TEXT NOT NULL,
    size       INTEGER NOT NULL
);
`,
	// 2: process identity of attempts, for orphan detection
	`
ALTER TABLE task_attempts ADD COLUMN pgid INTEGER;
ALTER TABLE task_attempts ADD COLUMN proc_start TEXT;
`,
	// 3: agent session and reported cost of attempts (NULL cost = unknown)
	`
ALTER TABLE task_attempts ADD COLUMN session_id TEXT;
ALTER TABLE task_attempts ADD COLUMN cost_usd REAL;
`,
	// 4: typed failure class of attempts (NULL = none)
	`
ALTER TABLE task_attempts ADD COLUMN error_class TEXT;
`,
	// 5: verdict of attempts (NULL = none read) and their checks
	`
ALTER TABLE task_attempts ADD COLUMN verdict TEXT;
ALTER TABLE task_attempts ADD COLUMN verdict_reason TEXT;
CREATE TABLE attempt_checks (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    attempt_id  INTEGER NOT NULL REFERENCES task_attempts(id),
    n           INTEGER NOT NULL,
    name        TEXT NOT NULL,
    command     TEXT NOT NULL,
    outcome     TEXT NOT NULL,
    exit_code   INTEGER,
    started_at  TEXT NOT NULL,
    finished_at TEXT NOT NULL,
    error       TEXT NOT NULL DEFAULT '',
    stdout_path TEXT NOT NULL,
    stderr_path TEXT NOT NULL,
    UNIQUE (attempt_id, n)
);
`,
	// 6: actions agents were refused for lack of permission (JSON array; NULL = none)
	`
ALTER TABLE task_attempts ADD COLUMN permission_denials TEXT;
`,
	// 7: lock file held by an attempt's processes, to recognise them after
	// their leader exited (NULL = none recorded)
	`
ALTER TABLE task_attempts ADD COLUMN proc_marker TEXT;
`,
	// 8: attempt limit set by an operator decision (--retry grants one
	// attempt), which replaces the workflow's max_attempts (NULL = none)
	`
ALTER TABLE task_runs ADD COLUMN max_attempts INTEGER;
`,
	// 9: a resume left the attempt's processes running (--fail); they are
	// checked again before the task runs again
	`
ALTER TABLE task_attempts ADD COLUMN left_running INTEGER NOT NULL DEFAULT 0;
`,
	// 10: attempts interrupted before left_running existed, whose processes
	// may have been left running: checked again before their task runs
	// again, as the build that interrupted them did
	`
UPDATE task_attempts SET left_running = 1 WHERE outcome = 'unknown' AND pgid IS NOT NULL AND pgid != 0;
`,
	// 11: iteration of a loop task an attempt belongs to (NULL = 1, from
	// before loops existed)
	`
ALTER TABLE task_attempts ADD COLUMN iteration INTEGER;
`,
	// 12: agent session an attempt continued (NULL = it started a new one)
	`
ALTER TABLE task_attempts ADD COLUMN continued_session TEXT;
`,
	// 13: paths an attempt changed against its task's write rules (JSON
	// array; NULL = clean or not guarded)
	`
ALTER TABLE task_attempts ADD COLUMN write_violations TEXT;
`,
	// 14: git worktree of a run: its root, branch and base commit (NULL =
	// the run has none)
	`
ALTER TABLE workflow_runs ADD COLUMN worktree_root TEXT;
ALTER TABLE workflow_runs ADD COLUMN worktree_branch TEXT;
ALTER TABLE workflow_runs ADD COLUMN base_commit TEXT;
`,
	// 15: run limits an operator set on resume, which replace the
	// workflow's execution.max_spend_usd / max_agent_runs (NULL = the
	// workflow's); and why the run budget refused a task's attempt (JSON;
	// NULL = it did not)
	`
ALTER TABLE workflow_runs ADD COLUMN max_spend_usd REAL;
ALTER TABLE workflow_runs ADD COLUMN max_agent_runs INTEGER;
ALTER TABLE task_runs ADD COLUMN refusal TEXT;
`,
	// 16: outputs an attempt captured (files copied into the state
	// directory, and the task's result as JSON) and the outputs an attempt
	// received as inputs, with the attempt that produced each
	`
CREATE TABLE task_outputs (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    attempt_id INTEGER NOT NULL REFERENCES task_attempts(id),
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL,
    path       TEXT NOT NULL,
    size       INTEGER NOT NULL,
    sha256     TEXT NOT NULL,
    json       TEXT,
    UNIQUE (attempt_id, kind, name)
);
CREATE TABLE task_inputs (
    attempt_id          INTEGER NOT NULL REFERENCES task_attempts(id),
    name                TEXT NOT NULL,
    producer_attempt_id INTEGER NOT NULL REFERENCES task_attempts(id),
    PRIMARY KEY (attempt_id, name)
);
`,
	// 17: what the check of an attempt's result found when it failed
	// (class schema_unmet): kind, detail and the violations as
	// JSON (NULL = no failed result check)
	`
ALTER TABLE task_attempts ADD COLUMN result_check TEXT;
`,
	// 18: the independent review of an attempt: at most one per
	// attempt, written with the attempt's finishing transition
	`
CREATE TABLE attempt_reviews (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    attempt_id    INTEGER NOT NULL UNIQUE REFERENCES task_attempts(id),
    runner        TEXT NOT NULL,
    model         TEXT,
    outcome       TEXT NOT NULL,
    exit_code     INTEGER,
    error         TEXT NOT NULL DEFAULT '',
    error_class   TEXT,
    verdict       TEXT,
    reason        TEXT,
    session_id    TEXT,
    cost_usd      REAL,
    started_at    TEXT NOT NULL,
    finished_at   TEXT,
    tree_sha256   TEXT NOT NULL,
    diff_path     TEXT,
    diff_bytes    INTEGER NOT NULL DEFAULT 0,
    changed_paths INTEGER NOT NULL DEFAULT 0,
    prompt_path   TEXT,
    stdout_path   TEXT,
    stderr_path   TEXT,
    reply_path    TEXT,
    violations    TEXT
);
`,
	// 19: rate-limit waits: the reported reset and the scheduled
	// not-before time of an attempt (NULL = none; an attempt with a wait is
	// not counted against max_attempts), and the cumulative scheduled wait
	// of a task, restarted by an operator's retry
	`
ALTER TABLE task_attempts ADD COLUMN rate_limit_reset_at TEXT;
ALTER TABLE task_attempts ADD COLUMN rate_limit_wait_until TEXT;
ALTER TABLE task_runs ADD COLUMN rate_limit_waited_ms INTEGER NOT NULL DEFAULT 0;
`,
	// 20: evidence anchors: the tree hash an attempt's evidence
	// was given on, its run commit and whether gogol made it (NULL = none),
	// the tree an operator accepted with changes; and whether a run makes
	// run commits (NULL, a run from before: it does not)
	`
ALTER TABLE task_attempts ADD COLUMN tree_sha256 TEXT;
ALTER TABLE task_attempts ADD COLUMN commit_sha TEXT;
ALTER TABLE task_attempts ADD COLUMN commit_new INTEGER;
ALTER TABLE task_attempts ADD COLUMN approved_tree_sha256 TEXT;
ALTER TABLE workflow_runs ADD COLUMN run_commits INTEGER;
`,
	// 21: the base of a review's diff: the attempt whose snapshot
	// is the tree at the start of the task and that tree's hash (NULL, a
	// review from before: its diff was against its own attempt's start),
	// the number of paths the attempt itself changed and the number changed
	// between the task's attempts, not by them (NULL = unknown)
	`
ALTER TABLE attempt_reviews ADD COLUMN base_attempt INTEGER;
ALTER TABLE attempt_reviews ADD COLUMN base_tree_sha256 TEXT;
ALTER TABLE attempt_reviews ADD COLUMN attempt_changed_paths INTEGER;
ALTER TABLE attempt_reviews ADD COLUMN between_changed_paths INTEGER;
`,
	// 22: the journal's hash chain: each event's previous hash and
	// its own hash, written in the event's transaction (NULL, an event from
	// before: it was never chained; no backfill)
	`
ALTER TABLE execution_events ADD COLUMN prev_hash TEXT;
ALTER TABLE execution_events ADD COLUMN hash TEXT;
`,
	// 23: loop rollback: the attempt an attempt rolled the tree
	// back from before its work, written when it starts (NULL = none), and
	// the rollback's result as JSON, written when it ends (NULL = none)
	`
ALTER TABLE task_attempts ADD COLUMN rollback_from INTEGER;
ALTER TABLE task_attempts ADD COLUMN rollback TEXT;
`,
	// 24: token usage and estimated cost: the usage an attempt or
	// review reported, as JSON with a key per known kind (NULL = unknown),
	// and the cost estimated from execution.token_prices in micro-USD (NULL
	// = none), apart from the reported cost_usd; written when it ends, no
	// backfill (rows from before read as unknown)
	`
ALTER TABLE task_attempts ADD COLUMN usage TEXT;
ALTER TABLE task_attempts ADD COLUMN cost_estimate_micros INTEGER;
ALTER TABLE attempt_reviews ADD COLUMN usage TEXT;
ALTER TABLE attempt_reviews ADD COLUMN cost_estimate_micros INTEGER;
`,
	// 25: agent replay: the cassette a replayed run was served
	// from, as JSON {"cassette", "source_run", "allow_prompt_drift"} (NULL
	// = a real run); written when the run is created, no backfill (runs
	// from before read as real)
	`
ALTER TABLE workflow_runs ADD COLUMN replay TEXT;
`,
	// 26: assumption approval: the assumptions an attempt's
	// worker and reviewer reported, named by the engine within their task,
	// with the hash of their text, their state and the operator's answer;
	// on an attempt, why it left its task waiting for a person (NULL =
	// it did not, or an attempt from before), how many assumptions its
	// worker and its reviewer reported (NULL = no valid list was read) and
	// what the validation of the worker's list found (NULL = nothing); no
	// backfill
	`
CREATE TABLE task_assumptions (
    run_id     TEXT NOT NULL,
    task_id    TEXT NOT NULL,
    attempt    INTEGER NOT NULL,
    id         TEXT NOT NULL,
    source     TEXT NOT NULL,
    position   INTEGER NOT NULL,
    decision   TEXT NOT NULL,
    reason     TEXT NOT NULL,
    impact     TEXT NOT NULL,
    sha256     TEXT NOT NULL,
    state      TEXT NOT NULL,
    answer     TEXT NOT NULL DEFAULT '',
    decided_at TEXT,
    PRIMARY KEY (run_id, task_id, id),
    FOREIGN KEY (run_id, task_id) REFERENCES task_runs(run_id, task_id)
);
ALTER TABLE task_attempts ADD COLUMN wait_cause TEXT;
ALTER TABLE task_attempts ADD COLUMN assumptions_reported INTEGER;
ALTER TABLE task_attempts ADD COLUMN review_assumptions_reported INTEGER;
ALTER TABLE task_attempts ADD COLUMN assumptions_check TEXT;
`,
	// 27: groups of runs: a group started in this directory, its
	// frozen file and members, the child commands it started (operations,
	// with the receipt each left), the results it recorded of its members'
	// runs, its landing intents and the members' landings, and its own
	// hash-chained events (keyed by the group id, as a run's are by the run
	// id). A member's run lives in the member's own state directory.
	`
CREATE TABLE groups (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    file_path   TEXT NOT NULL,
    file_text   TEXT NOT NULL,
    file_sha256 TEXT NOT NULL,
    status      TEXT NOT NULL,
    landing     TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
);
CREATE TABLE group_members (
    group_id   TEXT NOT NULL REFERENCES groups(id),
    position   INTEGER NOT NULL,
    member_id  TEXT NOT NULL,
    dir        TEXT NOT NULL,
    workflow   TEXT NOT NULL,
    depends_on TEXT NOT NULL,
    PRIMARY KEY (group_id, member_id)
);
CREATE TABLE group_operations (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id        TEXT NOT NULL REFERENCES groups(id),
    member_id       TEXT NOT NULL,
    kind            TEXT NOT NULL,
    number          INTEGER NOT NULL,
    check_only      INTEGER NOT NULL DEFAULT 0,
    run_id          TEXT NOT NULL,
    lock_file       TEXT NOT NULL,
    workflow_sha256 TEXT NOT NULL DEFAULT '',
    deps            TEXT NOT NULL DEFAULT '[]',
    receipt_begin   TEXT NOT NULL DEFAULT '',
    receipt_end     TEXT NOT NULL DEFAULT '',
    outcome         TEXT NOT NULL DEFAULT '',
    exit_code       INTEGER,
    leftover        TEXT NOT NULL DEFAULT '',
    replaces        TEXT NOT NULL DEFAULT '',
    started_at      TEXT NOT NULL,
    ended_at        TEXT,
    UNIQUE (group_id, member_id, kind, number)
);
CREATE TABLE group_results (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id     TEXT NOT NULL REFERENCES groups(id),
    member_id    TEXT NOT NULL,
    run_id       TEXT NOT NULL,
    status       TEXT NOT NULL,
    journal_head TEXT NOT NULL,
    branch_tip   TEXT NOT NULL,
    tree_sha256  TEXT NOT NULL,
    dir          TEXT NOT NULL,
    reconciled   INTEGER NOT NULL,
    marks        TEXT NOT NULL,
    recorded_at  TEXT NOT NULL
);
CREATE TABLE group_intents (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id   TEXT NOT NULL REFERENCES groups(id),
    mode       TEXT NOT NULL,
    no_sandbox INTEGER NOT NULL,
    state      TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE group_intent_members (
    intent_id     INTEGER NOT NULL REFERENCES group_intents(id),
    position      INTEGER NOT NULL,
    member_id     TEXT NOT NULL,
    run_id        TEXT NOT NULL,
    branch        TEXT NOT NULL,
    expected_head TEXT NOT NULL,
    started       INTEGER NOT NULL DEFAULT 0,
    ended         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (intent_id, member_id)
);
CREATE TABLE group_landings (
    group_id     TEXT NOT NULL REFERENCES groups(id),
    member_id    TEXT NOT NULL,
    run_id       TEXT NOT NULL,
    branch       TEXT NOT NULL,
    head_before  TEXT NOT NULL,
    commit_sha   TEXT NOT NULL,
    mode         TEXT NOT NULL,
    gate         TEXT NOT NULL,
    no_sandbox   INTEGER NOT NULL,
    overrides    TEXT NOT NULL,
    contained    INTEGER NOT NULL,
    journal_head TEXT NOT NULL,
    intent_id    INTEGER NOT NULL,
    conforms     INTEGER NOT NULL,
    why          TEXT NOT NULL,
    recorded_at  TEXT NOT NULL,
    PRIMARY KEY (group_id, member_id, run_id)
);
CREATE TABLE group_events (
    seq       INTEGER PRIMARY KEY AUTOINCREMENT,
    group_id  TEXT NOT NULL REFERENCES groups(id),
    member_id TEXT,
    type      TEXT NOT NULL,
    payload   TEXT NOT NULL,
    at        TEXT NOT NULL,
    prev_hash TEXT NOT NULL,
    hash      TEXT NOT NULL
);
CREATE INDEX group_events_group ON group_events(group_id, seq);
`,
	// 28: the completion probe of an interrupted task: the record
	// of an attempt's latest done_if probe as JSON, NULL when it was never
	// probed, and whether the attempt ended with its program known not to
	// have run.
	`
ALTER TABLE task_attempts ADD COLUMN probe TEXT;
ALTER TABLE task_attempts ADD COLUMN not_started INTEGER NOT NULL DEFAULT 0;
`,
	// 29: task lanes: the tree the run's worktree must hash to
	// while lanes hold it and the tip it belongs with, the run's halt (a
	// JSON record of its first cause, NULL when none), and one row per
	// generation of a task's lane with its current integration. At most
	// one lane of a run holds an open intent.
	`
ALTER TABLE workflow_runs ADD COLUMN tree_expected TEXT;
ALTER TABLE workflow_runs ADD COLUMN halt TEXT;
CREATE TABLE lanes (
    run_id      TEXT NOT NULL,
    task_id     TEXT NOT NULL,
    generation  INTEGER NOT NULL,
    state       TEXT NOT NULL,
    record      TEXT NOT NULL,
    PRIMARY KEY (run_id, task_id, generation),
    FOREIGN KEY (run_id, task_id) REFERENCES task_runs(run_id, task_id)
);
CREATE UNIQUE INDEX lanes_open_intent ON lanes(run_id) WHERE state = 'intended';
`,
	// 30: attempt judgements: the sealed record of what a
	// returned attempt's evidence was, as JSON, stored before the attempt is
	// finished; NULL for attempts without one (also every attempt from
	// before this migration).
	`
ALTER TABLE task_attempts ADD COLUMN judgement TEXT;
`,
	// 31: interrupted-attempt rollbacks: 1 for an
	// attempt that was rollback-eligible when it was created (NULL when it
	// was not, and for every attempt of an older binary), and the record of the rollback that
	// undid it as JSON, NULL when none. Raising the version also makes the
	// previous release refuse a state a pending rollback has not restored.
	`
ALTER TABLE task_attempts ADD COLUMN rollback_eligible INTEGER;
ALTER TABLE task_attempts ADD COLUMN interrupted_rollback TEXT;
`,
}
