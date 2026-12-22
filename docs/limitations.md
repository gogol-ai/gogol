# Limitations (please read)

What gogol does not guarantee, grouped by what you use:

- **Every run**: [Security and isolation](#security-and-isolation),
  [Repeats and recovery](#repeats-and-recovery),
  [Timeouts, processes and logs](#timeouts-processes-and-logs),
  [Platforms and filesystems](#platforms-and-filesystems)
- **Agents**: [Agent CLIs](#agent-clis), [Budget and cost](#budget-and-cost),
  [Write boundary, reviews and outputs](#write-boundary-reviews-and-outputs),
  [Assumption approval](#assumption-approval)
- **Worktrees and results**: [Worktrees and setup](#worktrees-and-setup),
  [Lanes](#lanes), [Landing and pushing](#landing-and-pushing),
  [Groups](#groups)
- **Other features**: [Planning](#planning), [Evidence](#evidence),
  [Replay](#replay), [Telemetry, console and pruning](#telemetry-console-and-pruning)

## Security and isolation

- **There is no security isolation unless you enable the sandbox.** Shell
  commands and agent CLIs run with your privileges and, unless the task sets
  `env`, your full environment. The built-in runners let agents edit only the
  working directory, as far as the agent CLI's own permission flags hold.
- **Workflow and runner files are executable configuration.** Never run one you
  do not trust.
- **The [sandbox](sandbox.md) confines what agents write, and little of what
  they read.** It keeps them from a fixed list of credential paths and the ones
  you add ([Denied paths](sandbox.md#denied-paths)). An agent can still read your
  other files and use the network, reach keys through `ssh-agent` or the
  keychain, and see its environment. Shell tasks and checks
  are not confined. A runner with `own_sandbox` (Codex) is as confined as its
  own CLI is. A daemon an agent can talk to, such as a Docker socket, writes on
  its behalf.
- **The state directory is protected from sandboxed agents only.** Shell tasks,
  checks, agents without `--sandbox` and any other process of your user can
  write it. Edits to the journal can be detected, not prevented, and a rewrite
  of the whole journal only with a head you saved elsewhere. The rest is checked
  by `gogol verify`. See
  [Journal integrity and verification](verification.md).
- **`--worktree` is not a sandbox.** Agents can still write outside the
  worktree.

## Repeats and recovery

- **No exactly-once.** A task cut off while its command ran is `interrupted`:
  gogol cannot know whether its effect happened, and running it again can repeat
  it. An attempt that ended before gogol died is completed by `resume` without
  running anything again (see
  [Recovery](recovery.md#attempts-that-ended-before-gogol-stopped)). To make
  commands safe to repeat, use the `GOGOL_*` variables and `retry_safe`.
  `GOGOL_IDEMPOTENCY_KEY` helps only with a service that supports such keys and
  still remembers this one.
- **A [`done_if` probe](recovery.md#probing-an-interrupted-task) is not
  exactly-once either.** It lets `resume` skip an interrupted task whose effect
  is already there, but:
  - gogol does not check that your command observes the task's effect;
  - only exit status 1 means that the effect is absent, so reduce a tool's own
    statuses to 0 and 1; anything else leaves the task waiting for you;
  - it must change nothing and be safe to repeat;
  - an effect that appears after the probe answered `not done` is repeated by a
    retry;
  - a probe whose gogol process is killed may keep running, and nothing detects
    it;
  - an adopted task has no recorded files: `verify` checks that the answer was
    recorded, not that the effect exists.
- **[Rolling back an interrupted attempt](recovery.md#rolling-back-an-interrupted-attempt)
  covers only some agent tasks**: in a worktree run, with a confined agent, a
  task that runs alone, and `retry_safe`.
  - A runner that confines itself (`own_sandbox`) is trusted, not checked.
  - A repository that stores its refs as `reftable` is not covered.
  - An agent that commits makes every interruption of its task wait for you
    (`branch_moved`). gogol commits the result itself, so prompts need not ask
    agents to commit.
  - During a rollback git commands are held off, but not programs that write
    files without git, or commands such as `git clean`.
- **`retry_safe` needs `max_attempts` of 2 or more**; `validate` warns
  otherwise.
- **A resume runs cancelled tasks again**, also one that only decides another
  task. `--fail <task>` keeps a cancelled task from running again; it then
  fails. `run` and `resume` print this whenever a task is cancelled.
- **Resume with the same gogol version or a newer one.** An older one ignores
  settings it does not know: it can run guarded tasks unguarded, skip reviews
  and setups, and ignore outputs and budget limits. Do not resume a run with an
  older gogol while its attempts may still run; it may take them for gone.

## Timeouts, processes and logs

- **Stopping takes up to the grace period.** A timeout or a cancellation sends
  `SIGTERM` to the task's process group, and `SIGKILL` after `kill_grace`. A
  program that exited before its timeout or `stall_timeout` keeps its exit
  status, even if a process it left behind holds its output open.
- **A second Ctrl-C (or SIGTERM) quits at once** and leaves running tasks behind
  for `resume --kill-orphans`. Such a task dies when it writes output, which
  nothing reads any more.
- **Closing the terminal cancels the run** like Ctrl-C, unless gogol was started
  with `nohup`.
- **A task ends with its program.** Processes it left in its process group, such
  as background jobs, are stopped. A process that starts its own session or
  process group (`setsid`, daemons) escapes this and is not found later.
- **No terminal input.** A command that asks for a password or a host key on the
  terminal fails at once.
- **Stalls are measured only while gogol runs.** An attempt cut off by gogol's
  own death is `unknown`, never stalled, and a resumed attempt starts a new
  clock. A stall or a timeout may fire right after the machine wakes up.
- **Finding processes left by a killed gogol** needs `lsof` outside Linux, and
  `ps` on Unix systems other than Linux and macOS. Without them such processes
  are reported, not stopped.
- **Logs are cut at 10 MiB per stream**; the beginning is kept. A `json` or
  `text` agent reply cut there cannot be read and fails the attempt. A `jsonl`
  reply (the built-in runners) is read from the whole stream, and the log's end
  is kept separately. A single line over 10 MiB is skipped.

## Platforms and filesystems

- **macOS and Linux.** Windows is not supported.
- **The Linux sandbox** (bubblewrap) needs user namespaces, which Ubuntu 24.04
  restricts by default. In a Docker container it starts only with
  `--security-opt seccomp=unconfined` or `--privileged`. See
  [Sandbox](sandbox.md#when-the-sandbox-cannot-be-used).
- **The macOS sandbox** uses `sandbox-exec`, which Apple has deprecated.
- **State must be on a local filesystem.** Network and FUSE filesystems (NFS,
  SMB, 9P, sshfs, ...) are refused unless you set `GOGOL_ALLOW_NETWORK_FS=1`.
  The check is best effort.
- **In a container, run gogol under an init process** (`docker run --init`,
  tini). As process 1 it warns, and finished processes of tasks accumulate as
  zombies; timeouts, cancellation and `--kill-orphans` still work.

## Agent CLIs

- **Rate limits (`claude`, `codex`).** gogol waits for a reset only when the
  reply names one in the form gogol expects; otherwise a rate limit is retried
  like any transient error. `codex` reports no reset. A waiting `gogol run` stays
  in the foreground.
- **`qwen`** offers less than `claude`; see
  [the qwen runner](runners.md#the-built-in-qwen-runner).
  - It has no tool allowlist: with `auto-edit` the agent may edit any file in
    its working directory. The write boundary and the sandbox still apply.
  - It has no spend limit, reports no cost, and runs no shell command in the
    offered modes.
  - It has no failure classes: a rate-limited or overloaded Qwen fails as
    `unknown` and needs you.
  - A resumed session reports cumulative usage.
  - gogol reads the output of version 0.30.6. A newer Qwen that changes its
    output fails attempts as `unknown`.
  - Some models need a tool taken away
    ([Qwen with a local model](runners.md#qwen-with-a-local-model)).
- **`qwen` tasks refuse some checkouts.** An attempt is refused while
  `.qwen/settings.json`, `.qwen/.env` or `.env` exists in the working directory
  or in a directory above it, up to your home directory (or the root, for a
  working directory outside it). Qwen would read it, and an agent could write
  one that sends prompts, code and your key to another server. So a project with
  a `.env` in its checkout or above it cannot run qwen tasks, also not in a
  worktree below it. Only your environment and `~/.qwen` choose the server and
  the key; without `--sandbox` an agent can still change `~/.qwen`.
- **`agy`** works on macOS only, with one version (1.6.1), so pin it; other
  versions are refused. See
  [the agy runner](runners.md#the-built-in-agy-runner-antigravity-cli).
  - A reviewer in `plan` may not run any command, not even `ls`; one try fails
    the review. Any refused action fails the attempt.
  - Commands that agy runs see another `HOME`, so tools that need your own home
    configuration fail.
  - With `--sandbox` agy cannot save a refreshed sign-in and refreshes it on
    every attempt.
  - If an unsandboxed agent changed agy's home, the next attempt is refused;
    remove the named path or start a new run.

## Budget and cost

- **The [run budget](cost.md#run-budget-limit-what-a-whole-run-may-spend) is
  checked before an attempt starts.** It does not stop a running one; the agent
  CLI's own `max_budget_usd` does that, and a CLI that overshoots its cap
  overshoots the run's limit by as much.
- **With `execution.live_spend_stop` gogol also stops a running attempt**, for
  runners that report usage while they work, such as `claude` but not `codex`.
  This is not exact either (see
  [Stopping a running attempt](cost.md#stopping-a-running-attempt)):
  - the estimate is a lower bound from your `token_prices` and arrives after the
    spending;
  - a stop at the run's limit can come early, because an attempt of unknown cost
    counts as its cap;
  - another attempt may start for up to `kill_grace` while one is being stopped.
- **Costs are what the agent reports.** An attempt that reports none counts as
  its cap.

## Write boundary, reviews and outputs

- **The write boundary is not a sandbox.** `protected_files` and `writes` cover
  only files that git sees in the working directory. Ignored files (build
  output, `node_modules`) and paths outside are neither compared nor protected.
  - Only protected paths are restored, to their content from before the attempt.
    A change you make to one of them meanwhile is overwritten.
  - Anything else that changes the tree during an attempt (an editor, a
    background build) is reported as a violation.
  - Guarded attempts run one at a time.
- **A reviewer's change is undone, not prevented, without `--sandbox`.** A write
  outside the working directory or to an ignored file is not seen. Text in the
  diff can try to steer the reviewer; rely on checks. A transient API error of a
  reviewer needs you. Reviewed tasks copy every listed file before each attempt
  and run one at a time.
- **[Task outputs](outputs.md) can be replaced** by whoever can write the state
  directory. Text from one task enters the next agent's prompt as data, and a
  model may obey it. A declared file is copied only if it is a regular file
  reached without symbolic links; a process still running in the background can
  change it meanwhile.

## Assumption approval

- **The list of assumptions is the agent's own.** gogol requires it and checks
  its form, but cannot tell that a decision was left out. A reviewer is a second
  chance, not a guarantee.
- **gogol cannot detect an attempt that departs from your decisions.** Later
  attempts are told your decisions; only a reviewer, who sees them too, can
  object.
- **Your decisions can come too late.** Tasks that do not depend on a waiting
  task go on and may change the tree it was judged on. Your decisions are then
  refused, and the task needs one more attempt (`--retry`).
- **`--approve` does not work for such a task**, whatever it waits for: decide
  its assumptions, run it again or reject it.
- It needs a git work tree.

## Worktrees and setup

- **A worktree has only what git has.** Ignored files such as `node_modules`
  are not there, submodules are not initialised, and your repository's hooks run
  when it is created. It needs a repository with a commit and no uncommitted
  changes to tracked files. See [Worktrees](worktrees.md).
- **A [setup](worktrees.md#preparing-a-checkout) runs once per checkout**: again
  in every lane, every merge of a lane and every checkout in which `gogol verify`
  re-runs checks. Nothing is shared, so a slow setup makes these slow.
  - A setup that installs "the latest" makes `verify` diverge over time: install
    from lock files.
  - What it reads from `GOGOL_REPO_DIR` is your checkout as it is at that moment.
  - The content of submodules it initialises is not evidence.
  - You must be able to delete what it leaves (a Go module cache needs
    `-modcacherw`), or the next clean checkout fails.

## Lanes

- **[Lanes](worktrees.md#lanes-a-worktree-per-task) merge text, not meaning.** A
  merge is checked with that task's own checks only, so two lanes can pass and
  still break each other. Put checks of the whole tree in a task that depends on
  the lanes.
- **Without the sandbox an agent can write outside its lane.** If it changes the
  run's tree, gogol halts the run (`run tree changed`) before anything is
  committed or merged. A write into another lane is not noticed; it is judged as
  that lane's work.
- **While lanes run, no other task runs.**
- **A conflict halts the run.** Tasks not yet started are cancelled until you
  retry the conflicting one.
- **A merge that was killed or failed halfway stays open.** `gogol resume`
  completes it, or refuses and names the commands that restore the worktree.

## Landing and pushing

- **[`gogol land`](worktrees.md#landing-a-run) fast-forwards by default** and
  refuses when your branch moved since the run started. `--squash` and `--merge`
  then land after a gate; they need git 2.38 or newer, do not resolve conflicts,
  and re-run only the run's own checks.
- `land` never rebases, lands only into the branch checked out where you run it,
  does not run your repository's hooks, and cannot land into a repository that
  requires signed commits.
- `worktree remove` recognises a squash merge only while every path the branch
  changed still has its content in your branch.
- **[`gogol push`](worktrees.md#pushing-a-run) only creates one new branch.** It
  verifies the run first and cannot be overridden. It needs git 2.31 or newer and
  sends no tags or push options.
  - **Every commit in the branch's history is published**, also content that one
    task added and a later one removed.
  - Its commits carry gogol's identity and no signature; a remote that requires
    signed commits or verified authors rejects them.
  - The push URL and your `pre-push` hook come from your git configuration and
    are trusted, as in your own `git push`. A change to that configuration while
    the command runs may not be detected.
  - Your remote-tracking branches are updated by your next fetch.
  - It never asks for a password.
  - A pushed branch is not landed, and what the hosting service checks and merges
    is not part of the run's evidence. A network URL that leads back to the same
    repository is not recognised.
- **`--open-pr` works with GitHub only**, through your `gh` login, and not from a
  fork. gogol does not change the pull request afterwards or track whether it is
  merged or closed.

## Groups

See [Groups](groups.md).

- **A group's landing is not atomic.** One that stops after some members is
  recorded and continued, never undone. It keeps its mode, and no member can be
  resumed while it is open.
- **A later member's checks see a snapshot, not the merged commit**: the earlier
  member's files, read-only, without `.git` and ignored files. The snapshot is
  checked before and after each use; a change that is made and reverted in
  between is not seen. A check that uses it can be reproduced only through the
  group, while the snapshot exists. gogol does not remove snapshots.
- **Some members run again.** A member with dependencies that you resumed by
  hand, or whose command was killed, is run again.
- A landing whose command was killed before it reported its end cannot be
  confirmed; the group then ends `landed_outside_intent`.
- Members run one at a time, a gated landing runs every check twice, and
  overrides are not accepted.

## Planning

See [Planning](planning.md).

- **Tasks must be Markdown checkboxes**: under headings, at the top level, or one
  section per file. A [provider file](planning.md#provider-files) describes such
  a format. Rules it cannot express (another way to write dependencies, files
  found by listing a directory) need a
  [provider program](planning.md#provider-programs).
- **A provider file is trusted**: its notes go into every prompt.
- **A provider program is trusted and unconfined.** `gogol plan` runs it only
  with `--allow-provider-exec`, with your privileges. A process that leaves its
  process group keeps running, and what the program itself changed stays changed,
  also when the plan is refused. The same input gives the same plan only if the
  program answers the same; the plan's `reply sha256` shows when it did not.
- **Inferred dependencies know only write areas and named files.** With
  `infer_dependencies: true`, a group that reads a file it neither writes nor
  names can start before the group that writes it is merged. Its checks on the
  merge and the `final` tasks catch that. Name the file in the task, or write a
  `Depends on:` line. See
  [Inferring dependencies](planning.md#inferring-dependencies).

## Evidence

What `gogol journal` and `gogol verify` cannot show is listed with each command:
[journal](verification.md#journal-integrity-save-the-head),
[verify](verification.md#what-it-cannot-do).

## Replay

See [Replay](replay.md).

- **Not every run can be replayed.** Runs without a worktree, runs with lanes and
  attempts whose files cannot be rebuilt cannot be exported. Your decisions
  during a run are not replayed.
- **A check that depends on where the repository lives gives another result.**
  The replay shows the check's command and both outputs, but does not make it
  pass.

## Telemetry, console and pruning

- **A [telemetry export](telemetry.md) is not evidence**; use `journal`, `verify`
  and `report` for that.
  - Names you chose (workflow, task ids, runners, models) are exported as written,
    without a check for secrets.
  - Sending a run again may leave the earlier copy next to the new one.
  - The trace goes in one request, so a collector can refuse a large run; print it
    instead.
  - A run or attempt whose stored time cannot be read stops the export, as it
    stops `report`.
- **The [console](console.md) takes decisions, nothing more.** Starting runs,
  landing, pushing, pruning and stopping processes stay terminal commands, and
  groups are shown only. It serves one state directory, on this machine. It shows
  a change within about half a second, and a gogol process that died within about
  2 seconds. Notifications need an open tab and are best effort.
- **A [pruned](pruning.md) run cannot be resumed**, even with `--retry` of a task
  that would not have needed what was removed. Some of its attempts may no longer
  be exportable into a cassette.
