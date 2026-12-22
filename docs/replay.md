# Replay: cassettes and injected failures

A finished worktree run can be exported into a **cassette**, a recording in
plain files, and replayed later without any agent. No `claude` or `codex`
process starts, so the agents cost nothing and need no credentials. gogol serves
their recorded replies and file changes, and does everything else for real:
prompts, verdicts, checks, shell tasks, rollbacks, loops, budget decisions and
commits.

**Shell tasks, checks and the setup really run again**, with your privileges.
If one calls a paid service, needs a login or changes something outside the
repository, so does the replay. Look at them before you replay a run.

Use it as a regression test without agent costs: of gogol, of an edited workflow or of a
runner file, against what real agents once did. You can also
[inject a failure](#injecting-failures-into-a-replay), such as a rate limit, to
see how a workflow reacts.

## Replaying a run

```
$ gogol cassette export 20260105-101500-a1b2c3 /tmp/cassette
Cassette 14f3ee3027b8 written to /tmp/cassette: 3 agent attempt(s), 1 review(s), 3 blob(s), 6 check output(s), 12810 bytes, from run 20260105-101500-a1b2c3
Not scrubbed: the agents' streams, prompts and replies and the output of checks are included as
recorded, apart from the worktree root, the state directory, the repository, the home directory and
the run id, which are replaced by placeholders. Session ids, model names, file contents and command
output in the streams, what the checks printed (checks/), commit SHAs and host or user names
elsewhere are kept: review the cassette before you commit it.
Replay it with: gogol run --replay /tmp/cassette

$ gogol run --replay /tmp/cassette
Run 20260105-102000-b2c3d4 started (state: ...)
Replaying cassette 14f3ee3027b8 (recorded run 20260105-101500-a1b2c3): no agent runs; replies, reviews, costs and tokens are the recording's
The cassette is trusted executable configuration: its shell tasks and checks run with your privileges
...
Cost:     $0.05 recorded in the cassette (replayed: nothing was spent)
...
Replay: the replay ran the recorded workflow snapshot
Replay: 4 attempts and 1 review match the recording (cassette 14f3ee3027b8)
```

To try this without an agent, use `examples/replay.yaml`. Its agent is a
stand-in script, `examples/runners/gogol-fake-agent`, that costs nothing. From a
clone of the gogol repository:

```sh
export PATH="$PWD/examples/runners:$PATH"
gogol run examples/replay.yaml
gogol cassette export <run-id> /tmp/cassette
gogol run --replay /tmp/cassette
```

### Exporting

`gogol cassette export <run-id> DIR` writes a new directory. The run must be
finished and must have run in a worktree. A run with a
[lane](worktrees.md#lanes-a-worktree-per-task) (`isolation: worktree`) cannot be
exported or replayed.

**Review the cassette before you commit it.** Export replaces the worktree
root, the state directory, the repository, the home directory and the run id by
placeholders (`@@GOGOL_WORKTREE@@`, `@@GOGOL_STATE@@`, `@@GOGOL_REPO@@`,
`@@GOGOL_HOME@@`, `@@GOGOL_RUN@@`), and nothing else. If an agent or a check
printed a token, the cassette has it. A path containing `"`, `\`, `<`, `>`, `&`
or a control character cannot be replaced reliably; export and replay refuse it.

**`--scrub TEXT`**, repeatable, replaces a value you know of, such as a
hostname or a token, by `@@GOGOL_SCRUBBED@@`:

- It applies to prompts, agent output, the commands and output of checks, and
  recorded error messages.
- It does not apply to `blobs/` (the content of changed files),
  `workflow.json` or `cassette.json`. Export names each file that still holds a
  value.
- TEXT must be at least 4 bytes, without the characters above. It is never
  restored, and the cassette says how many values were scrubbed, not which.
- The cassette keeps hashes of the unscrubbed prompts, so it still replays. A
  short or guessable value could be guessed from such a hash and the rest of the
  prompt.

**Incomplete attempts.** Export refuses (exit 2), with one line per attempt,
when an attempt cannot be replayed:

- the files it left cannot be rebuilt, for example the last failed attempt of a
  task that was neither reviewed nor rolled back;
- its task has no `writes`, `protected_files`, `review` or `rollback`, and it
  changed files or the workflow's `max_parallel` is not 1: gogol then does not
  know which files the attempt changed;
- its output was cut at the log size limit;
- it was interrupted or cancelled;
- it broke the write boundary, or its reviewer changed files.

```
  implement attempt 3: no record of the tree it left (failed, not reviewed, not rolled back, no run commit, worktree changed since)
gogol: cassette export refused: run ... has 1 attempt(s) that cannot be replayed; nothing was written (export them as not replayable with --allow-incomplete)
```

`--allow-incomplete` writes them as not replayable. A replay that reaches one
fails it with `replay: task T attempt n is not replayable: <reason>`.

### What a cassette holds

| Path | Content |
|---|---|
| `cassette.json` | the source run, its base commit, the facts a replay is compared with, your decisions during the run, and the SHA-256 of every other file |
| `workflow.json` | the workflow the run executed |
| `attempts/<task>.<n>/` | an agent attempt: prompt, stdout, stderr, how its process ended, and the paths it changed (`delta.json`) |
| `attempts/<task>.<n>/review/` | the attempt's review: the same without `delta.json` |
| `blobs/` | the content of the changed files |
| `checks/<task>.<n>/<check>/` | the end of a check's output, `stdout.log` and `stderr.log`, for agent and shell tasks |

The cassette's id is the SHA-256 of `cassette.json`, shown as its first 12
digits.

- **Shell tasks are not recorded.** They run again in a replay, with a new
  `GOGOL_IDEMPOTENCY_KEY`, so a service that deduplicates by key sees their
  outside operations as new (see
  [Idempotency key](workflows.md#idempotency-key)).
- **Check output is never compared.** It explains a check that gives another
  result. At most the last 65,536 bytes of each stream are kept. A check that
  printed more than 10 MiB was already cut there when it ran, so its recorded
  end is not the end of what it printed. A log that is gone at export gives a
  warning (`check output not recorded: ...`).

How an attempt's process ended is replayed too:

| Recorded end | Replayed as |
|---|---|
| `exit`: the program exited | the same exit code; the reply is read from the recorded output |
| `timeout`: stopped at its `timeout` | outcome `timeout` |
| `stalled`: stopped as stalled | outcome `timeout`, class `stalled` |
| `start_failure`: the program could not start | outcome `infra_error` with the recorded error |
| `spend_stop`: gogol stopped it for its spending (`execution.live_spend_stop`) | outcome `failed`, class `budget`, with the recorded stop |
| `forbidden_tool`: gogol stopped it for a tool its runner forbids (`output.forbidden_tools`), or for a line too long to check | outcome `failed`, class `fatal`, with the recorded reason |

A replay never measures spending itself. It uses what the recorded run
measured, so it refuses the same tasks for the budget.

### Running a replay

`gogol run --replay DIR` makes a new worktree from the recorded base commit and
runs the recorded workflow there. Uncommitted changes in your checkout do not
matter. The repository of the current directory must have the base commit.

**A cassette is trusted executable configuration**, like a workflow file: a
replay runs its shell tasks and checks with your privileges.

- **With another workflow.** `gogol run --replay DIR workflow.yaml` runs that
  file, with the current runner files, against the recorded agents. The output
  says whether the workflow is the recorded one. An edit can change a prompt,
  also through a check: the next attempt's prompt quotes the check that failed.
  Such a replay needs `--allow-prompt-drift` (below).
- **Flags.** `--worktree`, `--no-worktree`, `--sandbox` and `--no-sandbox` are
  usage errors: a replay always has its own worktree and starts no agent to
  confine.
- **Time and money.** Waits for retries and rate limits are not slept. Costs,
  tokens and budgets are the recording's, and gogol says so wherever it shows
  them.
- **Setup.** [`execution.setup`](worktrees.md#preparing-a-checkout) runs for
  real before the first task, with `GOGOL_SETUP_FOR=replay`. It is neither
  recorded nor compared. If it fails, the run fails with class `setup_failed`
  (exit code 1) and nothing is compared; fix the cause and replay again.

The cassette is checked before a run is created. One that was changed after
export (`... was changed after export`) or is damaged is refused with exit
code 2.

An attempt fails with outcome `infra_error` and an error starting `replay:`
when:

- the cassette has no recording for it, or it is not replayable;
- it is in another iteration than the recorded one;
- the files before it differ from the recorded ones; nothing is written then;
- its prompt differs from the recorded one:

  ```
  replay: cassette stale: task T attempt n: prompt sha256 <recorded> in the cassette, <actual> in this run; first difference at line L
  ```

  `--allow-prompt-drift` serves the recording anyway and reports the
  difference. Use it after you changed a prompt, or after an upgrade of gogol
  that words its own parts of a prompt differently.

### Comparison and exit codes

At the end gogol compares the replayed run with the recording:

- each attempt: outcome, error class, verdict, result check, checks, write
  violations, files, run commit and rollback;
- each review: outcome, error class, verdict, the files it saw and the number of
  changed paths;
- the final status of the run.

It prints `Replay: N attempts and M reviews match the recording`, or
`Replay: K facts differ from the recording` with one line per difference. It
also names the accepted prompt differences and the recordings never used.

| Exit code | Meaning |
|---|---|
| `0` | everything compared matches, also when the recorded run failed and the replay fails the same way |
| `1` | a fact differs, or an attempt failed with `replay:` |
| `2` | refused before a run was created |

Your decisions during the recorded run are not replayed. The comparison stops at
the first one.

### When a check gives another result

Each check whose outcome or exit code differs is shown with its command, both
results, the end of both outputs, and where they are:

```
Replay: 7 facts differ from the recording (cassette 729abb176a66):
  build attempt 2: class none recorded, unmet replayed
  build attempt 2: checks built succeeded (exit 0) recorded, built failed (exit 1) replayed
    check built:
      recorded command: grep -qx ok replay-demo/build.txt
      replayed command: grep -x done replay-demo/build.txt || { echo "build.txt does not hold done"; exit 1; }
      recorded succeeded (exit 0), replayed failed (exit 1)
      recorded stdout: empty (checks/build.2/built/stdout.log)
      replayed stdout (last 1 of 1 line; <state>/runs/<run>/logs/build.2.check-built.stdout.log):
        | build.txt does not hold done
  ...
```

- One command is printed when both sides ran the same one. This run's paths are
  shown as placeholders.
- At most the last 20 lines and the last 4 KiB of each stream are printed, with
  control characters escaped (`\x1b`). The rest is in the named file.
- A stream that is not available says so (`the recording holds no stdout of this
  check`, `the replayed log is missing`). One that is empty on both sides is
  left out.
- Checks that ran in another order with the same results are still a difference:
  `the checks ran in another order; no check's result differs`.
- A check with the recorded outcome and exit code is never a difference,
  whatever it printed.

Checks run in the replay's worktree, on this machine. A check that depends on
where the repository lives, or on anything else in the environment, can give
another result; the two outputs show where to look.

### What you can do with a replayed run

A replayed run is labelled everywhere: `status` prints `Replayed from cassette
<id12> (recorded run <source>): ...`, `list` shows `succeeded (replayed)`, and
`logs` starts each agent attempt and review with `# replayed from cassette
<id12>: no agent process ran`.

- `gogol land` and `gogol resume` refuse it (exit 2): there is no agent work to
  land, and resuming would start real agents.
- `gogol verify` re-runs its checks as for any run and says that nothing shows
  an agent did the work. A replay of the recorded workflow needs
  `--workflow FILE`.
- `gogol worktree remove` removes its worktree and keeps its branch
  `gogol/<run-id>`, which was never landed; delete that with `git branch -D`.
  `--force` is needed when the worktree has uncommitted changes, which are then
  lost.

### Limits

- Runs without a worktree and runs with lanes cannot be exported.
- Your decisions, crashes and cancellations are not replayed.
- Times and durations are the replay's.

## Injecting failures into a replay

A real rate limit or stall cannot be ordered, and every attempt costs money.
`gogol cassette inject` makes a new cassette from an existing one, with one agent
failure at an attempt you choose. Its replay shows how gogol and your workflow
react, with no agent and no real wait.

```
$ gogol cassette inject /tmp/cassette /tmp/limited --at build:2 --insert --fault rate-limit --resets-in 40m
Injected rate-limit at build attempt 2 (insert); cassette 0c9a7132e5d9 written to /tmp/limited, from cassette 14f3ee3027b8
Recorded attempts 2 and later of build are now one number higher (1 moved)
Replay it with: gogol run --replay /tmp/limited

$ gogol run --replay /tmp/limited
...
build  succeeded  2 +1 waited  $0.01, $0.00, $0.01+$0.01  iteration 2/2, rolled back; ...
...
Replay: injected fault: rate-limit at build attempt 2 (insert, resets in 40m0s, into cassette 14f3ee3027b8)
Replay: expected prompt drift after the injected fault: task build attempt 3: ...
Replay: 5 attempts and 1 review match the recording (cassette 0c9a7132e5d9)
```

The source cassette is never changed. Inject again into the new one to add a
second fault. Faults go into agent attempts only, not into reviews, shell tasks
or checks. To break a check, change it in a workflow file and give that file to
`run --replay`.

### Insert or replace

- `--insert` puts the fault before recorded attempt N, which becomes N+1
  together with the task's later attempts. The task meets the failure and then
  does what it recorded. Use it for a failure gogol retries.
- `--replace` puts the fault in place of attempt N. Use it for a failure the
  task does not recover from, or to damage attempt N's own reply.

### Fault kinds

| `--fault` | The agent's reply and end | What gogol should do |
|---|---|---|
| `rate-limit --resets-in DUR` | a 429 reply that names a reset DUR after the attempt's end, exit 1 | class `rate_limited`; wait until 30 s after the reset, not counted against `max_attempts`; fail at once when the wait exceeds `max_rate_limit_wait` |
| `rate-limit-no-reset` | a 429 reply without a reset, exit 1 | class `rate_limited`, retried and counted |
| `overloaded` | a 529 reply, exit 1 | class `transient`, retried and counted |
| `stall` | no output after the first line; stopped after the task's `stall_timeout` (5m if none) | outcome `timeout`, class `stalled`, retried and counted |
| `cut [--exit N]` | attempt N's output without its result line, exit N (1) | class `unknown`, not retried |
| `bad-line` | attempt N's output with one line made unparsable | the attempt as recorded, with a note that one line was skipped |
| `no-verdict` | attempt N's reply without its verdict line | `needs_human` |

`bad-line` and `no-verdict` need `--replace`. In a task with
`rollback: task_start`, the attempt after a retried fault starts with a
rollback, as in any run.

### When inject refuses

Inject writes nothing and exits 2 when:

- the task's runner does not recognise the failure. For example, `codex` has no
  class for a 429, so only `stall`, `cut`, `bad-line` and `no-verdict` fit a
  `codex` task;
- `--insert` is used for a fault the task does not retry (use `--replace`), or
  `--replace` for one it retries (use `--insert`);
- a recorded attempt would no longer fit `max_attempts` or `max_agent_runs`;
- a `rate-limit` goes into a task that already waited for a reset in the
  recording;
- the attempt is not replayable, comes after one of your decisions, or belongs
  to a shell task;
- `--replace` would drop a measured overspend, and a task of the recorded run
  never started. The overspend may be why, and the cassette holds no attempt of
  that task;
- the cassette is too old to say whether gogol waited for a recorded rate
  limit: export the run again.

### What is compared after a fault

- The injected attempt: its outcome, class, verdict and, for a rate limit, its
  wait.
- The task's later attempts, under their new numbers. Their prompts now name the
  fault, so a different prompt is expected: it is printed as `expected prompt
  drift after the injected fault` and is not a difference.
- Tasks the fault does not touch, as strictly as without a fault.

If the fault ends its task (inject prints `The fault ends task T`), the task's
later attempts, the tasks after it and the final status are not compared.
Instead gogol compares the states the fault implies: the task is `failed` (or
`needs_human` after `no-verdict`), and a dependent task is `blocked`, `pending`
while it waits for you, or started when its `trigger_rule` is `all_done` or it is
`always_run`.

### Editing a cassette by hand

You can edit any file of a cassette, for example to remove a secret a check
printed. Then run `gogol cassette rehash DIR`: it recomputes the hashes in
place, marks the cassette as edited, and prints the old and new ids and the
changed files.

Rehash refuses a symbolic link, a file that does not belong in a cassette, a
file in `blobs/` whose name is not its content's SHA-256, a recording that does
not parse, and a cassette that would still not open.

It does not update the recorded facts. The replay says that the cassette was
edited by hand, and shows facts that no longer hold as differences.

### Limits

- A replay tests how gogol reacts to the injected 429 and 529 replies. Real
  replies may have another shape.
- gogol dying during a run is not simulated.
- An older gogol refuses a cassette with injected faults, hand edits or data of
  the live spend stop, if it does not know them yet.
