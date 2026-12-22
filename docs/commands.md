# Commands

`gogol --help` prints the same reference in the terminal; `gogol --version`
prints the version. Run every command from the directory you started the run
in, or name its state with `--state-dir DIR` (see
[State directory](#state-directory)). Every command that reads or writes
state takes that flag.

- [Check a workflow](#check-a-workflow)
- [Run and resume](#run-and-resume)
- [Look at runs](#look-at-runs)
- [Check the evidence](#check-the-evidence)
- [Land, push and clean up](#land-push-and-clean-up)
- [Replay](#replay)
- [Plan](#plan)
- [Groups](#groups)
- [Exit codes](#exit-codes)
- [JSON run status](#json-run-status) and [JSON run list](#json-run-list)
- [State directory](#state-directory)
- [Checking the environment](#checking-the-environment)

## Check a workflow

None of these runs a task or starts an agent.

| Command | Purpose |
|---|---|
| `gogol validate <file>` | Check a workflow, with its runners and prompts |
| `gogol doctor <file> [--worktree \| --no-worktree] [--sandbox \| --no-sandbox]` | Check what `gogol run` with the same flags would need of this machine; see [Checking the environment](#checking-the-environment) |
| `gogol graph <file>` | Check a workflow as `validate` does and print its tasks, each after the tasks it depends on |
| `gogol runners [--workflow FILE]` | List agent runners, their source and capabilities |

`graph` prints one line per task: its direct dependencies (`-` for none) and
its trigger rule (`all_success`, `all_done` or `all_done (always_run)`). It
does not check the worktree, write boundary or sandbox, as `run` does when it
starts.

## Run and resume

| Command | Purpose |
|---|---|
| `gogol run <file> [-v] [--worktree \| --no-worktree] [--sandbox \| --no-sandbox] [--run-id ID]` | Execute a workflow |
| `gogol resume <run-id> [-v] [--retry T]... [--fail T]... [--kill-orphans]` | Continue after an interruption or cancellation, or run failed tasks again |
| `gogol resume <run-id> [--approve T]... [--reject T]... [--retry T]... [--accept-changes T]... [--reason TEXT]` | Decide tasks waiting for a person |
| `gogol resume <run-id> --assumption-decisions FILE... [--reason TEXT]` | Accept or reject each assumption a task reported, one YAML file per task; see [Deciding assumptions](recovery.md#deciding-assumptions) |
| `gogol resume <run-id> [--max-spend-usd USD] [--max-agent-runs N] --retry T` | Raise the run budget and run a task the budget refused; see [Run budget](cost.md#run-budget-limit-what-a-whole-run-may-spend) |
| `gogol resume <run-id> ... [--expect-head HASH] [--ack-file FILE]` | Apply the decisions only to the state you looked at, and record whether they were taken; see [Deciding on the state you saw](recovery.md#deciding-on-the-state-you-saw) |

**`run`**

- Ctrl-C cancels the run. A second Ctrl-C quits at once.
- `-v` prints each task's start and end as it happens.
- `--worktree` runs the workflow in a git worktree of its own; see
  [Worktrees](worktrees.md). `--sandbox` confines what agents may write and
  keeps them from common credential files. It wraps the agents only: not
  shell tasks or checks, and not a runner that confines itself, such as
  `codex`, which reads those files as before; see
  [What it confines](sandbox.md#what-it-confines).
- `--run-id` creates the run with an id you chose, of the form gogol
  generates (`YYYYMMDD-HHMMSS-xxxxxx`). A program that records the id first
  can find the run after a crash and cannot start it twice: an id that names
  an existing run, or whose branch `gogol/ID` or worktree path exists, is
  refused with exit code 2. Generated ids start with the local date and time
  the run started, as `status` and `list` show it.

**`resume`**

- `--accept-changes T` goes with `--approve T` and needs `--reason`: it
  approves a task although the tree changed since the task was judged.
- An interrupted task with a
  [`done_if` probe](recovery.md#probing-an-interrupted-task) is probed first,
  unless you decide it with `--retry` or `--fail`. One line per probe is
  printed when it ends:

  ```text
  Task T adopted: its done_if probe passed (attempt N); it does not run again
  Task T: done_if probe answered not done (attempt N)
  Task T: done_if probe gave no answer (<reason>)
  ```

  A task that still needs your decision is listed with what its probe
  answered.

## Look at runs

| Command | Purpose |
|---|---|
| `gogol status <run-id> [--json]` | State of the run and of each task; `--json`: see [JSON run status](#json-run-status) |
| `gogol list [--status S] [--json]` | All runs of this working directory; `--json`: see [JSON run list](#json-run-list) |
| `gogol logs <run-id> <task-id> [--attempt N]` | Output of an attempt, the last one by default |
| `gogol logs <run-id> [<task-id>] --setup` | Output of the run's last [setup](worktrees.md#preparing-a-checkout), or of the last setup in a checkout of that lane task |
| `gogol serve [--addr HOST:PORT] [--read-only] [--open]` | Show the runs in a browser and serve them over HTTP, on this machine only. It also takes decisions, which continue a run as `gogol resume` does, unless you give `--read-only`; see [Console and API](console.md) |

**`status`** shows failures, blocked tasks and the stored journal head, which
it does not check. It adds a line or detail for:

- a task with a [`done_if` probe](recovery.md#probing-an-interrupted-task):
  `done_if: not done` or `done_if: no answer (<reason>)` while it is
  interrupted, `adopted: done_if passed (attempt N)` once it was adopted;
- a worktree run with a [setup](worktrees.md#preparing-a-checkout):
  `Setup: ok (42s)`, `Setup: failed (exit 1)` or
  `Setup: failed (changed: <paths>)`;
- a [lane](worktrees.md#lanes-a-worktree-per-task) task: its lane and how far
  its merge got;
- a halted run: why it halted and how to go on.

**`list`** prints `no runs` if there are none. A landed run reads `succeeded
(landed)`, or `(landed, squash)` or `(landed, merge)` for those modes, with
`, gate overridden` added when you overrode the gate. A replayed run reads
`succeeded (replayed)`. `--status S` shows only the runs with status S:
`running`, `succeeded`, `failed`, `cancelled`, `interrupted`, `needs_human` or
`landed`. `succeeded` also matches landed runs. An unknown S exits 2; no match
prints `no runs with status S`.

**`logs`** also shows what the attempt's prompt said about earlier attempts
and the attempt's failure note. The output of a `done_if` probe follows under
`==> done_if probe of attempt N: <result>: <command> <==`. Without
`--attempt`, that includes the probe of an earlier attempt if that is where
the probe is.

## Check the evidence

| Command | Purpose |
|---|---|
| `gogol journal <run-id> [--expect-head HASH]` | Check that the run's journal was not edited, and that it holds a head you saved; see [Journal integrity](verification.md#journal-integrity-save-the-head) |
| `gogol verify <run-id> [--workflow FILE] [--expect-head HASH] [--at COMMIT] [--task T] [--no-sandbox]` | Re-run a run's checks in a temporary checkout and check its records; see [Verifying a run](verification.md#verifying-a-run) |
| `gogol report <run-id> [--format markdown]` | Print a Markdown summary of a run for a reviewer; see [Reporting a run](verification.md#reporting-a-run-for-a-reviewer) |
| `gogol telemetry export <run-id> [--endpoint URL [--allow-incomplete]] [--timeout DUR]` | Print a run as an OpenTelemetry trace, or send it to a collector; see [Telemetry export](telemetry.md) |

## Land, push and clean up

| Command | Purpose |
|---|---|
| `gogol land <run-id> [--expect-head HASH] [--accept-changes --reason TEXT]` | Land a succeeded worktree run into your current branch by fast-forward |
| `gogol land <run-id> --squash\|--merge [--expect-head HASH] [--workflow FILE] [--accept-unverified --reason TEXT] [--no-sandbox]` | Land as a squash or merge commit, after a gate that verifies the run and re-runs its checks on the merged tree |
| `gogol land <run-id> ... [--check] [--into BRANCH[@COMMIT]] [--require-tree DIR=HASH]... [--require-snapshot DIR=HASH]...` | Check a landing without making it, or bind it to a branch, commit or tree; see the table below |
| `gogol push <run-id> --remote NAME [--branch NAME] [--workflow FILE] [--expect-head HASH] [--no-sandbox] [--body FILE] [--open-pr [--base BRANCH] [--draft] [--forge NAME]]` | Verify a succeeded worktree run and push it as one new branch, optionally with a pull request |
| `gogol worktree remove <run-id> [--force]` | Remove a run's git worktree, and its branch if it is proven landed, merged or squash-merged; see [Worktrees](worktrees.md) |
| `gogol prune [<run-id>] [--older-than DUR] [--include-failed] [--apply]` | Report, and with `--apply` remove, the bulk copies of finished runs; a pruned run cannot be resumed; see [Pruning a run](pruning.md) |

**`land`** takes these flags with any kind of landing; see
[Landing a run](worktrees.md#landing-a-run):

| Flag | Effect |
|---|---|
| `--check` | Run the preconditions and the gate, and stop before gogol commits or moves anything. The re-run checks are your commands and can have effects. A passed check promises nothing about a later landing |
| `--into BRANCH[@COMMIT]` | Refuse unless the checkout is on BRANCH (and at COMMIT, or the landing is already there) |
| `--require-tree DIR=HASH` | Refuse unless DIR hashes to HASH after the gate. Repeatable |
| `--require-snapshot DIR=HASH` | Refuse unless DIR is an intact [dependency snapshot](groups.md#dependency-snapshots) of the tree HASH. Repeatable |

**`push`** creates the branch `gogol/<run-id>` unless `--branch` names
another, at the verified commit, and records the push. It never forces,
updates or deletes a remote branch. `--body FILE` writes a Markdown summary of
the run's evidence for a pull request. `--open-pr` opens a pull request with
that summary, on GitHub through `gh`; it refuses before anything is pushed
when `gh` is missing or signed out, and never changes a pull request
afterwards. See [Pushing a run](worktrees.md#pushing-a-run).

**`worktree remove`** removes a run's
[lanes](worktrees.md#lanes-a-worktree-per-task) first, and deletes a lane's
branch when the run's branch contains it. `--force` removes a worktree with
uncommitted changes, which are lost; it does not delete an unlanded branch.

## Replay

A cassette is a recording of a finished run in plain files. See
[Replay](replay.md).

| Command | Purpose |
|---|---|
| `gogol cassette export <run-id> DIR [--allow-incomplete] [--scrub TEXT]...` | Record a finished worktree run into a new cassette; `--scrub` hides a literal value; a run with lanes is refused |
| `gogol run --replay DIR [<file>] [-v] [--allow-prompt-drift]` | Replay a cassette in a new worktree with no agent, and compare it with the recording; a replayed run is never landed or resumed |
| `gogol cassette inject SRC DST --at TASK:N --insert\|--replace --fault KIND [--resets-in DUR] [--exit N]` | Write a new cassette with one injected agent failure; see [Injecting failures](replay.md#injecting-failures-into-a-replay) |
| `gogol cassette rehash DIR` | Accept a cassette you edited by hand: recompute its hashes and mark it as edited |

## Plan

| Command | Purpose |
|---|---|
| `gogol plan <provider> <spec-dir> --out DIR [--profile FILE] [--force] [--allow-provider-exec]` | Write a workflow and its prompts from a specification, without running an agent; see [Planning](planning.md) |
| `gogol providers` | List the specification providers `plan` can use, with where each comes from and what it shadows |

The built-in providers are `openspec` (an OpenSpec change) and `speckit` (a
Spec Kit feature); you can add [provider files](planning.md#provider-files).
`--allow-provider-exec` lets `plan` run a provider that is a
[program](planning.md#provider-programs). Without it such a plan is refused
before anything runs; with any other provider the flag does nothing.
`providers` shows a program's command, protocol and the flag it needs, and does
not run it.

## Groups

A group is one change across several repositories: one worktree run per member
in dependency order, one verdict, and a landing that checks every member before
it lands any. See [Groups](groups.md).

| Command | Purpose |
|---|---|
| `gogol group validate <group.yaml>` | Check a group file |
| `gogol group run <group.yaml> [-v]` | Start the group |
| `gogol group status <group-id>`, `gogol group list` | Show one group, or all groups of this directory |
| `gogol group resume <group-id> [--new-run] [-v] [-- RESUME-ARGS...]` | Go on with the first member that is not done |
| `gogol group land <group-id> [--squash\|--merge] [--no-sandbox] [--expect-head HASH]` | Check every member, then land them in order |
| `gogol group journal <group-id> [--expect-head HASH]` | Check the group's journal |

## Exit codes

In general, `0` is success, `1` means the run did not succeed or an operation
failed, and `2` means the command was refused: wrong usage, an invalid
workflow, or something that does not fit the state of the run. When a command
fails after it changed something, its message says what is left. A run id that
is not known exits 1 with `status`, `logs`, `resume`, `land`, `push` and
`worktree remove`, and 2 with the other commands.

| Command | 0 | 1 | 2 |
|---|---|---|---|
| `run`, `resume` | the run succeeded | the run is failed, cancelled, interrupted or needs a person | usage, an invalid workflow, a decision that does not fit the run, a worktree that cannot be made or resumed in, a sandbox that cannot be set up |
| `run --replay` | the replay matches the recording | a fact differs, or an attempt failed with `replay:` | refused before a run was created |
| `doctor` | ready, possibly with warnings | a check failed | usage or an invalid workflow |
| `status` | shown, whatever the run's status | the run cannot be found or read | usage |
| `list` | listed | the state cannot be read | usage, or an unknown `--status` |
| `serve` | stopped by a signal | any other failure | an address that is not loopback, a port in use, another server on the state directory, a database of another schema version |
| `journal` | the chain verifies, and holds the saved head if you gave one | the chain is broken or the saved head is not found | it cannot be checked |
| `verify` | verified | a mismatch was found | it cannot be verified |
| `report` | printed | printed, but the journal chain is broken (no head is given); or stdout could not be written | nothing was printed |
| `telemetry export` | printed or sent | printed or sent, but the journal chain is broken; or stdout could not be written; or sending failed | nothing was done: usage, a refused endpoint, an incomplete run without `--allow-incomplete`, an unknown run, unreadable records, invalid headers |
| `land` | landed, or already landed | an operation failed after the checks | refused; nothing changed |
| `push` | pushed, or already recorded as pushed | the transfer, the record, the summary or the pull request failed | refused before anything was sent, also when the run does not verify or `--open-pr` has no usable `gh` |
| `worktree remove` | removed | an operation failed | it cannot be removed as asked |
| `prune` | the report or removal finished, also with skipped runs | a removal failed | usage, an unknown run, or a named run that is not eligible or is owned by another process |
| `cassette export` | written | writing failed; nothing is left | refused; nothing was written |
| `cassette inject`, `cassette rehash` | written | writing failed | refused; nothing was written or changed |
| `plan` | the plan was written, or nothing is left to plan | writing failed; the directory is as it was | refused before anything was written |
| `providers` | listed | a listed provider cannot be used, or a provider directory cannot be listed | usage |
| `group validate` | valid | | invalid |
| `group run`, `group resume` | every member is done | the group stopped at a member, also when its run could not be created | usage, or the next member may not start; members before it may have run |
| `group land` | the group is `landed` | a landing stopped, or the group is `landed_outside_intent` | refused; no new landing was started |
| `group journal` | as `journal` | as `journal`, and when a member's run is past its latest recorded result | as `journal` |
| `group status`, `group list` | shown | | an unknown group |

## JSON run status

`gogol status <run-id> --json` writes one JSON object. Read `schema_version`
before you use the rest. A run that cannot be found or read exits 1 with a
message on stderr and nothing on stdout. Dates and times use RFC 3339.

Version 1 has the fields below. Those marked *optional* are left out when they
do not apply; ignore fields you do not know.

**The run**

| Field | Content |
|---|---|
| `run_id`, `workflow`, `status`, `started_at` | the run; `status` is the stored status |
| `finished_at` | *optional*: when the run finished |
| `replayed` | whether the run is a [replay](replay.md) |
| `orchestrator_active` | *optional*, for a run stored as `running`: whether a gogol process still owns it. It is read after the status, so a run that finishes in between can show `"running"` with `false` |
| `journal` | `events`, `unchained_events` and the stored `head`. An empty head means that there are no events or that the last one has no hash. `gogol journal` checks the chain; this does not |
| `setup` | *optional*, once the setup of the run's worktree started; see below |
| `worktree` | *optional*, for a run in a worktree: `path`, `branch`, `base_commit` |
| `cost` | *optional*, for a run with an agent task; see below |
| `budget` | *optional*, for a run with limits; see below |
| `tasks` | the tasks; see below |

- `setup` has `for` (`run` or `replay`), `result` (`running`, `ok`, `failed`,
  `timeout`, `changed`, `refused`, `cancelled`, `interrupted` or `error`) and
  `started_at`. When finished it also has `finished_at`, `duration_ms`,
  `exit_code`, the paths in `changed` or `refused`, `error`, `error_class`
  (`setup_failed`), and the `stdout` and `stderr` logs, relative to the state
  directory.
- `cost` has the same sums as `gogol report`: `usd`; `lower_bound` when some
  attempt or review reported no cost; `estimated` when some cost comes from
  `execution.token_prices`; and the report's lines `text` (Total) and `tokens`
  (Tokens).
- `budget` has `limit_usd`, `spent_usd`, `spent_lower_bound`, `reserved_usd`,
  `limit_agent_runs`, `agent_runs`, and `text`, the report's Budget line.

**A task**

| Field | Content |
|---|---|
| `id`, `state`, `attempts` | the task and how many attempts it had |
| `last_attempt` | *optional*: the latest attempt, also while it runs; see below |
| `blocked_by` | *optional*: the ids of the tasks that directly block it |
| `next_retry_at` | *optional*: when a scheduled retry starts |
| `refusal` | *optional*: the run budget refused the task, possibly before any attempt; see below |
| `probe` | *optional*: the recorded `done_if` probe; see below |
| `adopted` | *optional*: `true` when the task succeeded because its probe answered `done`; the attempt it probed keeps its `unknown` outcome |
| `decision` | *optional*: what a waiting or interrupted task needs from you; see below |
| `cost` | *optional*: an agent task's cost per attempt, as the report's Cost column |

- `last_attempt` has `number`, `iteration`, `started_at`, `checks`, and when
  available `finished_at`, `outcome`, `exit_code`, `error_class`, `verdict`,
  `verdict_reason` and `error`. Each check has a name, an outcome, and any
  recorded exit code and error. A reviewed attempt has `review`: `runner`, `model`,
  `outcome`, `exit_code`, `error`, `error_class`, `verdict`, `reason`, and
  `violations`, the number of changes the reviewer made.
- `refusal` has `kind`, `spend` or `agent_runs`. For `spend` it gives the
  limit and the amounts spent, reserved and needed in `*_usd` fields, and
  `excess_usd`, what the live spend stop measured above a cap (gogol's
  estimate; see [Stopping a running attempt](cost.md#stopping-a-running-attempt)).
  For `agent_runs` it gives the counts `limit`, `used` and `needed`. Zero
  values may be left out.
- `probe` has `attempt`, `result` (`done`, `not_done` or `undetermined`) and a
  readable `reason`. The attempt can be an earlier one than `last_attempt`.
- `decision` has `cause`, a readable `reason`, and `actions`: names of
  `gogol resume` flags without the `--`. A decision on assumptions includes
  the open `assumptions` with their ids. Replayed runs have no actions.
  `resume` checks the state again before it applies a decision.

Use the status and cause fields in scripts, and show the reason to a person.

## JSON run list

`gogol list --json [--status S]` writes one JSON object with `schema_version`
(1) and `runs`, newest first and empty when there are none. Each run has:

| Field | Content |
|---|---|
| `run_id`, `workflow`, `status`, `started_at` | the run |
| `finished_at` | when finished |
| `landed` | when landed: the land mode |
| `gate_overridden` | when true |
| `replayed` | whether the run is a replay |
| `orchestrator_active` | for a `running` run: whether a gogol process still owns it |
| `waiting` | the number of tasks waiting for a person or interrupted |

An unknown S exits 2 with nothing on stdout. `GET /api/v1/runs` of
[`gogol serve`](console.md) answers the same object.

## State directory

gogol keeps everything about a run in a state directory outside your project:
the database, logs, prompts and agent replies. There is one per working
directory:

```text
$XDG_STATE_HOME/gogol/<dir>-<hash>/      # by default ~/.local/state/gogol/<dir>-<hash>/
```

`run` prints it. `<dir>` is the name of the working directory with symbolic
links resolved. So run `status`, `logs`, `list` and `resume` from the directory
you started the run in, or name the state with `--state-dir DIR` or
`GOGOL_STATE_DIR`.

```text
<state>/state.db                         SQLite: runs, tasks, attempts, events
<state>/runs/<run-id>/logs/              stdout/stderr per attempt
<state>/runs/<run-id>/setup/             stdout/stderr and base listing per setup
<state>/runs/<run-id>/artifacts/<task>/<attempt>/   prompt, reply, notes of agent attempts
<state>/worktrees/                       the runs' worktrees
<state>/verify/<run-id>/                 logs of gogol verify
<state>/serve.json, serve.lock, serve/   address, token and decisions of gogol serve (see Console and API)
```

- **Keep it outside the working directory.** Agents may write the working
  directory, so a state directory inside it would let an agent change what a
  resume runs. `run` warns about one, also when a symbolic link leads there.
- **It is private.** Only you can read it (directories `0700`, files `0600`):
  it holds prompts, agent transcripts and whatever checks print.
- **It must be on a local filesystem**; see
  [Limitations](limitations.md#platforms-and-filesystems).
- **A resume uses the stored workflow**, not the file as it is now. If the
  stored copy no longer matches its hash or is not valid, `resume` refuses.

## Checking the environment

`gogol doctor <file>` tells you, before a first run, whether this machine can
run the workflow, and lists everything that stands in the way at once. It takes
the flags of `gogol run` that change what the run needs (`--worktree`,
`--no-worktree`, `--sandbox`, `--no-sandbox`, `--state-dir`) and prints one
line per finding, `ok`, `warn` or `FAIL`:

```text
ok    workflow  "tdd" is valid (4 tasks, max_parallel 1)
ok    runner    claude: /usr/local/bin/claude (task tests, task implement)
FAIL  runner    codex: program "codex" not found on PATH (review of implement); install it, or name it by its absolute path in a runner file (gogol runners lists them)
FAIL  git       tracked files have uncommitted changes (src/main.go); the worktree is made from HEAD (1a2b3c4) and would not have them: commit or stash them first
ok    state     /home/me/.local/state/gogol/project-3e3339d877ac (the run will create it)
ok    sandbox   bubblewrap (bwrap) confines implement, tests

Not ready: 2 problem(s) above would stop or fail the run
```

When nothing failed, the last line is `Ready:` with the `gogol run` command,
quoted so that you can paste it into a shell.

| Area | What is checked |
|---|---|
| `workflow` | The file, as `gogol validate` checks it, with its warnings. An invalid workflow stops here with exit 2 |
| `runner` | The program of every agent task's and review's runner can be found |
| `git` | With a worktree: one can be made. Without: the workflow needs none |
| `setup` | Only with [`execution.setup`](worktrees.md#preparing-a-checkout): the command that will prepare the run's checkouts, with its timeout, and that `/bin/sh` exists. A warning when the run would work in the current directory, where no setup runs. The command is not run |
| `state` | The state directory exists or can be made, is writable and is on a local filesystem |
| `sandbox` | When requested: the sandbox starts, no `sandbox_write` path is inside the state directory, no [denied path](sandbox.md#denied-paths) covers what an agent needs, and which tasks it confines. A warning, as `run` gives, when agents would run unconfined and nobody chose that |

Details:

- **`runner`.** A program is looked up as the run will look it up: a bare name
  in the PATH of the task's environment (only `/usr/bin:/bin` with an `env`
  allowlist that does not pass `PATH`), an absolute path as given, and for an
  interpreter also the script it runs. The program is not started. For `agy`,
  doctor also fails on a system other than macOS and when an administrator's
  settings file for it exists, since each refuses every attempt. Its version,
  and files in the checkout that refuse an attempt, are checked only by the
  attempt; see [the agy runner](runners.md#the-built-in-agy-runner-antigravity-cli).
- **`git` with a worktree.** The directory must be in a repository whose HEAD
  is a commit, with no uncommitted changes to tracked files. Untracked files
  and submodules are warnings: the worktree will not have them. There must be
  no branch named `gogol`, which would leave no room for `gogol/<run-id>`, and
  the git directory must be writable.
- **`git` without a worktree.** No task may roll back, and guarded, reviewed
  or assumption-approval tasks need a git work tree.
- **`state`.** An existing `state.db` must be a regular file of yours that you
  can read and that looks like an SQLite database, and so must SQLite's files
  beside it. Its schema and content are not checked. Without a worktree, a
  state directory inside the working directory of agent tasks is a warning.

Doctor creates nothing: no state directory, run, worktree or branch. It leaves
the git index and an existing database as they were, and starts no agent; the
sandbox check runs a trivial program in the sandbox, as `run` does. It does not
check the programs of shell tasks, whether an agent CLI is signed in, or the
network. A ready report does not guarantee that the run succeeds.
