# Pruning a run

`gogol prune` frees disk space by deleting the largest part of a finished run:
its *guard copies*. These are the copies of your files that gogol takes before
an attempt starts. Only a run that can still continue needs them, and gogol
never deletes them on its own.

**A pruned run cannot be resumed.** Export the runs worth keeping as
[cassettes](replay.md) before you prune them.

```
$ gogol prune
RUN                     STATUS       ACTION       SIZE     DETAIL
20260105-101500-a1b2c3  succeeded    would prune  13.1 MB  -
20260105-093000-c3d4e5  needs_human  skip         -        needs_human: waits for a decision (gogol resume); a later review or rollback needs its copies
20260104-170000-d4e5f6  failed       skip         -        failed: can still be retried with gogol resume --retry; give --include-failed (with a run id or --older-than) to prune it, after which it cannot be resumed
20260104-150000-e5f6a7  succeeded    would prune  4.1 MB   -
Would free 17.2 MB in 2 runs; nothing was deleted (run again with --apply to delete)
$ gogol prune --apply
...
Freed 17.2 MB in 2 runs
each pruned run's journal gained one run.pruned event (gogol status <run> shows its head)
```

Without `--apply` the command is a dry run: it writes nothing in the state
directory, no file and no event.

## Which runs are pruned

| Status | Pruned |
|---|---|
| `succeeded` | yes |
| `failed` | only with `--include-failed`, which also needs a run id or `--older-than`; the run can then no longer be retried |
| `needs_human`, `interrupted`, `cancelled`, `running` | never: they can still continue and need the copies |

`--include-failed` asks for a run id or an age so that you do not prune a run
that failed a moment ago and that you may still `--retry`.

A run that another gogol process is using (a run, resume, verify or export) is
skipped. Whether a run was replayed, landed or still has its worktree does not
matter.

To choose runs:

- `gogol prune <run-id>` examines one run. If that run may not be pruned or is
  in use, the command fails with exit code 2.
- `gogol prune --older-than DUR` takes only runs that finished at least DUR
  ago: a Go duration such as `36h`, or whole days such as `14d`. It also says
  how many runs finished more recently.
- A run id and `--older-than` together are a usage error.

## What is removed and what stays

A run directory, `<state>/runs/<run>/`, keeps everything the run's evidence
rests on. Pruning removes only the `files/` directories under `guard/`:

| Path | Holds | After a prune |
|---|---|---|
| `guard/<task>.<n>/files/` | a copy of **every file of the tree** for a task with a review or a rollback, and for an attempt that gogol can [roll back when it is interrupted](recovery.md#rolling-back-an-interrupted-attempt); otherwise a copy of the task's `protected_files` | removed |
| `guard/<task>.<n>/snapshot.json`, `end.json` | the list of files an attempt started from and left | stays |
| `logs/` | the logs of every attempt, check and review | stays |
| `artifacts/` | prompts and notes | stays |
| `outputs/` | captured task outputs | stays |
| `anchors/` | evidence anchors | stays |
| `review/<task>.<n>/` | the diff, file lists, the files the reviewer saw, the prompt and the reply | stays |
| `rollback/<task>.<n>/` | the rollback evidence | stays |

The guard copies are most of the space: about 5.6 MB per attempt for gogol's
own repository, 80-90 % of a run directory.

The database, the journal, the run's worktree and its branch stay too; `gogol
worktree remove` removes worktrees.

Two details about symbolic links:

- Nothing is removed through a link. A `guard/<task>.<n>` entry or a `files`
  directory that is a link is left alone and named in DETAIL.
- The links `a` and `b` in `review/<task>.<n>/` and `rollback/<task>.<n>/` are
  removed when they point to removed guard copies of the same run. DETAIL says
  how many. A link that points anywhere else stays.

## Reading the output

With `--apply` the ACTION column reads:

| ACTION | Meaning |
|---|---|
| `pruned` | the copies were removed |
| `finished` | an earlier, interrupted prune was completed |
| `skip` | the run may not be pruned; DETAIL says why |
| `none` | there was nothing to remove |

A dry run shows `would prune`, `skip` or `none`.

Sizes are the sizes of the removed files in powers of 1000 (`17.4 MB` is
17,412,096 bytes). `du -h` counts disk blocks in powers of 1024 and shows a
somewhat larger number for many small files.

| Exit code | Meaning |
|---|---|
| 0 | the report or the removal finished, also when runs were skipped |
| 1 | a removal failed |
| 2 | a usage error, an unknown run, or a named run that may not be pruned or is in use |

## The record of a prune

Before anything is removed, one `run.pruned` event is added to the run's
journal. It lists the removed directories, their file count and size, the
run's status and whether `--include-failed` was given. A prune of a named run
prints the new `Journal:` line. If you saved the journal's head earlier,
`gogol journal <run> --expect-head <saved>` then reports one event appended
after it.

`gogol status` shows
`Pruned:   guard copies removed <time>, <size> freed (<n> directories)`.

## Pruning again after an interruption

Pruning a run twice is safe. The second time frees nothing and says `already
pruned <time>; nothing left`.

If a prune was interrupted, `gogol status` adds `; incomplete: k of n
directories remain (run gogol prune <run> --apply again)`. Running it again
finishes the work without a second event. A directory that cannot be removed
is named and the exit code is 1; the others are still removed.

## Using a pruned run

- `gogol resume` refuses it with exit code 2 and changes nothing, whatever the
  decision: a retry, review or rollback would need the copies.
- `status`, `list`, `logs`, `journal`, `verify`, `land` and `worktree remove`
  work as before.
- `gogol cassette export` uses what remains: the review copies, the rollback
  evidence and the run's commits. When that is enough for every attempt, the
  cassette is the same as before the prune. An attempt that needed a removed
  copy is listed as incomplete with `the run's guard copies were pruned <time>
  (gogol prune)`, and the export is refused without `--allow-incomplete`.
