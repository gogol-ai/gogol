# AI Software Factory

`gogol` is a local-first, open-source execution engine for coding agents. It
runs a workflow of shell commands and agent tasks as a dependency graph,
keeps all state in one SQLite file, and recovers after an interruption. An
agent's work counts only when checks you wrote pass, and a run can work in a
git worktree of its own and land into your branch when it is done.

One binary, no external infrastructure. macOS and Linux.

You write the workflow file yourself, or `gogol plan` generates one from a
specification: an OpenSpec change, a Spec Kit feature, or
[a format of your own](docs/planning.md). A change that spans several
repositories runs as a [group](docs/groups.md) of runs, one per repository.

## What it does

- **Workflows as a graph.** Tasks with dependencies, parallelism, retries,
  timeouts and rules for what runs after a failure
  ([workflow format](docs/workflows.md)).
- **A workflow from a specification.** `gogol plan` turns the task groups of
  an OpenSpec change or a Spec Kit feature into a workflow and its prompts.
  It starts no agent, and the same input gives the same files, so you can
  read them before you run them. Other formats are described in a file or
  read by a program of yours, and then the files are the same as long as
  that program answers the same ([planning](docs/planning.md)).
- **Any coding-agent CLI.** An agent task runs a CLI described by a runner
  file; `claude`, `codex`, `qwen` and `agy` (Antigravity CLI) are built in
  ([agent tasks](docs/agent-tasks.md), [runners](docs/runners.md)).
- **Earned success.** An agent task succeeds when the agent reports
  success and your checks pass. A loop can redo the task until they do,
  optionally from a clean tree, and a second agent can review the diff
  ([checks and loops](docs/agent-tasks.md#earned-success-verdicts-and-checks),
  [review](docs/review.md)).
- **Limits on what an agent may change and spend.** A write boundary, an OS
  sandbox, per-task and per-run budgets, token usage
  ([write boundary](docs/agent-tasks.md#write-boundary-protected_files-and-writes),
  [sandbox](docs/sandbox.md), [cost](docs/cost.md)).
- **Results passed between tasks.** Declared files and structured results
  checked against a schema ([outputs](docs/outputs.md)).
- **A checkout per run.** With `--worktree`, a run works in a git worktree
  and a branch of its own. `gogol land` brings the result into your branch;
  `gogol push` verifies it, publishes it to a remote and, with `--open-pr`,
  opens a pull request on GitHub
  ([worktrees and landing](docs/worktrees.md)). A setup command of yours
  installs dependencies or generates code in every checkout gogol makes
  ([preparing a checkout](docs/worktrees.md#preparing-a-checkout)).
- **Several repositories.** A group starts one run per repository in
  dependency order, lets a later run read the results of the earlier ones,
  and lands them only after every one was checked
  ([groups](docs/groups.md)).
- **Evidence you can check later.** A hash-chained journal records the
  run, `gogol verify` re-runs its checks, and a recorded run can be replayed
  without any agent
  ([verification](docs/verification.md), [replay](docs/replay.md)).
- **Recovery.** After a crash or Ctrl-C, `gogol resume` continues the run and
  asks you about anything whose outcome it cannot know
  ([recovery](docs/recovery.md)).
- **Notifications.** A command of yours runs when a task or the run needs
  you, fails, succeeds or is interrupted: a desktop notification, a chat
  message ([workflow format](docs/workflows.md)).

## Install

```sh
go install github.com/gogol-ai/gogol/cmd/gogol@latest
```

From a checkout (Go 1.27 or newer):

```sh
go build -o gogol ./cmd/gogol
go vet ./... && go test -race ./...
```

## Try it

These need nothing but the binary. Run them from a clone of this repository:

```sh
./gogol validate examples/diamond.yaml
./gogol graph examples/diamond.yaml      # tasks, their dependencies and trigger rules
./gogol run examples/diamond.yaml        # build and test run in parallel
./gogol run examples/failing.yaml        # "deploy" is blocked by failing "check"
./gogol run examples/cleanup.yaml        # "report" and "teardown" run after "implement" fails
./gogol run examples/done-if.yaml        # kill gogol while "publish" runs; resume asks its probe first
./gogol run examples/loop.yaml           # "fix" is redone until its check passes
./gogol run examples/rollback.yaml       # "fix" starts iteration 2 on the tree as it was at the start
./gogol list
./gogol status <run-id>
./gogol logs <run-id> <task-id>
```

A whole agent run without an agent: `examples/replay.yaml` uses a stand-in
that costs nothing (see the comments at its top), and its run can be
exported into a cassette (a recording in plain files) and replayed. `examples/assumptions.yaml` uses the
same stand-in to show assumption approval: its task waits for your decision
on two assumptions the agent took on its own.

These run real agents, need their CLIs installed and logged in, and **spend
money** on your account:

```sh
./gogol runners                           # agent CLIs gogol knows about
./gogol doctor examples/tdd.yaml --worktree  # is this machine ready? (creates nothing)
./gogol run examples/agent.yaml           # claude reads the README
./gogol run examples/outputs.yaml         # claude; results passed between tasks
./gogol run examples/review.yaml          # a second agent reviews the work
./gogol run examples/tdd.yaml --worktree  # test first, change, review by codex; then: gogol land <run>
```

## A workflow

[Getting started](docs/getting-started.md) takes a workflow like this one
from the install to a verified change and its pull request.

<!-- with files: prompts/implement.md -->
```yaml
version: v1
name: example

tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md       # relative to this file
    allowed_tools: [Read, Edit, "Bash(go test:*)"]
    permission_mode: dontAsk
    max_budget_usd: 2
    timeout: 30m
    max_iterations: 3                  # redo until the checks pass
    protected_files: ["**/*_test.go"]  # the agent may not edit the tests
    checks:
      - name: tests
        command: go test ./...

  - id: report
    executor: shell
    depends_on: [implement]
    command: git diff --stat
```

```sh
gogol run workflow.yaml --worktree   # in a git worktree of its own
gogol status <run-id>
gogol land <run-id>                  # bring the verified result into your branch
gogol push <run-id> --remote origin --open-pr  # or publish it and open a pull request
```

## Documentation

| Topic | |
|---|---|
| [Getting started](docs/getting-started.md) | from the install to a first verified change and its pull request |
| [Workflow format](docs/workflows.md) | every field, the environment of a task, trigger rules |
| [Planning](docs/planning.md) | `gogol plan`: a workflow from an OpenSpec change or a Spec Kit feature, provider files and provider programs for other formats, the profile |
| [Agent tasks](docs/agent-tasks.md) | permissions, failure classes, verdicts and checks, loops, session continuation, rollback, write boundary |
| [Runners](docs/runners.md) | describing an agent CLI in a file |
| [Independent review](docs/review.md) | a second agent judges the work |
| [Cost](docs/cost.md) | token usage, estimated cost, run budget |
| [Passing results between tasks](docs/outputs.md) | output files, results, schemas |
| [Worktrees and landing](docs/worktrees.md) | a run's own checkout, `gogol land`, `gogol push` |
| [Groups](docs/groups.md) | one change across several repositories: the group file, dependencies, resuming, landing by a recorded intent |
| [Sandbox](docs/sandbox.md) | confining what agents may write, and credentials they may not read |
| [Journal integrity and verification](docs/verification.md) | `gogol journal`, `gogol verify`, `gogol report` for a reviewer |
| [Telemetry export](docs/telemetry.md) | a run as an OpenTelemetry trace, printed or sent to a collector |
| [Replay](docs/replay.md) | cassettes, `run --replay`, injected failures |
| [Pruning](docs/pruning.md) | removing the bulk copies of finished runs |
| [Console and API](docs/console.md) | `gogol serve`: runs, logs, the graph and the journal live in a browser, groups, decisions on waiting tasks, notifications, and the same over HTTP |
| [Recovery](docs/recovery.md) | what `resume` does after an interruption |
| [Commands](docs/commands.md) | every command, exit codes, the state directory |
| [Limitations](docs/limitations.md) | what gogol does not guarantee |

## Before you rely on it

Read [Limitations](docs/limitations.md). The ones that matter most:

- **No security isolation unless you enable the sandbox**, and the sandbox
  confines only where agents write and keeps them from common credential
  files: they can read everything else and use the network. It does not
  wrap shell tasks, checks or a runner that confines itself (`codex`), so
  those read the credential files as before
  ([what it confines](docs/sandbox.md#what-it-confines)). Workflow and
  runner files are executable configuration: never run one you do not trust.
- **No exactly-once.** An interrupted or retried task may run more than once;
  make commands safe to repeat. A task can declare a `done_if` command that
  `resume` runs first to ask whether the effect is already there (see
  [Recovery](docs/recovery.md#probing-an-interrupted-task)).
- **The run budget is not a hard stop.** It is checked before each attempt
  and does not stop one that is running. `execution.live_spend_stop` does,
  but on an estimate that can come late and too low (see
  [Cost](docs/cost.md#stopping-a-running-attempt)).
- **Checks prove only what they test.** Protect the files your checks run
  with `protected_files`.
- Before 1.0 the workflow format, the command line and the state directory
  may change between minor versions.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md); to report a vulnerability, see
[SECURITY.md](SECURITY.md).

## License

MIT License; see [LICENSE](LICENSE).
