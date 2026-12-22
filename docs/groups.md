# Groups: one change across several repositories

A run works in one repository. A *group* coordinates several runs, one per
repository: it starts them in dependency order, shows a later run what the
earlier ones made, gives one verdict, and lands them only after every one of
them was checked.

Each *member* of a group is an ordinary `gogol run --worktree` in its own
repository, with its own state directory, journal, recovery and landing.
Everything in the other pages holds for it.

```yaml
# group.yaml
version: v1
name: add-x
members:
  - id: api
    dir: ../api                    # relative to this file
    workflow: gogol/add-x.yaml     # relative to dir
  - id: web
    dir: ../web
    workflow: gogol/add-x.yaml
    depends_on: [api]
```

```bash
gogol group validate group.yaml
gogol group run group.yaml             # prints the group id
gogol group status <group-id>
gogol group resume <group-id>          # after a stop
gogol group land <group-id> --squash
```

[examples/group](../examples/group) is a group of two members with shell
tasks that you can copy and try without an agent.

## The group file

| Key | Meaning |
|---|---|
| `version` | `v1` |
| `name` | A name for people; shown by `status` and `list` |
| `members` | At least one member |
| `members[].id` | `[a-z][a-z0-9-]*`, unique in the file |
| `members[].dir` | The member's directory, relative to the group file; it must be inside a git work tree |
| `members[].workflow` | The member's workflow file, relative to `dir` |
| `members[].depends_on` | Ids of the members this one runs after; optional |

Members run one at a time, in dependency order. Members that do not depend on
each other run in the order of the file.

These are errors, all reported at once: an unknown key, a key given twice, a
value that is not a string (quote one that YAML reads as a number, a boolean
or null), a second YAML document, a repeated id, an unknown or repeated id in
`depends_on`, a member that depends on itself, and a cycle.

`gogol group validate` checks the file and every member's workflow with the
rules of `gogol validate`, and prints the order. It starts nothing.

## Commands

| Command | Purpose |
|---|---|
| `gogol group validate <group.yaml>` | Check the file and the members' workflows; print the order |
| `gogol group run <group.yaml> [-v]` | Start a group: one worktree run per member, in order, until one is not done |
| `gogol group status <group-id>` | Every member's present status, its launches, what it was run against, the landing; changes nothing |
| `gogol group list` | The groups started in this directory (`no groups` if none) |
| `gogol group resume <group-id> [--new-run] [-v] [-- RESUME-ARGS...]` | Go on after a stop: start, resume or replace the first member that is not done, then the later ones |
| `gogol group land <group-id> [--squash\|--merge] [--no-sandbox] [--expect-head HASH]` | Check every member, then land them in order |
| `gogol group journal <group-id> [--expect-head HASH]` | Recompute the group's journal chain and check each member's journal against it; records nothing |

**Run them in one directory.** A group lives in the state directory of the
directory `group run` was started in (see [State
directory](commands.md#state-directory)), so run its other commands from
there. A member's state is in the default state directory of the member's own
directory. `GOGOL_STATE_DIR` applies to the group only, never to a member.

**One command at a time** changes a group. A second one is refused with exit
code 2.

**Exit codes**

| Command | 0 | 1 | 2 |
|---|---|---|---|
| `group run`, `group resume` | Every member is done | The group stopped at a member | Refused: a usage error, or the next member may not start. Members before it may have run already |
| `group land` | The group is `landed` | A landing stopped, or the group is `landed_outside_intent` | Refused, and no new landing was started. A group with a landed member stays `partially_landed` |
| `group status`, `group list` | Shown | | Unknown group |
| `group journal` | As [`gogol journal`](verification.md#journal-integrity-save-the-head) | | |

## Starting a group

`group run` refuses, with exit code 2 and nothing created, unless:

- every member's directory is inside a git work tree, and every member is a
  different repository;
- every workflow is valid;
- every member passes the [start checks of a worktree
  run](worktrees.md#start), such as no uncommitted changes of tracked files.

It warns when a member's workflow file is not committed at `HEAD`: a squash or
merge landing reads the trusted workflow from the run's base commit.

The group file is frozen at the start. Editing it afterwards changes nothing
for a group that exists.

The group then *launches* a run for each member in order, by running `gogol run
--worktree` in the member's directory. It stops at the first member that is
not *done* (see [below](#dependencies-are-recorded-and-checked)); later
members stay `not started`. An interrupted group never starts a member twice.

The group's status is one of:

| Status | Meaning |
|---|---|
| `running` | A command of the group is at work, or was killed before it recorded an end |
| `succeeded` | Every member is done |
| `failed`, `cancelled`, `interrupted`, `needs_human` | The status of the run it stopped at |
| `launch_failed` | A member failed before it had a run |
| `stopped` | The command ended before it started a member: it was refused or interrupted there |
| `dependency_changed`, `continued_outside`, `journal_mismatch` | The mark of the result it stopped at (see [Reconciliation](#reconciliation)) |

The output ends with the command that goes on.

Ctrl-C is passed on to the member being run, once: its run is cancelled as
`gogol run` cancels it, and the group records the run's status. A second
Ctrl-C quits the member at once.

### A launch that made no run

A member can fail before a run exists: its repository changed after the start
checks, the worktree could not be made, the workflow no longer validates, or a
snapshot of a dependency could not be made or did not verify. The launch is
then recorded as `launch failed` with the reason, and the group's status is
`launch_failed` (exit code 1).

If the launch left a branch `gogol/<id>`, a worktree or an incomplete snapshot
behind, `group status` names it with the commands that remove it; the group
removes nothing. `group resume` starts another launch with another id.

## What a member sees

A member's run, and every command the group later runs for that member, has
these variables in its environment:

| Variable | Value |
|---|---|
| `GOGOL_GROUP_ID` | The group id |
| `GOGOL_GROUP_MEMBER` | The member's id |
| `GOGOL_GROUP_DIR_<ID>` | For each member it depends on, directly or through others: the absolute path of a read-only copy of that member's result (see [Dependency snapshots](#dependency-snapshots)). `<ID>` is the member id in upper case with `-` replaced by `_` (`api-v2` → `GOGOL_GROUP_DIR_API_V2`) |

Tasks and checks receive them also when the task has an `env` allowlist. No
other member's directory is given, and variables of this kind inherited from
outside are removed.

A shell task or a check uses the variable directly:

<!-- not validated: part of a task -->
```yaml
checks:
  - name: client-matches-api
    command: ./scripts/check-client.sh "$GOGOL_GROUP_DIR_API/openapi.yaml"
```

A prompt has no templating, so it cannot name the path. To bring it into an
agent's prompt, let a shell task report it as its result and pass that to
the agent task as an input (see [Passing results between tasks](outputs.md)):

```yaml
tasks:
  - id: where
    executor: shell
    command: 'printf ''{"result": {"api_dir": "%s"}}\n'' "$GOGOL_GROUP_DIR_API"'
    outputs: {result: {schema: {type: object, required: [api_dir]}}}
  - id: client
    executor: agent
    runner: claude
    prompt: prompts/client.md
    allowed_tools: [Read, Edit]
    depends_on: [where]
    inputs: {api: where.result}
```

## Dependency snapshots

A member does not get the worktrees of the members it depends on. For each
dependency, a launch makes a *snapshot*: a read-only copy of the tree that
dependency's run ended with. `GOGOL_GROUP_DIR_<ID>` names the snapshot's
`tree/` directory.

- **What it holds.** The dependency's tracked files and its untracked files
  that are not ignored, with their permissions less the write bits. It holds
  no `.git` and no ignored file: a task that needs build output that git
  ignores does not find it there.
- **Links must stay inside.** A link must be relative, never leave the tree on
  its way, pass only through directories of the snapshot (not through another
  link), and end at something in the snapshot. Otherwise the member is not
  launched (exit code 2, nothing recorded), and the output names the link and
  its target. A file name or link target with a line break is refused too.
- **Where it is kept.** In the dependent member's own state directory:
  `<state>/group-deps/<group-id>/<run-id>/<member>/`, with the copy in `tree/`
  and its description in `snapshot.json`.
- **Who can write it.** An agent under the [sandbox](sandbox.md) cannot,
  whatever `sandbox_write` says. Nothing in the snapshot has a write bit, so a
  shell task or a check that writes into it fails, unless it gives the write
  bits back.
- **One per launch.** A new launch (`group resume --new-run`) makes new
  snapshots; those of earlier launches stay. Nothing removes them: when you no
  longer need a group's snapshots, delete `<state>/group-deps/<group-id>` with
  `chmod -R u+w` and `rm -rf`.

The member starts only after every snapshot was made and verified. The
dependency's worktree is not used after that: it can change or be removed, and
the member is still resumed and landed against its snapshot.

**If a snapshot changed after its member was done,** it cannot be put back.
`group land` refuses, and `gogol group resume <group-id> --new-run` runs the
member again with a new snapshot. While a landing is open (see
[below](#landing-is-not-atomic)) no run is replaced: land that member by hand
with `gogol land`, and the group ends `landed_outside_intent`.

## Dependencies are recorded and checked

A task with your privileges can give a snapshot its write bits back and change
it. So the group checks each snapshot against the dependency's recorded result
before and after it is used: the same files, contents, links and permissions,
and no write bit on a directory.

| When | If something differs |
|---|---|
| Before a launch: the dependency's run directory | Refused (exit code 2), the member does not start |
| Before a resume of the dependent member: its snapshots | Refused (exit code 2), the member does not start |
| After the dependent member's run ended: its snapshots | Its result is marked `dependency_changed` and is not usable |
| In `group land`: before each check, after all checks, and just before the member's branch moves | Refused |

A refusal names the dependency, the snapshot's path, the recorded tree hash
and what differs.

A member is **done** when all of this holds:

- its latest result is `succeeded` and carries no mark;
- it ran against the current result of each of its dependencies;
- those results are themselves `succeeded` and unmarked.

When an earlier member is run again, or its result gets a mark, every member
that used that result stops being done.

## Reconciliation

A member is an ordinary run: you can resume, verify or land it by hand, and a
group command can be killed before it recorded that a member finished. So
before the group uses a member's result, it reads the member's own state. If
the run moved on since, the group records a new result marked `reconciled`. A
run that a gogol process is executing is not read: the command refuses with
exit code 2.

A result can carry a *mark* that makes it unusable:

| Mark | Meaning |
|---|---|
| `journal_mismatch` | The member's journal does not verify, or does not continue the one the group recorded |
| `dependency_changed` | A snapshot the member ran against was changed |
| `continued_outside` | A member with dependencies was worked on outside the group |

- **A mark lasts as long as the run.** Putting a snapshot back, or verifying
  the run by hand, does not clear it. Only a new run does (`group resume
  --new-run`), with new snapshots.
- **Continue a member with dependencies only through the group.** A resume by
  hand may run without the group's variables, or with others, so any task that
  runs that way marks the result `continued_outside`. `gogol verify` by hand
  runs no task and is fine.
- **A member without dependencies** may be worked on by hand; the group accepts
  the result.
- **A killed member with dependencies must run again.** If the member's own
  gogol process is killed while it runs (not only the group command), the
  group cannot tell which work was its own. The result is marked, and the
  member needs `--new-run`.

## Resuming

`gogol group resume <group-id>` records what an interrupted command left and
acts on the first member that is not done:

- A member with no run is launched.
- Otherwise `gogol resume <run-id> RESUME-ARGS...` runs in the member's
  directory with the group's variables. Everything after `--` is passed to it,
  so you decide about a member's tasks through the group:

  ```bash
  gogol group resume <group-id> -- --approve deploy --reason "checked"
  gogol group resume <group-id> -- --retry build
  ```

  A failed run needs `--retry <task>`, as with `gogol resume`. The group
  never decides a task itself.
- With `--new-run` the member gets a new launch with a new id. The old run and
  its worktree stay, recorded as replaced.

Then it goes on with the later members, as `group run` does.

A resume is refused, with exit code 2 and nothing started:

- when every member is done, or the group is landed;
- while a landing is open (see below), with or without `--new-run`;
- without `--new-run`, when the member's run carries a mark, or has succeeded
  but was run against an earlier result of a dependency: the message names
  `--new-run`;
- with RESUME-ARGS for a member that has no run, or together with `--new-run`;
- while a command of the group is still alive for the member, or a gogol
  process is executing its run.

## Landing

```bash
gogol group land <group-id> [--squash|--merge] [--no-sandbox]
```

The flags mean what they mean for [`gogol land`](worktrees.md#landing-a-run),
and apply to every member; `--no-sandbox` needs `--squash` or `--merge`. The
command works in this order:

1. **Recover.** It finds and records what an interrupted `group land` already
   landed, and finishes a landing that was cut short.
2. **Check.** Every member must be done, with its snapshots as recorded. Each
   member not yet landed is then checked with `gogol land --check`: the
   preconditions and, with `--squash` or `--merge`, the gate. All members are
   checked even after one refuses. If any refuses, the command exits 2 and no
   branch was changed.
3. **Record the *landing intent*:** the mode, and for each member its run, the
   branch checked out in its directory and that branch's `HEAD`.
4. **Land** the members in order, each with the same `gogol land` without
   `--check`.

Each member is landed into the branch its directory was on when it was
checked, and only from the commit that was checked. A directory switched to
another branch in between is refused, not landed there.

Overrides (`--accept-changes`, `--accept-unverified`) are decisions about one
member, and `group land` does not accept them.

### Landing is not atomic

Members are landed one after another, in different repositories. If a landing
fails after earlier members were landed, the command stops and exits 1. It
prints both lists, with each landed member's branch and the commit it was at
before. The group is then `partially_landed`. gogol does not undo a landing:
it never resets a branch, and you may have pushed.

Run the same command again to go on. It must have the same mode and
`--no-sandbox` as before; otherwise it is refused. It checks every remaining
member again and lands what is left. A member whose worktree changed meanwhile
is refused. A commit you added to a remaining member's branch is fine: the
member is checked against the new `HEAD`.

While the landing is open, no member can be resumed or given a new run. If the
group can no longer land a remaining member, land it by hand with `gogol land
<run-id>` in its directory; the group then ends `landed_outside_intent`.

### States of a landing

| State | Meaning |
|---|---|
| `landed` | Every member was landed by the group's intent. `group land` exits 0, also when run again |
| `partially_landed` | An intent is open and at least one landing was started |
| `landed_outside_intent` | Every member is landed, and at least one landing was not made by the intent, or could not be confirmed. Final; `group land` exits 1 |

A landing counts as the group's own only when the group made it as intended:
into the intent's branch, from the expected `HEAD`, with the intent's mode and
sandbox setting and no override. These are outside the intent:

- a member you landed by hand, also with the very same flags, or before the
  intent existed;
- a branch you moved to the run yourself, unless the branch held the run
  before the intent was recorded and nothing had to move;
- a landing recorded in a journal that no longer verifies, or no longer
  continues what the group recorded;
- a landing the group made whose command was killed before it ended properly.
  `group status` reports it as "could not be confirmed".

To confirm a landing that it recovers after a kill, the group needs the
branch's reflog. A repository that keeps none (`core.logAllRefUpdates=false`),
or whose entry expired, cannot confirm it.

## The group journal

Every change of a group's state is an event in the group's journal,
hash-chained like a run's journal. The events hold each member's journal head
and tree, so the group's one head vouches for all members' journals and for
what each member was run against.

`group run`, `group resume` and `group land` print the head. Save it
outside the state directory and check it later:

```bash
gogol group journal <group-id> --expect-head <hash>
```

The command recomputes the group's chain and checks that each member's journal
verifies and holds every recorded head. It exits

- 1 when a chain is broken, the saved head is not found, or a member's run has
  moved past its latest recorded result (the next group command reconciles
  it);
- 2 when it cannot check, for example when a member's state is gone.

## Limits

- **Landing is not atomic** across repositories; a stopped landing is
  recorded and continued, never undone.
- **Snapshots are checked before and after each use, not all the time.** A
  process with your privileges that gives a snapshot its write bits back,
  changes it and reverts the change between two checks is not seen.
- **A later member sees the earlier member's run, not its merged commit.**
  After a squash or merge landing the earlier member's branch has another
  commit; the later member's gate still re-runs its checks against the
  snapshot.
- **A check that uses `GOGOL_GROUP_DIR_*` reproduces only through the
  group**, and only while the snapshot exists. `gogol verify` of such a
  member alone, without the variables, reports the check as not
  reproduced.
- **Snapshots are not removed** by gogol; they take the space of the
  dependency's files once per launch.
- **A gated landing runs every check twice** per member: in the check
  phase and in the landing.
- **One member runs at a time.**
