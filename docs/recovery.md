# Recovery

If gogol dies during a run (a crash, `kill -9`, power loss), run

```bash
gogol resume <run>
```

What it does with a task depends on where the task was:

| The task | What `resume` does |
|---|---|
| Finished | Keeps the result. A task that succeeded is not run again |
| Had not started, or was cancelled with the run | Runs it when its turn comes |
| Was about to start, but its command had not started | Runs it again. That attempt does not count toward `max_attempts` |
| Had ended, with its checks and review, but its new state was not recorded yet | Completes the attempt without running it again, see [below](#attempts-that-ended-before-gogol-stopped) |
| Was running, or its checks or review were | Marks it `interrupted` and waits for your decision, because the command may already have had side effects |

There are three ways to settle interrupted tasks without deciding each time:

- `retry_safe: true` in the workflow says that running the task again does no
  harm: `resume` runs it again while it has attempts left.
- For an agent task that gogol can undo, `resume` first [rolls the attempt
  back](#rolling-back-an-interrupted-attempt) and then retries it.
- `done_if` gives `resume` a command to [find out whether the task's effect
  already happened](#probing-an-interrupted-task).

Otherwise decide per task: `gogol resume <run> --retry <task>` runs it again,
`gogol resume <run> --fail <task>` gives up.

Only one gogol process can work on a run at a time.

## Processes that are still running

A task's command can outlive gogol. `resume` then refuses to start a second
copy: it names the task and the process group, and changes nothing. Stop the
process yourself, or pass `--kill-orphans` to let gogol stop it. gogol only
kills processes it can verify as the task's; it never kills one it cannot
identify.

With `--fail`, such processes do not block the resume. They are left alone,
unless you also give `--kill-orphans` and gogol can verify them. gogol
remembers them: before the task runs again later, it checks them, and refuses
while they live.

An interrupted [setup](worktrees.md#preparing-a-checkout) has no result to
keep. `resume` stops what it left running and runs it again from the start, if
the checkout is still as it was made. It refuses, with exit code 2, if the
checkout changed or if it cannot verify a process, which it names. A setup
that succeeded is not repeated.

## Continuing a failed run

Once you have fixed the cause, `gogol resume <run> --retry <task>` runs a
failed task again, and the tasks it blocked wait for it again. This is also
how a task that failed its checks (class `unmet`) gets another attempt.

- **The workflow is the stored one.** A resumed run uses its workflow, prompts
  and runners as they were when it started. To change them, edit the file and
  start a new run.
- **`--retry` grants exactly one attempt**, whatever `max_attempts` and
  `max_iterations` say, also if that resume is itself cut short. If the
  attempt fails, the task fails again.
- **An agent is told what happened.** A new session gets the earlier-attempts
  block after its prompt (see [Loops](agent-tasks.md#loops-redo-until-the-checks-pass));
  a task with `followup_prompt` continues its session with the feedback. A
  shell command, or an agent that can read them, finds the check output and
  the failure notes in `$GOGOL_ARTIFACT_DIR/checks/` and `failure/`.

**Cleanup tasks** (`trigger_rule: all_done` or `always_run`):

- One that has not run yet waits until the tasks the resume runs again have
  settled.
- One that already ran is **not** run again, so the retried work runs *after*
  its cleanup. Re-create what it needs, or start a new run. `status` shows
  that the cleanup already ran. This also applies to a cancelled run whose
  cleanup ran.

**Loop tasks** (`max_iterations`) keep their place. An interrupted attempt
keeps its iteration; a `retry_safe` task continues there, and its loop goes on
by itself. After a loop ran out of iterations, the attempt that `--retry`
grants is the next iteration (`iteration 4/3` in `status`).

## Deciding on the state you saw

Someone else may change a run between the moment you look at it and the moment
you decide. `--expect-head` protects you from that:

```bash
gogol resume <run> --approve <task> --expect-head HASH
```

`HASH` is the journal head that `gogol status` showed when you decided
(`journal.head` in `status --json`), all 64 digits; anything else is a usage
error. If the run changed since (someone decided the task from another
terminal, a new attempt ran), `resume` exits 2, says which head the run has
now, and changes nothing. Look at the run again and decide on what it shows.

`--ack-file FILE` is for a program that starts `resume` and must know what
became of the decisions without reading its output. `resume` writes its answer
to `FILE`, once, atomically and readable by you only. Give a new file to each
`resume`: an existing one is refused with exit 2 before anything is done, and
left as it is.

| Answer | When |
|---|---|
| `{"decision":"accepted","journal_seq":N,"journal_head":H}` | Every decision was applied, and the run goes on. `N` and `H` name the event of the last decision. It does not change if the run then fails again. Without a decision, it is written once interrupted tasks were settled, with the head then |
| `{"decision":"refused","reason":R,"message":M,...}` | `resume` ended before any decision was applied, with the run's journal head then |
| No file | `resume` ended after some decisions were applied but not all (a crash, a storage failure). Read the run's status to see which |

`R` is one of:

| Reason | Meaning |
|---|---|
| `run_owned` | Another process orchestrates the run |
| `stale_state` | `--expect-head` did not match |
| `bad_decision` | A decision that does not fit the run, or a usage error |
| `pruned`, `not_found`, `error` | The run was [pruned](pruning.md), does not exist, or something else failed |

After a refusal the journal may still have new events: a resume settles
interrupted tasks and runs `done_if` probes before it applies decisions.

## Attempts that ended before gogol stopped

When an attempt has ended, with its checks and review, gogol first stores its
result and evidence (verdict, checks, review, tree hash) as the attempt's
*judgement*. Only then does it move the run's branch and record the task's new
state. If gogol dies in between, `gogol resume <run>` completes the attempt
from the judgement: no check runs again and the agent is not asked again.
Processes the attempt left running are stopped without `--kill-orphans` when
gogol can verify them.

Run that resume without decisions first. Until then these are refused:

- every decision about such a task (`--retry`, `--fail`, `--approve`, ...);
- `--approve`, `--accept-changes` and assumption decisions about any task of
  the run.

Two things can still need you.

**The branch moved after the judgement.** Someone committed on the run's
branch, or checked out another branch in its worktree. The task becomes
`interrupted` with class `branch_moved`; its evidence is kept and no commit is
recorded. `status` and the resume name the branch, its head and the commit
gogol expected. The same can happen in a running run. If the commit gogol
prepared is gone (for example after `git gc`), the class is `commit_missing`.

Neither is retried automatically, even with `retry_safe`. `--retry <task>`
runs the task again on the branch as it is now; `--fail <task>` gives up. A
git failure that leaves the branch where it was (a lock, a full disk) is not
`branch_moved`: the run stops, and `gogol resume` goes on from there.

**The run's tree changed after the judgement.** For a task that runs alone
(guarded, reviewed or with `rollback: task_start`), the resume compares the
run's tree with the one that was judged. If they differ, the task still
succeeds, but the run is halted: `Halted: run tree changed after task ... was
judged`, with up to ten changed paths. Tasks that had not started are
cancelled, and the run ends `failed`, even when every task succeeded, so it
cannot be landed. Then either

- restore the tree and run `gogol resume <run>`, which clears the halt and
  continues; or
- go on from the tree as it is with `gogol resume <run> --retry <task>`, for a
  cancelled task that depends on the halted one.

A resume without decisions is refused (exit code 2, naming the paths) while
the tree still differs. For a task that waits for a person (`needs_human`) a
difference is only reported.

If gogol cannot store the judgement itself, nothing is committed: the attempt
fails as an infrastructure error whose event says `judgement: not_recorded`.

## Rolling back an interrupted attempt

An agent that is cut off leaves half an edit behind, or files created and
removed. For a task whose tree gogol controls, a plain `gogol resume <run>`
puts the tree back to where the attempt started and then retries the task, so
the next attempt never starts on top of what the cut-off one left.

This happens when all of these hold:

- it is an agent task in a run with its own worktree (`--worktree` or
  `execution.worktree: true`);
- its agent is confined: by the run's sandbox (`--sandbox`), or by a runner
  that confines itself (`own_sandbox`, such as the built-in `codex`). gogol
  trusts such a runner's sandbox and does not check it; `run`, `status` and
  the attempt's notes say so;
- it runs alone: it is guarded (`protected_files` or `writes`), reviewed, has
  `rollback: task_start`, or is a lane (`isolation: worktree`);
- it is `retry_safe`;
- the repository keeps its refs as files (git's default, not `reftable`).

`run` and `status` print for each `retry_safe` agent task whether an
interrupted attempt is rolled back and, if not, the first condition missing:
`Rollback: implement: an interrupted attempt is not rolled back: the run has
no worktree`. `validate` warns about a `retry_safe` agent task that does not
run alone. This is decided when an attempt starts: a runner file or a
repository you change afterwards does not change it for that attempt.

### What is saved and restored

**Before each such attempt** gogol notes the branch and its head and takes a
full copy of the tree. It also resets the index to that head: staged changes
are unstaged, their files are kept.

**On resume** gogol stops the attempt's processes, without `--kill-orphans`
(one it cannot identify still refuses the resume). Then it

1. saves what the attempt changed: a patch and a list of changes, in
   `rollback/<task>.<n>.interrupted/` under the run's state, and in the task's
   notes as `rollback/attempt-<n>.interrupted.patch` and `.json`;
2. checks that the branch is where it was and that nothing changed since;
3. restores the changed paths and the index;
4. checks that the tree is the one the attempt started from.

The task then runs again in a new session, or fails when no attempt is left.
The agent is told `interrupted; rolled back to its start, N paths restored, M
removed`. The undone attempt counts toward `max_attempts`, its iteration,
`max_agent_runs` and the spend (with its cap, when it reported no cost). A
resume killed during a rollback can be resumed again.

### When gogol cannot roll back

The task stays `interrupted`, nothing is changed, and `status` says why on a
`Rollback:` line:

| Reason | What to do |
|---|---|
| **The branch moved** (class `branch_moved`): the agent or someone else committed on it, or another branch was checked out | Put it back where the attempt started, for example `git -C <worktree> reset --soft <head>` or `git -C <worktree> switch <branch>`, and run `gogol resume <run>`. `status` names the branch, its head and the head it should have |
| **A git lock file is held** that gogol did not write: a git command is running in the worktree, or was killed | Remove the file once no git command runs, and resume |
| **The saved copy is missing** (class `checkpoint_missing`) | Only `--fail` is left |

While a rollback is pending, no other task of the run starts and no lane is
merged, since their changes would be undone with the attempt's. (A lane task's
pending rollback holds only its lane.)

**To give up,** run `gogol resume <run> --fail <task>`. The rollback is
abandoned, the tree, index and branch are left as found, and the task fails. A
later `--retry <task>` runs it on the tree as it is then, and tells the agent
that the tree was not rolled back, or may be partially restored.

**Which decisions are accepted when:**

- Before the first resume after the crash, `--retry` and `--fail` of such a
  task are refused. Run a plain resume first, and decide with its outcome in
  front of you.
- While the rollback is pending, `--retry` is refused (exit code 2): it would
  start an agent on the tree the interrupted attempt left.

**If a rollback fails,** the task ends `failed` with class `rollback_failed`.
If a check failed before the restore, nothing was changed. If the restore
itself failed, the tree may be partially restored: `gogol logs` lists the
errors and the paths not restored.

### Git commands during a rollback

While gogol copies or restores the tree, it holds git's own lock files:
`index.lock` and `HEAD.lock` in the worktree's git directory, and
`refs/heads/<branch>.lock` in the repository's. Git commands that write the
index, `HEAD` or the branch (checkout, switch, reset, commit, add, stash,
update-ref, ...) fail meanwhile. If gogol dies holding them, the next `gogol
resume` of the run removes them. It never removes a lock file that gogol did
not write.

The locks do not stop every writer: not a program that writes files without
git, nor git commands that leave the index alone (`git clean`, `git apply`
without `--index`). Do not change the worktree during a rollback. A change
that gogol's checks notice fails the rollback; one made between a file's last
check and its replacement, or after the final check, is not seen.

## Probing an interrupted task

A task whose effect must not happen twice can say how to find out whether
it already happened:

```yaml
  - id: publish
    executor: shell
    command: ./release.sh v1.2.3 && touch "$GOGOL_ARTIFACT_DIR/published"
    done_if:
      command: test -f "$GOGOL_ARTIFACT_DIR/published"
      timeout: 1m
```

`gogol run` never runs `done_if`. `gogol resume` runs it for a task that
was interrupted, once per resume, after it has made sure that the task's
processes are gone and before any task of the run starts. Probes run one
after another, in the order of the workflow; Ctrl-C stops the one that runs
and starts no other.

| Exit status of the probe | Result | What resume does with the task |
|---|---|---|
| `0` | done | Adopts it: the task is `succeeded` without running again, and its dependents run |
| `1` | not done | As for any interrupted task: it waits for `--retry` or `--fail`, or runs again if it is `retry_safe` and has attempts left |
| anything else, killed by a signal, timed out, cancelled, could not start | no answer | It stays `interrupted` and waits for you, also when it is `retry_safe` |

Only status `1` means "I looked and it is not there". `test -f` does that: it
exits 1 when the file is not there, and with another status when it could not
look. Many tools use other statuses, or `1` for every error; reduce them in
the command:

<!-- not validated: part of a task -->
```yaml
    done_if:
      command: |
        out=$(curl -s -o /dev/null -w '%{http_code}' https://example.com/releases/v1.2.3) || exit 2
        case "$out" in
          200) exit 0 ;;   # there
          404) exit 1 ;;   # not there
          *)   exit 2 ;;   # could not tell
        esac
```

`resume` prints a line for each probe when it ends. `status` shows the
answer next to the task (`done_if: not done`, `done_if: no answer (exit
127)`, `adopted: done_if passed (attempt 1)`), and `logs` prints the
probe's output after the attempt it asked about.

The probe is not run:

- when you decide yourself, with `--retry <task>` or `--fail <task>`;
- when the attempt never started: the task simply runs again;
- when processes of its attempt may still be running. `status` then shows
  `done_if: no answer (not probed: processes of the attempt may still be
  running)`. Stop them or pass `--kill-orphans`.

A probe's `not done` permits a retry only in the resume that asked. If that
resume is cancelled or dies before the retry's command started, or the command
could not be started at all, that attempt does not count toward
`max_attempts`, and the next resume asks the probe again. The task may be left
cancelled until then, with the reason `probe_grant_unused` in the journal.

### Writing a probe

- **Ask the system that holds the effect,** as the second example does. A
  marker file, as in the first, says "done" only if the command got as far as
  writing it.
- **Ask whether the effect exists,** whichever attempt produced it: do not put
  `GOGOL_ATTEMPT` into a marker's name. A marker file belongs in
  `GOGOL_ARTIFACT_DIR`, which is the same for every attempt of the task.
- **If the service deduplicates by key,** give the task's command
  `GOGOL_IDEMPOTENCY_KEY` (see [Idempotency
  key](workflows.md#idempotency-key)). The probe sees the same key and can ask
  for the effect by it, and the service recognises a retry as a repeat.
- **Change nothing.** The probe runs again on every resume until the task is
  settled.
- **If the effect becomes visible only after a while,** let the probe wait for
  it or end by its timeout. An effect that appears after the probe answered
  `not done` is repeated by a retry.

### What `done_if` does not give

- **Exactly-once.** The answer is your command's; gogol does not check that it
  observes the task's effect. A probe that says `done` too easily adopts work
  that was not done.
- **Evidence about the files.** The adopted task has no `verified at` tree,
  and the run's final tree stays that of its last success or approval. If the
  interrupted command changed the working tree, `gogol land` refuses with the
  changed paths, as for any change after the run, and lands them only with
  `--accept-changes --reason TEXT`. A run in which every task was adopted has
  no final tree to verify.
- **Supervision of the probe.** If gogol is killed while a probe runs, the
  probe may keep running, and nothing detects it.

## Deciding assumptions

A task under [assumption approval](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed)
that earned its success but reported assumptions waits for you
(`needs_human`). `status` lists them:

```
Waiting for a person:
  implement-api: waits for a decision on 2 assumptions
    a2.1 worker: Store timestamps in UTC
    a2.2 worker: Return 200 with an empty list when nothing matches
```

`gogol logs <run> implement-api` prints each with its reason and impact.
Decide all of them in one file per task:

```yaml
task: implement-api
attempt: 2
decisions:
  - id: a2.1
    decision: accept
  - id: a2.2
    decision: reject
    answer: Return 404 when the record does not exist
```

```
gogol resume <run> --assumption-decisions decisions.yaml [--reason TEXT]
```

| Key | Meaning |
|---|---|
| `task` | The task that waits |
| `attempt` | The attempt it waits with |
| `decisions` | Every assumption it waits for, each once |
| `decisions[].id` | The assumption, as `status` shows it |
| `decisions[].decision` | `accept` or `reject` |
| `decisions[].answer` | With `reject` only, and required there: what the agent is to do instead. At most 2000 bytes, no NUL characters |

Unknown keys are refused. You can give the option several times, one file per
task, and together with `--retry`, `--reject`, `--approve` or `--fail` of
other tasks. The files of one command are applied together or not at all; the
other flags follow.

**If you accept all,** the task succeeds by the attempt that waited, and
nothing runs again. In a run that makes commits its tree is committed now,
with `Gogol-Decision: accept-assumptions`. Its dependents start and receive
its outputs.

**If you reject any,** the task gets exactly one more attempt on the tree as
it is, whatever `max_attempts` and `max_iterations` say, but within the run
budget. That attempt is sent all decisions recorded for the task so far,
after its prompt:

```
--- gogol: operator decisions for this task ---
The operator of this run decided the assumptions earlier attempts of this task reported.
accepted a2.1: Store timestamps in UTC
rejected a2.2: Return 200 with an empty list when nothing matches
  answer: Return 404 when the record does not exist
--- end of operator decisions ---
```

- The block gives no instruction. Say in the prompt (and in
  `followup_prompt`) that accepted decisions are settled and the answers are
  to be followed.
- A continued session gets the block after its feedback, and a reviewer is
  shown the decisions too.
- The attempt is judged like any other. What it reports is a new list with new
  identifiers (`a3.1`, ...) that waits for a decision again.

**When decisions are refused** (exit code 2, no decision applied):

- the file cannot be read, has an unknown key, or names another attempt, an
  assumption that does not wait, or not all that do;
- the task does not wait for its assumptions, or is also named by another flag
  or a second file;
- the decisions recorded for the task would take more than 32 KiB in a later
  prompt;
- the tree is not the one the evidence was given on. The message prints both
  tree hashes and up to 10 changed paths. Put the tree back, or run the task
  again with `--retry`; no flag accepts a changed tree here, since your
  decisions would refer to work nobody judged;
- a process of an interrupted attempt may still run. Stop it
  (`--kill-orphans`) and give the decisions again.

**No approval.** `--approve` and `--accept-changes` are refused for a task
under assumption approval, whatever it waits for. Run it again with `--retry`
or fail it with `--reject`. Both end a wait for assumptions without deciding
them: `status` and `logs` show those as not decided, and later attempts are
told only what was decided.
