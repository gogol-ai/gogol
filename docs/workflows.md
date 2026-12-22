# Workflow format

A workflow is one YAML file: its name, settings for the whole run
(`execution`) and a list of tasks. A small one:

```yaml
version: v1
name: example
tasks:
  - {id: build, executor: shell, command: go build ./...}
  - {id: test, executor: shell, command: go test ./..., depends_on: [build]}
```

`gogol validate <workflow.yaml>` checks a file without running it.

## Fields

This block lists the fields with their defaults and limits. It is not a
workflow to run: some of the fields exclude each other. Fields that only
agent tasks have (`runner`, `prompt`, `allowed_tools` and others) are in
[Agent tasks](agent-tasks.md), and `review` is in [Review](review.md).

<!-- not validated: lists all fields, some exclude each other -->
```yaml
version: v1
name: example
execution:
  max_parallel: 2          # default 1, max 64
  worktree: false          # default false; true = run in a git worktree of its own, see Worktrees
  sandbox: false           # default false; true = confine agent tasks with the OS sandbox, see Sandbox
  sandbox_write: [~/.cache/go-build]  # optional: more places a sandboxed agent may write
  sandbox_deny_read: [~/vault]  # optional: more paths a sandboxed agent may not read
  sandbox_allow_read: [~/.aws]  # optional: entries of the built-in deny list it may read
  max_spend_usd: 20        # optional run budget: total agent spend (at most 2 decimals), see Cost
  max_agent_runs: 30       # optional run budget: total agent attempts (1 to 10000), see Cost
  max_rate_limit_wait: 6h  # default for agent tasks (default 6h, 0s to 168h), see Agent tasks
  assumption_approval: off # default; task = an agent's reported assumptions need your decision, see below
  token_prices:            # optional: USD per million tokens per model, for estimated costs, see Cost
    gpt-x: {input: 1.25, cache_read: 0.125, output: 10}
  live_spend_stop: false   # default; true = stop a running agent attempt whose live estimate from
                           # token_prices passes its max_budget_usd or max_spend_usd (needs
                           # token_prices), see Cost
  notify:                  # optional: a command run when a task or the run reaches a state, see below
    command: ./notify.sh   # or just notify: ./notify.sh
    on: [needs_human, failed, run.succeeded]  # default: needs_human, failed, succeeded, interrupted
    timeout: 10s           # default 30s, at most 10m
  setup:                   # optional: a command that prepares every checkout gogol makes, see below
    command: npm ci        # required; run with /bin/sh -c
    timeout: 15m           # default 10m, from 1s to 24h
    env: [PATH, HOME]      # optional environment allowlist, as a task's
tasks:
  - id: build
    executor: shell        # shell or agent
    command: go build ./...
    depends_on: [prepare]
    trigger_rule: all_success  # default; all_done = run once dependencies settled, also after a failure, see below
    always_run: false      # default false; true = a finalizer: all_done, and runs also when the run is cancelled
    timeout: 5m            # default 10m; at most 168h
    max_attempts: 3        # default 1, at most 100; failure and timeout (not a failed check)
    max_iterations: 1      # default 1, at most 100; redo after a failed check, see Loops in Agent tasks
    rollback: none         # default; task_start = restart each automatic retry from the task start, see Loops
    retry_delay: 10s       # default 0s; at most 24h
    retry_safe: false      # default false; true = run again without asking after an interruption, see Recovery
    done_if:               # optional, shell tasks only: asked on resume whether an interrupted
      command: test -f "$GOGOL_ARTIFACT_DIR/published"   # task's effect is already there, see below
      timeout: 30s         # default 5m
    kill_grace: 5s         # default 5s, at most 10m; time from SIGTERM to SIGKILL on timeout, cancel
                           # or spend stop (0s = SIGKILL immediately)
    env: [PATH, HOME]      # optional environment allowlist, see below
    protected_files: ["**/*_test.go", Makefile]   # optional: paths the task must not change, see Write boundary
    writes: ["internal/**"]                       # optional: the only other paths it may change
    isolation: worktree    # optional, agent tasks with writes: work in a lane of its own, see Parallel lanes
    checks:                # optional: commands that must pass after the task's own work
      - {name: scope, command: ./scope.sh, lane_only: true}  # lane_only: only in the lane and its merge
    outputs: {files: {bin: bin/app}}              # optional: what it hands to its dependents
    inputs: {schema: prepare.files.schema}        # optional: what it takes from a task it depends on
```

Where to read more:

- [Agent tasks](agent-tasks.md): checks, loops, write boundary, lanes
- [Passing results between tasks](outputs.md): `outputs` and `inputs`
- [Worktrees](worktrees.md), [Sandbox](sandbox.md), [Cost](cost.md),
  [Recovery](recovery.md)

`validate` and `run` reject a file with a mistake:

- more than one YAML document, or an unknown field;
- duplicate ids, also ids or check names that differ only in case, since
  they name files;
- a task id that contains `.check-`, which names check logs;
- missing or self dependencies, and cycles;
- unsupported executors, missing commands, and bad timeouts, retry policies
  and parallelism limits;
- NUL bytes, which no argument or environment can carry;
- an `env`, `allowed_tools`, `protected_files` or `writes` key with no
  value, for example with every entry commented out. It is an error rather
  than no limit.

## Assumption approval

With `execution.assumption_approval: task`, you decide on the assumptions an
agent reports before its task succeeds (see
[Agent tasks](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed)).
The setting covers every agent task that ends with a verdict line.

- An agent task can set `assumption_approval: task` or `off` itself, and its
  own value wins.
- Shell tasks and agent tasks with `verdict: none` are never under it. They
  do not inherit the default (`validate` warns for such an agent task), and
  setting `task` on one is an error.
- `run` is a reserved value and is refused.
- A run with any task under assumption approval needs a git work tree.

## Completion probe: `done_if`

`done_if` is for a shell task whose effect is outside the working tree and
must not happen twice: a release, a message, a migration. `gogol run` never
runs it. When `gogol resume` finds the task interrupted, it runs the command
before anything else of the run:

| Exit status | Meaning | What happens |
|---|---|---|
| `0` | the effect is there | the task succeeds without running again (it is *adopted*) |
| `1` | the effect is not there | as for any interrupted task: it waits for `--retry` or `--fail`, or runs again if it is `retry_safe` |
| any other, a signal or a timeout | the probe could not tell | the task waits for you, also when it is `retry_safe` |

The command runs like a check, with the task's `env` and inputs and the
`GOGOL_*` variables of the interrupted attempt. It is never sandboxed. A task
with `done_if` cannot have `checks`, `outputs`, `protected_files`, `writes`
or `rollback`.

How to write a probe, and what it does not give, is in
[Recovery](recovery.md#probing-an-interrupted-task). `examples/done-if.yaml`
is a workflow to try it with.

## Notifications

`execution.notify` runs a command when a task or the run itself reaches a
state, so you learn that a run waits for you without running `gogol status`.

`on` lists the states. `needs_human`, `failed`, `succeeded`, `interrupted`
and `cancelled` mean a task or the run. `task.<state>` and `run.<state>` mean
only one of them: `run.succeeded` is the whole run, not each task.

`examples/notify.yaml` shows a desktop notification with `osascript` (macOS)
or `notify-send` (Linux).

The command runs with `/bin/sh -c` in the run's working directory, with
gogol's environment and:

| Variable | Value |
|---|---|
| `GOGOL_SUBJECT` | `task` or `run` |
| `GOGOL_RUN_ID`, `GOGOL_WORKFLOW` | the run and its workflow's name |
| `GOGOL_TASK_ID`, `GOGOL_ATTEMPT` | the task and its attempt; empty and `0` for the run |
| `GOGOL_STATE`, `GOGOL_PREVIOUS_STATE` | the state reached and the one before |
| `GOGOL_REASON` | why, at most 1000 bytes; empty when there is nothing to say. For a task: gogol's reason, the cause of a wait, the error class, the verdict's reason or how the attempt ended (`failed (exit 1)`). For the run: the tasks that make its state (`failed: test; blocked: deploy`) |
| `GOGOL_EVENT_SEQ`, `GOGOL_EVENT_AT` | the number of the change in the run's journal and its time (UTC). The number is unique in the run: use it to drop a repeat |

A notification gets no `GOGOL_IDEMPOTENCY_KEY`. To give a service a key,
build it from `GOGOL_RUN_ID` and `GOGOL_EVENT_SEQ`: a task's own key is the
same for all of its notifications, so a service would drop all but the first.

**It does not affect the run.** Notifications run beside the run, one at a
time and in order, and never delay a task. If the command fails, cannot be
started or is stopped, the run goes on as it would without it. The result and
exit status are written to the run's journal (`notify.started`,
`notify.finished`), and the command's output to
`runs/<run>/logs/notify.<seq>.stdout.log` and `.stderr.log` in the state
directory.

**At the end of `run` or `resume`**, the notifications that are left get one
`timeout` in all, not one each:

- A command still running after that is stopped (result `stopped`).
- Those not started by then are left for the next `resume`, which delivers
  them first. A run that ended succeeded is not resumed, so what is left of
  it is never delivered: keep commands short, or list fewer states.
- After Ctrl-C the wait is the same. A second Ctrl-C ends gogol at once.
- Even if the journal cannot be written, the run is held for at most
  `timeout` and 10s.

**Each change is notified at most once.** gogol records the start before it
runs the command, and never runs the command for that change again:

- If gogol dies after recording the start, the next `resume` records the
  result as `unknown`, whether or not the command ran, and does not notify
  again.
- If gogol dies before that, or records that the command was not run (result
  `not_run`), the next `resume` notifies the change.

A run replayed from a cassette (`run --replay`) sends no notifications. The
setting is frozen with the run, like the rest of the workflow.

**The command is trusted like a task's.** It runs with gogol's privileges and
whole environment, never sandboxed and outside every task's write boundary,
in the run's working directory while tasks work there. gogol does not watch
what it does. If it changes files there, that can change what a running task
sees, what its checks find and what goes into a run commit, and `verify`
cannot tell. Let it only send the message, and write anything it keeps (a
log, a marker) outside the working directory.

## Setup

`execution.setup` is a command that prepares every checkout gogol makes,
before anything else runs in it. A checkout holds only what git tracks, so
this is where you install dependencies (`npm ci`, `go mod download`), warm
caches and copy in ignored local files.

It runs in:

- the run's worktree, and a replay's;
- each [lane](agent-tasks.md#parallel-lanes-isolation-worktree)'s worktree,
  and the checkout where the lane's merge is checked;
- the temporary worktree where `gogol verify` and the gate of `gogol land`
  run checks again.

It does not run in your own checkout: for a run without a worktree it runs
only in `verify`.

The setting is a mapping with `command` (required), `timeout` and `env`; any
other key is an error. The command runs with `/bin/sh -c` in the same
subdirectory of the checkout as the run's tasks, with `GOGOL_RUN_ID`,
`GOGOL_SETUP_FOR`, `GOGOL_REPO_DIR` and, in a lane task's checkouts,
`GOGOL_LANE_TASK`.

**It must leave every file git sees as it found it**: what it makes must be
ignored by git. It is not a task: it is not in the task graph, is never
retried on its own and counts against no limit. The setting is frozen with
the run.

The rules, the failures and how to recover from them are in
[Worktrees](worktrees.md#preparing-a-checkout). `examples/setup.yaml` is a
workflow to try it with.

## Environment

By default a command inherits gogol's whole environment. With `env` it
receives only the listed variables that are set in gogol's environment, plus
the `GOGOL_*` variables below. This keeps secrets such as API tokens out of
tasks that do not need them, but it is not a sandbox (see
[Sandbox](sandbox.md) for one).

- **List `PATH`** (and `HOME` and so on) for tasks that run tools. Without
  it a task gets `PATH=/usr/bin:/bin`. An agent task's CLI is looked up in
  the task's own `PATH` too.
- `env: []` passes nothing but the `GOGOL_*` variables and that default
  `PATH`.
- An agent task uses `env` the same way. Without it the agent CLI also sees
  variables that configure it (`CLAUDE_CONFIG_DIR`, `ANTHROPIC_*`,
  `CODEX_HOME`), which a runner cannot check.
- Names starting with `GOGOL_` are reserved.
- On `resume`, values come from the resuming process's environment.

### Variables gogol sets

| Variable | Value |
|---|---|
| `GOGOL_RUN_ID`, `GOGOL_TASK_ID` | the run and the task |
| `GOGOL_ATTEMPT` | the attempt, from 1, over the whole task |
| `GOGOL_ITERATION` | the iteration, from 1, see [Loops](agent-tasks.md#loops-redo-until-the-checks-pass) |
| `GOGOL_IDEMPOTENCY_KEY` | the task's idempotency key, see below |
| `GOGOL_ARTIFACT_DIR` | a directory shared by all attempts of the task in this run, see below |
| `GOGOL_INPUT_<NAME>` | the path of each input of a task with `inputs`, see [Passing results between tasks](outputs.md) |
| `GOGOL_LANE_BASE` | in a task with `isolation: worktree`: the commit its change is measured from (the lane's base in the lane, the run's tip when its merge is checked), see [Parallel lanes](agent-tasks.md#parallel-lanes-isolation-worktree) |
| `GOGOL_GROUP_ID`, `GOGOL_GROUP_MEMBER`, `GOGOL_GROUP_DIR_<ID>` | in a run started by a [group](groups.md): the group, the member, and the directory of each member it depends on |

A [reviewer](review.md) gets neither `GOGOL_ARTIFACT_DIR` nor
`GOGOL_INPUT_<NAME>`.

**`GOGOL_ARTIFACT_DIR`** is for progress notes: a later attempt can read what
an earlier one left. gogol puts its own notes on failed attempts there and
never reads the task's. The directory lies in the state directory, outside
the working directory. A shell command can read it, but an agent may not be
able to: claude's file tools stay in the working directory, and in
`permission_mode: dontAsk` a Bash call with `$VARIABLES` or outside
`allowed_tools` is refused. So do not make an agent depend on it. What an
agent most needs, gogol puts in its prompt (see
[Loops](agent-tasks.md#loops-redo-until-the-checks-pass)).

### Idempotency key

An interrupted or retried task may run more than once. Give
`GOGOL_IDEMPOTENCY_KEY` to a service that deduplicates requests by key, and
it recognises the repeat as one. It helps only with services that support
such keys, and only for as long as they remember them.

The key is the same for every attempt, iteration and retry of the task in
this run, also after an interruption. It is different in every other run.
Every program gogol starts for the task receives it: each attempt, the
reviewer, each check (also when `gogol verify` runs it again) and the
`done_if` probe, but not a notification.

A task that makes several outside changes needs one key for each. Add a name
that stays the same on a retry, never `GOGOL_ATTEMPT`:

```sh
curl -H "Idempotency-Key: $GOGOL_IDEMPOTENCY_KEY:create-issue:backend" ...
```

**A replay is a run of its own**, so its shell tasks and checks run again
with a new key: a service sees each of their outside operations (opening an
issue, sending a payment) as new. Replay a workflow whose shell tasks change
something outside the tree only against a test service, or leave those tasks
out.

You can compute the key for a run and task yourself. It is `gogol-` followed
by what this prints:

```sh
printf 'gogol-idempotency-v1\0%s\0%s' RUN TASK | shasum -a 256 | cut -c1-32
```

This formula does not change between versions, so a run resumed by a later
gogol keeps its keys.

## After a failure: `trigger_rule` and `always_run`

A task normally runs only after all its dependencies succeeded, and a
failed or blocked dependency blocks it. To clean up after failed work (a
container, a temporary branch) or to write a report of what happened, give
the task a trigger rule:

```yaml
tasks:
  - {id: setup, executor: shell, command: ./make-sandbox.sh}
  - {id: implement, executor: shell, depends_on: [setup], command: make}
  - id: report
    executor: shell
    depends_on: [implement]
    trigger_rule: all_done   # runs whether implement succeeded, failed or was blocked
    command: ./summarize.sh
  - id: teardown
    executor: shell
    depends_on: [setup, implement]
    always_run: true         # all_done, and it still runs when the run is cancelled
    command: ./remove-sandbox.sh
```

- `trigger_rule: all_done` runs the task once every dependency has
  *settled*, whatever its result. Dependencies never block it.
- `always_run: true` makes it a *finalizer*. It implies `all_done`, and the
  task still runs after the first Ctrl-C (SIGINT, SIGTERM, SIGHUP), once the
  running attempts have stopped. Everything else that has not started is
  cancelled. A second Ctrl-C ends gogol at once.

| Dependency is | `all_success` (default) | `all_done` | `always_run` while cancelling |
|---|---|---|---|
| `succeeded` | runs | runs | runs |
| `failed` (any class, also refused by the run budget) or `blocked` | blocked | runs | runs |
| `pending`, `running`, `retry_waiting` | waits | waits | waits |
| `needs_human`, `interrupted` | waits | waits (runs after the decision) | cancelled, does not run |
| `cancelled` | blocked | waits (a resume runs it again) | runs |

- **The run status does not change.** A run with a failed or blocked task
  ends `failed` even if its cleanup succeeded, a run whose only failure is
  its cleanup ends `failed`, and a cancelled run stays `cancelled` after its
  finalizers ran. `run` exits 1 in all these cases.
- **Cleanup must be idempotent and tolerate nothing to clean**: a
  cancellation can come before the setup ran, and a cleanup that already
  ran is not repeated (see [Recovery](recovery.md)).
- **Prefer shell tasks for cleanup under a run budget**: an agent cleanup
  passes the budget check like any agent attempt, and may be refused
  after the budget ran out.
- **No inputs from what a report reports on.** An input must come from a
  producer that is certain to have succeeded: some dependency path from the
  task to the producer must pass only through `all_success` tasks, the task
  itself included. A report reads files in the working directory or
  `gogol status` instead.
- `status` marks such tasks (`all_done`, `always_run`) and says what they ran
  after, e.g. `all_done: ran after implement failed` or
  `always_run: ran during the cancellation, after implement cancelled`.
- `validate` rejects other values and `always_run: true` with
  `trigger_rule: all_success`. It warns about `trigger_rule: all_done` on a
  task without `depends_on`.
