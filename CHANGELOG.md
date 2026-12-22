# Changelog

All notable changes to this project are documented in this file.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Before 1.0 the workflow format, the command line and the state directory
may change between minor versions.

## [0.1.0] - 2026-12-22

First public release, for macOS and Linux, under the MIT License.

### Workflows

- Shell and agent tasks as a dependency graph, with trigger rules, retries,
  timeouts, loops with rollback to the task start, task outputs, and results
  checked against a JSON Schema subset. See docs/workflows.md.
- Earned success: a task succeeds by its checks and, for an agent, its
  verdict, not by its exit code alone. A second agent can review the work,
  and `assumption_approval` puts what an agent decided on its own before a
  person.
- `protected_files` and `writes` limit which files a task may change.
  `gogol validate` and `gogol run` warn about an agent task that runs once
  and whose checks neither of them protects.
- `execution.setup` prepares every checkout gogol makes (dependencies,
  generated code) before tasks or checks run in it.
- `execution.notify` runs a command when a task or the run reaches a listed
  state.
- `GOGOL_IDEMPOTENCY_KEY` gives every program of a task a key that is the
  same for all its attempts in a run.
- `gogol validate`, `gogol graph` and `gogol doctor` check a workflow, print
  its task graph, and check that this machine can run it.

### Agents

- Any coding-agent CLI described by a runner file can run a task. `claude`,
  `codex`, `qwen` (Qwen Code) and `agy` (Antigravity CLI, macOS only) are
  built in; `gogol runners` lists what is available. See
  docs/runners.md.
- A runner file says how to pass the prompt, continue a session, and read
  the reply, the cost, the token usage, refused actions and the class of a
  failure.
- An OS sandbox confines where agents may write (`--sandbox`; Seatbelt on
  macOS, bubblewrap on Linux) and keeps them from reading common credential
  files (`~/.ssh`, `~/.aws`, `~/.config/gh`, `~/.kube`, `~/.gnupg` and
  others). `execution.sandbox_deny_read` adds paths;
  `execution.sandbox_allow_read` takes an entry off the built-in list, which
  an agent needs when it reads one of these files itself: `claude` through
  Amazon Bedrock or Google Vertex AI (`["~/.aws"]` or `["~/.config/gcloud"]`),
  or an agent that pushes over SSH (`["~/.ssh"]`). See docs/sandbox.md.
- `gogol run` and `gogol doctor` warn when agents run without a sandbox and
  neither the workflow nor a flag says that this is meant.
- Run budgets (`max_spend_usd`, `max_agent_runs`), estimated costs from
  `token_prices`, stall detection, waiting for a rate limit to reset, and
  `live_spend_stop`, which stops a running agent whose estimated cost passes
  its limit. See docs/cost.md.

### Runs in git

- A run can work in a git worktree of its own (`--worktree`), and
  independent agent tasks can run at the same time in lanes
  (`isolation: worktree`), each merged only after its checks pass on the
  merge. See docs/worktrees.md.
- `gogol land` brings a run's result into a branch by fast-forward, squash
  or merge behind a gate that re-runs the checks.
- `gogol push` publishes a verified run as a new branch, and `--open-pr`
  opens a GitHub pull request with a summary of the evidence.
- `gogol group` runs and lands one change across several repositories. See
  docs/groups.md.

### Recovery and evidence

- State is kept in one SQLite file. After a crash `gogol resume` continues
  the run: finished attempts are completed from their recorded judgement,
  interrupted ones are rolled back and retried where that is safe, a
  `done_if` probe can tell whether a shell task's effect is already there,
  and the rest wait for a decision. See docs/recovery.md.
- A hash-chained journal records every change of state (`gogol journal`).
  `gogol verify` re-runs the checks of a finished run and compares its
  records; `gogol report` prints a Markdown summary for a reviewer.
- `gogol status`, `list` and `logs` show runs and attempts; `status` and
  `list` also print JSON.
- `gogol serve` is a local console and HTTP API that follows runs and takes
  the decisions waiting tasks need. See docs/console.md.
- `gogol telemetry export` prints a run as an OpenTelemetry trace or sends
  it to a collector.
- `gogol cassette` exports a run as plain files, which `gogol run --replay`
  replays without starting an agent, also with injected faults. See
  docs/replay.md.
- `gogol prune` frees the space of finished runs.

### Plans from specifications

- `gogol plan` writes a workflow and its prompts from an OpenSpec change or
  a Spec Kit feature: one agent task per group that still has an unticked
  checkbox, with the runner, tools, budget and checks taken from a profile.
  It runs no agent and gives the same files for the same inputs. See
  docs/planning.md.
- Groups depend on each other by `Depends on:` lines or, with
  `infer_dependencies`, by the files they touch, and can run in lanes.
- Other specification formats are described by a provider file, or read by a
  program (only with `--allow-provider-exec`); `gogol providers` lists them.
