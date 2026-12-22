# Evidence: journal integrity and verification

gogol records what happened in a run in a journal. Three commands let you, or
someone else, check a run later:

| Command | Answers |
|---|---|
| [`gogol journal`](#journal-integrity-save-the-head) | Was the run's journal edited? |
| [`gogol verify`](#verifying-a-run) | Does the result still pass its checks, and do the records agree with git? |
| [`gogol report`](#reporting-a-run-for-a-reviewer) | What should a reviewer know about the run? |

The usual order: save the journal's head when the run ends, then verify against
it.

```sh
gogol run workflow.yaml --worktree           # ends with: Journal: 23 events, head 9f2c…e1
gogol journal <run-id> --expect-head <head>
gogol verify <run-id> --expect-head <head>
```

## Journal integrity: save the head

The journal is the ordered list of a run's events: state changes, verdicts,
recorded results, landings. Each event carries a SHA-256 hash that also covers
the event before it, so a later edit breaks the chain. The hash of the last
event is the **head**. `run` and `resume` end with it, and `land` reports it:

```
Journal: 23 events, head 9f2c…e1 (64 hex digits)
```

**Save that head outside the state directory**, somewhere the run's processes
cannot write: a note, a ticket, a commit message or pull request description.
`gogol push <run> --body FILE` writes it into the pull request's summary for
you, with the command that checks it (see
[Pushing a run](worktrees.md#pushing-a-run)).

An agent run without `--sandbox`, a shell task or any other process of your
user can write the state database. The check makes such edits visible:

```
gogol journal <run-id>                       # check the chain
gogol journal <run-id> --expect-head <head>  # and require a head you saved
```

| | Finds |
|---|---|
| without `--expect-head` | an edited, deleted, reordered or inserted event, and one copied from another run |
| with `--expect-head` | also a journal whose whole chain was recomputed after an edit, and one that lost its last events |

It prints `ok: N events, head <hash>` or the first broken link
(`broken at seq N (type, task T): …`). It writes nothing.

A head stays valid when the run goes on: after later `resume`s and `land`, the
check says `saved head is event 40 of 57; 17 events were appended after it`.

Exit codes: `0` ok, `1` broken or the saved head not found, `2` cannot check
(usage, no state, unknown run, no chained event).

`status` shows the stored head without checking it. The heads that `run`,
`resume` and `land` print are checked first; a broken chain is reported on
stderr instead of a head, and the exit code stays the run's.

What it cannot do:

- detect a rewrite of the whole chain when no head was saved;
- cover events after the head you saved: save the newest head;
- protect anything but the journal (task tables, logs, output copies);
- prove who wrote anything: nothing is signed;
- protect events recorded before gogol chained the journal. `status` shows such
  a run as `not chained`. When it is resumed, its old events are protected from
  then on, and the line says how many there are.

## Verifying a run

`gogol verify <run-id>` re-runs your checks on the run's result and compares the
run's records with git and the journal. Use it when a process of the run could
have forged something: a passed check, the stored workflow, the tests, or the
branch. It trusts neither the state directory nor the run's worktree or branch.

Run it in a checkout of the run's repository:

```
gogol verify <run-id> --expect-head <head>   # the head you saved after run
gogol verify <run-id> --task implement       # one task only
gogol verify <run-id> --workflow ci/wf.yaml  # take the checks from this file
gogol verify <run-id> --at <commit>          # a run without a worktree, or a squash
```

It never works in your checkout or in the run's worktree. It makes a temporary
checkout under `<state>/verify/<run-id>/`, and removes it afterwards; the logs
stay there.

### What it prints

Header lines, a table (`TASK ITEM RECORDED NOW RESULT`), notes, and a verdict:

```
verify: verified: 3 reproduced (run succeeded)
```

| Exit code | Meaning |
|---|---|
| `0` | verified |
| `1` | a mismatch: something was changed, a check that passed now fails, or the worktree was changed after the run |
| `2` | cannot verify: a check was flaky or could not run, there is no commit to check, the worktree is gone or changed meanwhile, or the command was refused |

A check that gives another result than recorded is run a second time. Its
result is one of:

| Result | Meaning | Exit code |
|---|---|---|
| `reproduced` | the same outcome and exit code | 0 |
| `recorded fail now passes`, `exit code differs` | different, but not a pass that became a failure | 0 |
| `diverged` | recorded as passed, now fails, twice | 1 |
| `not recorded` | the workflow has the check, but the run has no record of it | 1 |
| `flaky` | the two re-runs disagree | 2 |
| `could not run`, `could not run (setup)` | it timed out or did not start, its tree is in no commit, or the setup failed | 2 |

Only outcomes and exit codes are compared, not output.

If the journal check passed, verify adds one `run.verified` event to the
journal and prints the new head: save that one now. `status` then shows
`Verified: verified at 3f2a9c1d0b7e (3 reproduced), …`.

### What it trusts

- the gogol binary and git's objects;
- the workflow: by default the file the run read, as committed in the run's
  base commit. If it was not committed there, or the run read a different
  version, give `--workflow FILE`;
- the head you saved;
- the OS sandbox.

### What it checks

- **The journal**, against `--expect-head` when given.
- **The workflow the run executed**, against the trusted one: each task's
  checks (with `lane_only`), `protected_files`, `writes`, `env`, `done_if`
  probe, `isolation`, review and
  [assumption approval](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed),
  and `execution.setup`. A difference is a row `definition ...` with both
  values.
- **The records**: that the stored attempts, reviews, check results, inputs and
  rollbacks agree with the journal.
- **The commits**: every recorded commit exists, is in the branch's history,
  names its run, task and attempt, and has the recorded tree. The target holds
  the run's final tree.
- **The write boundary** of tasks with `protected_files` or `writes`, from git.
  A path that breaks it is a `violation` (exit 1), or `unattributed` (exit 2)
  when another task ran, or the run was resumed, in between.
- **The checks** of every succeeded task, re-run with the trusted command on
  the commit that holds the task's tree. A task you approved before its checks
  ran has none to re-run.
- **The merges** of [lanes](#lanes).

Some tasks need more:

- **A task adopted by its `done_if` probe**
  ([Recovery](recovery.md#probing-an-interrupted-task)): verify checks that the
  probe answered `done` with the trusted command. It does not run the probe
  again; the row reads `adopted by its done_if probe (attempt N); ...; probe
  not re-run`.
- **An attempt that ended before gogol stopped**
  ([Recovery](recovery.md#attempts-that-ended-before-gogol-stopped)): its row
  `attempt N judgement` says whether it is `completed`, `interrupted after its
  judgement`, `later decided by the operator`, or `pending completion`. The
  last cannot be verified until you resume the run.
- **A rollback of an interrupted attempt**
  ([Recovery](recovery.md#rolling-back-an-interrupted-attempt)): one that is
  not finished cannot be verified (`rollback pending`, exit code 2) until a
  resume ends it or `--fail` abandons it. If the branch was rewritten after the
  rollback, the row says `previous_commit_missing`.

### What is checked out

Verify checks the first of these that applies:

1. the commit given with `--at COMMIT`;
2. a snapshot of the run's worktree, when its final tree is not committed (see
   [below](#a-final-tree-that-is-not-committed));
3. the tip of the run's branch;
4. after `land` and `worktree remove`, the landed commit. For a squash or merge
   landing this is the run's own commit that was landed; once git has pruned
   it, give `--at`.

A run without a worktree made no commits: commit its results and give
`--at COMMIT` and `--workflow FILE`.

### A final tree that is not committed

A last task without `writes`, `protected_files` or review, such as a shell task,
leaves its change uncommitted in the run's worktree until `land` commits it.
You can verify such a run before you land it. Verify takes a snapshot of the
worktree and judges it like a commit:

```
Target:    snapshot 1a2b3c4d5e6f of the worktree (uncommitted, 2 paths) on branch gogol/<run> tip 3f2a9c1d0b7e
...
verify: verified at 1a2b3c4d5e6f, uncommitted: 3 reproduced (run succeeded)
```

`status` then adds `(uncommitted snapshot)`. The snapshot changes no branch,
tag, index or file of the worktree.

- It holds tracked files and untracked files that git does not ignore, in the
  run's working directory. A note lists uncommitted paths outside it, which
  nothing judges.
- The repository's clean filters run on the files, as they do for `land`.
- A worktree that was changed after the run exits 1, naming up to 10 changed
  paths.
- A worktree that changed while verify read it, that is gone
  (`worktree remove --force`) or that is no longer on its branch exits 2.

A fast-forward `land` does not call verify. `--squash` and `--merge` do, as
their gate.

### Setup

A temporary checkout has no ignored files. With
[`execution.setup`](worktrees.md#preparing-a-checkout) verify prepares it
first, using the trusted workflow's setup, with `GOGOL_SETUP_FOR=verify` (and
`GOGOL_LANE_TASK` for a lane task).

- It runs again for every checkout on which checks are re-run, and tasks never
  share one, so a slow setup makes a slow verify. `--task` narrows it.
- It is confined as the checks are (see [The sandbox](#the-sandbox)), with the
  whole temporary checkout writable. A package cache it writes must be in the
  checkout's ignored files, your user cache directory or
  `execution.sandbox_write`. The network is not confined.
- Each setup is a row `setup` with its time, and its logs are
  `logs/setup.<n>.*.log` beside the check logs.
- A setup that fails, times out or changes the checkout's tree is not a
  mismatch: its row is `failed`, the checks of that checkout are
  `could not run (setup)`, and the exit code is 2.

### Lanes

A [lane](worktrees.md#lanes-a-worktree-per-task) task is verified twice: where
it was done, and where it was merged.

- **In the lane**: its checks are re-run at the lane's commit, with
  `GOGOL_LANE_BASE` set to the lane's base. Its write boundary covers only the
  lane's own change.
- **On the merge**: verify makes the merge again and compares the trees, and
  re-runs the task's checks, `lane_only` ones included, on the merged commit,
  with `GOGOL_LANE_BASE` set to the commit it was merged into. A check that
  changes the merged tree is a mismatch.

The rows are `lane <field>`, `candidate <sha>` (the merged commit) and
`merge check <name>`.

### Assumption approval

For a task under
[assumption approval](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed),
your decision does not replace the evidence: its checks are re-run and its
review and commit are checked like any other. Verify also checks, for every
attempt of the task:

- that no reported assumption is missing, added or changed;
- that every stored decision and answer is the one the journal recorded;
- that the task succeeded only because nothing was assumed, or because you
  accepted exactly what was reported.

It cannot show that the agent reported every decision it took, or kept to the
ones you accepted; see [Limitations](limitations.md#assumption-approval).

### The sandbox

Where the machine has a sandbox, the re-run checks and the setup run in it.
They can write the temporary checkout, scratch space, your user cache directory
and the trusted workflow's `execution.sandbox_write`. A check that needs another
directory shows as `diverged`; its log shows why. Without a sandbox they run
unconfined, and the header says `Sandbox: none (...)`.

This sandbox confines writes only. The checks read whatever you can read, the
credential files a run's sandbox keeps from agents included (see
[Denied paths](sandbox.md#denied-paths)): they are your commands, and they
read those files in the run too.

**`--no-sandbox`** runs the re-run checks unconfined, with your privileges, as
the run ran them. Everything else is judged as without the flag. Use it for
checks that cannot work in the sandbox: tests that inspect or kill processes,
tools that write elsewhere, nested sandboxes. On macOS, for example, the
sandbox does not run setuid programs such as `/bin/ps`, so tests that need them
show as `diverged`. The header then says:

```
Target:    branch gogol/<run> tip 3f2a9c1d0b7e   Sandbox: none
Sandbox:   none (--no-sandbox): checks ran unconfined
```

`status` always shows it: `checks ran unconfined (--no-sandbox)`, or
`checks ran unconfined (no sandbox available)` on a machine without one.

Use it only for a run whose code you would run yourself, and save the journal
head first. Unconfined checks run code the run produced, which can write
anywhere you can, the state directory included. This verdict comes from records
read before the first check started, and a later rewrite of the journal is
found with the head you saved. Changes to other runs, to verify's own logs or
to files that later commands read are not found.

### What it cannot do

- Detect a forger who also controls the workflow you pass, a weakened workflow
  committed before the run, or the gogol binary.
- Catch a check that forges its own result, such as a test the work edited to
  pass: re-running it reproduces the pass. Only `protected_files` covering what
  the checks run catches it.
- Tell checks that depend on time, network or environment from tampering: they
  show as `diverged` or `flaky`.
- Re-run reviewers, agents or shell tasks. A gate written as a shell task, like
  `red` in `examples/tdd.yaml`, is not re-run.
- Confirm an adoption: it checks that the probe's answer was recorded, not that
  the effect exists. A succeeded run whose only decisions are adoptions has no
  tree to compare and cannot be verified (`the run recorded no final anchor: its
  only decisions are adoptions ...`).
- Reproduce everything git does not store: permission bits such as `0600`, or
  content changed by clean/smudge filters. These can show as a tree mismatch, or
  as cannot verify for an uncommitted tree.
- Detect a forger who rewrote both an uncommitted worktree and the record of its
  hash, journal included, when you saved no head.
- Contain the checks under `--no-sandbox`.

## Reporting a run for a reviewer

`gogol report <run-id>` prints a Markdown summary of a run to stdout, to
attach to a pull request or a review:

```sh
gogol report <run-id> > report.md
gh pr create --head gogol/<run-id> --body-file report.md   # for example
```

**Read it before you publish it.** It holds costs and the reasons you gave. It
holds no text an agent wrote (no prompt, reply, verdict or review reason, log
line or check output) and no absolute path.

It has, in this order:

- the run, its workflow and the SHA-256 of the stored workflow, status, start
  and end;
- the **base commit**, from which its worktree was made, and the **final
  commit**, which holds the run's result. When the result was never committed,
  the report says so, gives its tree hash and names the last run commit. A
  landing is shown with the branch, commit and mode;
- a table of tasks: executor, state, attempts as `status` shows them, the last
  finished attempt with its passed checks and the agent's and reviewer's
  verdicts, and the cost;
- every recorded check of those attempts with its exit status, and the latest
  verification (`gogol verify` or the gate of a `--squash` or `--merge`
  landing), or that the run was not verified;
- the **operator's decisions**, in order, each with the `--reason` given:
  `--approve` (with the verdict it overrode), `--reject`, `--retry`, `--fail`,
  decisions on assumptions, raised run limits, and landings with
  `--accept-changes` or `--accept-unverified`;
- total cost, tokens and the run budget;
- the journal's event count and **head**, checked, with the `gogol journal
  <run-id> --expect-head <head>` line that checks it later. Publishing the
  report is a way to save the head outside the state directory.

It is made from the stored records only: it runs no check and no git command.
The status is the stored one; `status` says whether a gogol process still owns
a `running` run. Times are in UTC, and the same records give the same report. A
reason is shown on one line as plain text, cut at 500 characters.

A broken journal chain is stated at the top, and no head is given.

Exit codes: `0` printed, `1` printed but the journal is broken or stdout could
not be written, `2` nothing printed (usage, a format other than `markdown`, no
state, unknown run, unreadable records).
