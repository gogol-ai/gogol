# Worktrees: a checkout of its own for a run

By default a run works in the directory `gogol run` was started in, so agents
edit your own checkout, and your edits and theirs mix. With a git worktree
the run gets a checkout and a branch of its own:

```yaml
version: v1
name: in-a-worktree
execution:
  worktree: true            # or: gogol run --worktree wf.yaml
tasks:
  - {id: build, executor: shell, command: go build ./...}
```

`--worktree` and `--no-worktree` override the workflow's `execution.worktree`
(giving both is a usage error).

The usual course of such a run:

```bash
gogol run wf.yaml                 # works on the branch gogol/<run-id>
git -C <path> diff <base-commit>  # review; run prints this command filled in
gogol land <run-id>               # bring the branch into yours (or: gogol push)
gogol worktree remove <run-id>    # when you no longer need the checkout
```

gogol leaves the result to you. It never commits outside the run's branch in
its worktree, never merges into your branch on its own, and keeps the
worktree and its branch after the run, whatever its status. Only two
commands, which you run yourself, go further: [`gogol land`](#landing-a-run)
moves your branch, and [`gogol push`](#pushing-a-run) is the only command
that contacts a git remote.

## Starting, resuming and removing

### Start

gogol runs the equivalent of `git worktree add -b gogol/<run-id>
<state>/worktrees/<run-id> <HEAD>`: a new branch from the commit `HEAD` names
now. The worktree is in the [state directory](commands.md#state-directory),
so it never appears in your repository's `git status`. If you start the run
below the repository root, its tasks run in the same subdirectory of the
worktree, which must exist in `HEAD`.

The run is refused (exit code 2, nothing is created) unless:

- `git` is on `PATH` and the directory is in a git work tree;
- `HEAD` names a commit (the repository is not empty);
- tracked files have no uncommitted changes, staged or not. The worktree is
  made from `HEAD` and would not have them: commit or stash them.

Untracked files that are not ignored do not stop the run. A warning names
them, as they are not in the worktree.

`run` and `status` print `Worktree: <path> (branch gogol/<id> from <base>)`.
`run` adds the command to review the result and, after a successful run,
`land with: gogol land <run-id>`. New files the run did not commit are not in
that diff; `git -C <path> status` shows them.

### Run commits

gogol commits the worktree on `gogol/<run-id>` after each *exclusive* task
that passed all of its evidence (verdict, checks, review, outputs). A task is
exclusive when it runs alone: it is guarded (`protected_files` or `writes`),
reviewed, or has `rollback: task_start`.

- **What is committed:** the whole tree as it was verified, that is, every
  tracked and untracked file that is not ignored. Put what should not be
  committed in `.gitignore`. A tree equal to the branch head's is not
  committed again.
- **How:** with gogol's identity `gogol <gogol@localhost.invalid>` (you need
  no `user.name`), no hooks and no signing. The message holds facts only,
  never agent text: `gogol: task T verified (run R, attempt N, iteration I)`
  and `Gogol-*` trailers.
- **Approving** such a task commits it too, with `Gogol-Decision: approve`.
- **Other tasks** may run in parallel and get no commit of their own. Their
  changes stay uncommitted until an exclusive task's commit includes them,
  until gogol commits them before it makes or merges a
  [lane](#lanes-a-worktree-per-task), or until `gogol land` or `gogol push`
  does. There is no commit at the end of a run.
- **A commit that fails** (a lock left behind, Git LFS missing) fails the task
  with class `anchor_failed`. Fix the repository and `--retry` the task.

`status` shows `verified at <commit>`, or `verified at tree <hash>` for a
task without a commit, and `(not on branch …)` if an agent rewrote the branch
since.

### Resume

`resume` continues in the run's worktree and takes no worktree flags. It
refuses (exit code 2, nothing changed) if the directory is gone, is no longer
a git worktree, or has another branch checked out. To restore it, run
`git worktree prune` and `git worktree add <path> <branch>` in the repository.

### Remove

Nothing is removed automatically, and a worktree is a full checkout, so remove
those you are done with:

```bash
gogol worktree remove <run-id> [--force]
```

It refuses while a gogol process executes the run, and while the worktree has
uncommitted changes (including new files). `--force` discards those changes.
The run's records and logs stay; `status` shows `(removed)`.

The run's branch is deleted only when its work is proven to be in your
branch. The output says how:

| Output | Proof |
|---|---|
| `landed into <branch> at <sha>`, or `landed into <branch> by squash at <sha>` | The run's landing record names the branch tip, and the landed commit is still in the branch it was landed into |
| `fully merged` | `git branch -d` accepts it |
| `its N changed paths have the same content in <branch> at <sha>` | Every path the branch changed since its base has the same content and mode in your branch, for example after a squash merge by hand |

For the last two, "your branch" is the current branch of the checkout you run
the command in, or the main checkout's `HEAD` when you run it outside the
repository.

Otherwise the branch is kept. The output says why (up to 10 paths that
differ, or that the branch changed nothing) and prints `git branch -D
gogol/<run-id>` for when you are done with it. A path you changed again after
a squash merge differs, and so does one whose name changed only in case or
whose content a git filter normalised.

If you deleted the worktree directory by hand, `worktree remove` cannot find
the repository: run `git worktree prune` and `git branch -d gogol/<run-id>`
yourself.

## Preparing a checkout

A worktree is made from a commit, so it has none of the files git ignores:
no `node_modules`, no virtual environment, no generated code. With
`execution.setup` a workflow names one command that makes them. gogol runs it
in every checkout it makes, before anything else runs there:

```yaml
version: v1
name: setup
execution:
  worktree: true
  max_parallel: 2
  setup:
    command: echo "prepared for $GOGOL_SETUP_FOR" > setup-demo.out   # required; run with sh -c
    timeout: 1m              # optional, 1s to 24h, default 10m
    # env: [NPM_TOKEN]       # optional, as a task's env
tasks:
  - id: notes
    executor: agent
    runner: fake-agent
    prompt: prompts/setup-notes.md
    permission_mode: work
    writes: ["replay-demo/notes.txt"]
    isolation: worktree
    checks:
      - {name: prepared, command: test -s setup-demo.out && test -s replay-demo/notes.txt}
  # ... "more", a second lane task, and "show", a shell task after both
```

In a real project the command is the one that installs from a lock file:
`npm ci`, `go mod download`, `uv sync --frozen`.

The example is [`examples/setup.yaml`](../examples/setup.yaml). It runs as it
is in a clone of gogol's repository, with a stand-in agent that costs
nothing. `setup-demo.out` is ignored by git there, so only the setup can make
it, and every check needs it:

```bash
export PATH="$PWD/examples/runners:$PATH"
gogol run examples/setup.yaml
gogol verify <run>
gogol land --squash <run>
```

**Where it runs**

- In the run's worktree, before the first task.
- In each [lane](#lanes-a-worktree-per-task), before the task's first attempt
  there, and in the checkout a lane's merge is checked in, before its checks.
- In each temporary checkout of [`gogol verify`](verification.md#verifying-a-run)
  and of the gate of `gogol land --squash|--merge`, before the first check.
- In the worktree of a [replay](replay.md).

It never runs in your own checkout: for a run without a worktree it runs only
in `verify`.

**How it runs**

- As `sh -c <command>`, in the checkout's subdirectory that matches the
  directory the run was started in. At the timeout it is stopped with every
  process of its group.
- In a run without the sandbox, like a shell task, even when the run has one
  for its agents. In `verify` and the gate it is confined as the checks are.
- With a task's [environment](workflows.md#environment): without `env` it
  inherits gogol's whole environment; with `env` it gets only the listed
  variables, so list `PATH` too if it needs more than `/usr/bin:/bin`.
- With these variables:

  | Variable | Value |
  |---|---|
  | `GOGOL_RUN_ID` | The run |
  | `GOGOL_SETUP_FOR` | `run`, `lane`, `candidate`, `verify` or `replay` |
  | `GOGOL_REPO_DIR` | The main working tree of the repository, to copy a cache from. Read it, do not write it. Tasks do not get this variable |
  | `GOGOL_LANE_TASK` | In a lane task's checkout: the task |

**What the command must do**

- **Create ignored files only.** gogol compares the whole checkout before and
  after the command, ignored files left out. Any difference fails the setup,
  even when the command exits 0, and up to 10 changed paths are named. A lock
  file that an installer rewrites is such a difference: use the command that
  installs from it as it is (`npm ci`, not `npm install`).
- **Not commit.** `HEAD` must name the same commit before and after.
- **Leave submodules at their recorded commit,** or not checked out
  (`git submodule update --init` is right; the files in them are not
  compared). A submodule at another commit, one whose directory was removed,
  or a repository cloned to a path git does not ignore fails the setup. A
  temporary checkout keeps the submodules an earlier setup checked out, so
  update them every time, not only when they are missing.
- **Be safe to repeat over its own output.** A setup may run again in a
  checkout that holds the ignored files an earlier one left.
- **Leave only what you could remove.** gogol cleans temporary checkouts and
  removes worktrees with your permissions, which fails on read-only files in
  read-only directories. Go's module cache is one: if a setup fills it inside
  the checkout (`GOMODCACHE="$PWD/.deps" go mod download`), add `-modcacherw`
  to `GOFLAGS`.

**When a setup fails.** In the run's worktree the run fails before any task
(exit code 1, error class `setup_failed`, every task still pending). The
output names the logs and the worktree, which is kept as the setup left it.
Fix the cause and run `gogol resume <run>`; no `--retry` is needed. A setup
that succeeded is not run again in that worktree. For a lane, see
[Parallel lanes](agent-tasks.md#parallel-lanes-isolation-worktree).

A repeated setup needs the checkout as it was made. If a tracked or
unignored file differs, or `HEAD` is not the base commit, the setup is
refused, naming the paths and the base commit. gogol restores nothing: put
the paths back, for example with `git -C <worktree> checkout <base-commit> --
<path>`, remove files that were added, then resume.

**Looking at it.** `gogol status` has a line `Setup: ok (42s)`, `Setup:
failed (exit 1)` or `Setup: failed (changed: package-lock.json)`. `gogol logs
<run> --setup` prints the last setup's output, and `gogol logs <run> <task>
--setup` the last one for that lane task. The logs of a run's setups are in
`<state>/runs/<run>/setup/`.

**Cost.** The command runs once per checkout. A run with three lanes runs it
at least seven times: the worktree, three lanes and three merges. `verify`
runs it at least once per commit it re-runs checks at. Keep it fast: install
from a local cache, or copy one from `$GOGOL_REPO_DIR`.

## Lanes: a worktree per task

A task with `isolation: worktree` works in a *lane*: a worktree of its own.
Independent tasks of one run can then work at the same time without sharing a
tree. [Agent tasks](agent-tasks.md#parallel-lanes-isolation-worktree) says how
to declare one and what happens when its work is merged. Lanes need git 2.38
or newer.

- **Where.** Lane `<n>` of a task is the worktree
  `<state>/worktrees/<run-id>.lanes/<task>.<n>` on the branch
  `gogol/lane/<run-id>/<task>/<n>`, made from the run's branch tip. A retry
  after a failed attempt continues in the same lane. A retry after a conflict,
  or after a merge whose checks did not pass, gets a new lane, `<n>` + 1.
- **Merged into the run's branch.** The work of a lane that passed is merged
  with the run's branch and checked there again; only then does the run's
  branch get it. The branch holds each lane's work as one `lane-merge` commit,
  or as the lane's own commits when nothing else was merged since the lane was
  made. Landing the run lands them all.
- **Prepared.** With `execution.setup`, each new lane is
  [set up](#preparing-a-checkout) before its task's first attempt in it, and
  so is the checkout its merge is checked in. After a failed setup the retry
  uses the same lane again.
- **Status.** Each lane task's line shows `lane: <path> (<branch> from
  <base>)` and how far it got: `ready`, `merging`, `merged at <sha>`,
  `conflict in N paths with <tasks>` (with the `gogol resume <run> --retry
  <task>` that makes a new lane), or `merge not verified (<checks>)`. A halted
  run has a `Halted:` line with the reason (`merge_conflict` or `run tree
  changed`), the task and the way on.

`gogol worktree remove <run>` removes the run's lanes first, then its
worktree:

- A lane with uncommitted changes refuses the whole removal, before anything
  is removed, unless you give `--force`.
- A lane that is not on its own branch (another branch, or a detached `HEAD`
  that may hold commits nothing else refers to) refuses it even with
  `--force`. Put it back on its branch or remove it yourself.
- A merged lane's branch is deleted. The branch of a lane that was not merged
  is kept; the output names it and the `git branch -D` for when you are done
  with it.

`gogol prune` removes the copies gogol keeps for the lanes together with the
run's (see [Pruning](pruning.md)).

## Landing a run

`gogol land <run-id>`, run in your checkout of the repository, brings a
succeeded run's branch into the branch you have checked out. There are three
ways:

| Command | Your branch gets | Use it when |
|---|---|---|
| `gogol land <run>` | The run's commits, by fast-forward: exactly the tree that was verified | You committed nothing since the run started |
| `gogol land <run> --squash` | One new commit | Your branch moved, or you want one commit |
| `gogol land <run> --merge` | A merge commit whose second parent is the run's branch | Your branch moved, and you want the run's commits |

A squash or a merge makes a new tree, so those two first verify the run and
re-run its checks on that tree (see [the gate](#squash-and-merge-landings)).
gogol never rebases, and `land` never pushes.

```
$ gogol land 20260105-101500-a1b2c3
Committed leftover changes on gogol/20260105-101500-a1b2c3: e20eba3 (1 path, tree verified at 19a53fd7efe2)
Landed run 20260105-101500-a1b2c3 into main by fast-forward: 22c630e..e20eba3 (1 run commit, 1 land commit)
Journal: 9 events, head 515fd399dd0e...
The worktree and branch remain; when you no longer need them: gogol worktree remove 20260105-101500-a1b2c3
```

### What a landing needs

Otherwise `land` refuses, with exit code 2 and nothing changed:

- **The run** succeeded, no gogol process owns it, and its worktree still
  exists on its branch. A [replayed](replay.md) run cannot be landed in any
  mode, since no agent produced its change: land the original run.
- **Your checkout** is of the same repository (the main checkout or another
  worktree, not the run's own) and on a branch, not a detached `HEAD` and not
  a `gogol/` branch.
- **It is clean:** no uncommitted change to tracked files, and no merge,
  rebase, cherry-pick or revert in progress. Untracked files are fine unless
  one is where the landing writes.
- **Your `HEAD`**, for a fast-forward, is the run's base commit or a commit
  between it and the run's branch tip. If you committed on your branch after
  the run started, `land` names both commits and the gated ways on, `--squash`
  and `--merge`. You can also run `git merge gogol/<run-id>` yourself; gogol
  does not verify the result.
- **The worktree** still holds the tree that was verified last, the run's
  *final anchor* (see [Verification](verification.md)). For a run started in a
  subdirectory, uncommitted changes outside it are refused too.

If you or an agent changed the worktree since, `land` shows both hashes, the
changed paths it knows and the way on: `gogol land <run> --accept-changes
--reason <text>`. That lands the current tree by fast-forward and records the
anchor, the current hash and your reason in the journal. A run without a final
anchor needs `--accept-changes` too.

`--expect-head <head>` also checks the run's journal, against the head that
`gogol run` printed and you saved outside the state directory. If the journal
was rewritten or cut since, `land` refuses with exit code 2 and changes
nothing. The hash must be the full 64 hex digits.

### What a landing does

- **Changes the run left uncommitted** become one commit on `gogol/<run-id>`,
  made only after every check passed: `gogol: land run <run> (changes not in a
  run commit)`, with gogol's identity, no hooks, no signing, and the trailers
  `Gogol-Run`, `Gogol-Kind: land` and `Gogol-Tree-SHA256`. A clean worktree
  gets none.
- **Your branch is fast-forwarded,** and your index and files with it. The
  reflog entry reads `gogol land <run>: Fast-forward`; for a landing by a
  [group](groups.md) it also names the group.
- **Your repository's hooks do not run** (no `post-merge`, no
  `reference-transaction`). If you rely on one, run `git hook run post-merge`
  yourself.
- **The commits are unsigned.** In a repository with `merge.verifySignatures`
  `land` refuses, and you merge by hand.
- **It is recorded** in the run's journal, and `status` shows `Landed:   into
  main at e20eba3 (fast-forward, land commit e20eba3), <time>`. Running `land`
  again says `already landed` and exits 0.
- **Nothing is removed.** `gogol worktree remove <run>` then deletes the
  branch as landed.

**After an interrupted `land`** (killed, or exit code 1), run the same command
again. It reuses a commit already made, and finds and records a landing that
happened before it was recorded (`already contained`). If `land` was killed
while git was updating your files, `git status` shows them partly changed.
`land` starts only on a checkout without uncommitted changes to tracked
files, so `git reset --hard` returns to your `HEAD`, and you can repeat `gogol
land`. gogol never resets your checkout itself.

### Squash and merge landings

`--squash` and `--merge` need git 2.38 or newer, and your `HEAD` must contain
the run's base commit. Nothing changes until the *gate* passed:

```
$ gogol land 20260105-101500-a1b2c3 --squash
Gate:      verified run at branch tip 1d1b1ab6033d (2 reproduced); candidate 44df27db5ff4 on main: 2 reproduced   Sandbox: Seatbelt (sandbox-exec)
Landed run 20260105-101500-a1b2c3 into main by squash: 0a4e6f9..44df27d (1 squash commit of gogol/20260105-101500-a1b2c3 at 1d1b1ab)
Journal: 9 events, head 515fd399dd0e...
The worktree and branch remain; when you no longer need them: gogol worktree remove 20260105-101500-a1b2c3
```

1. **The candidate.** gogol merges your `HEAD` with the run's work, without
   touching your checkout, index or branches. Conflicts refuse the landing,
   with the paths; gogol does not resolve them. The candidate commit has
   gogol's identity and the trailers `Gogol-Run`, `Gogol-Kind: squash|merge`
   and `Gogol-Tree-SHA256` (the run's final anchor).
2. **The gate** has two parts. It verifies the run as
   [`gogol verify`](verification.md#verifying-a-run) does. Then it re-runs
   every check of the run's succeeded tasks on the candidate, in dependency
   order. The checks come from the trusted workflow: the one in the run's base
   commit, or `--workflow FILE`.
3. **The landing,** when the run verifies and every check gives the recorded
   result again.

Details of the gate:

- A recorded failure that now passes, and a failure with another exit code,
  count as reproduced.
- A lane task's `lane_only` checks are not re-run on the candidate. They
  measure a lane's change from its base, and are listed as `lane only, not
  re-run here`.
- A refusal prints the verify report and names each failing check and its log.
- The gate runs again on every `land`; no earlier result is reused. Each one
  is recorded as a verification, which `status` shows as `(land gate
  candidate)`.
- It does not show that the merge is semantically right, or that tests your
  branch added pass if the run's workflow does not name them.

**Landing despite failed checks.** `--accept-unverified --reason TEXT` lands
when the run itself verifies and the only problems are candidate checks that
failed, were flaky or timed out. The journal records the reason and
`overridden: true`; the commit does not. The flag does not cover a broken
journal, a definition or record that does not match, conflicts, checks that
could not start, or anything the run's own verification could not verify.

**Without the sandbox.** `--no-sandbox` runs every check of the gate
unconfined, as [`gogol verify --no-sandbox`](verification.md#verifying-a-run)
does, for checks that cannot work under the sandbox. **The checks then run
the merged code with your privileges.** It changes how checks run, not how
their results are judged, so it is no override; you can combine it with
`--accept-unverified`. The `Gate:` line ends with `Sandbox: none
(--no-sandbox)`, and `status` says `(squash, gate verified, gate
unsandboxed)`. With a fast-forward, which runs no checks, it is a usage error.

**A machine without a working sandbox does not stop the landing.** The checks
of the gate then run unconfined too, also without the flag. The `Gate:` line
says `Sandbox: none`, and `status` says `gate unsandboxed: no sandbox
available`. If you need the confinement, make sure first that the sandbox works
([Sandbox](sandbox.md)).

**Uncommitted changes of the run** are part of what the gate judges, and are
committed on `gogol/<run>` after it passed. For `--merge` that commit is the
merge's second parent. `--accept-changes` cannot be combined with `--squash`
or `--merge`: the gate needs evidence for the tree it merges.

**Afterwards.** `status` shows `Landed:   into main at 44df27d (squash, gate
verified), <time>`. An interrupted landing is run again with the same command.
A later `gogol verify` of the run judges the run's own commit, not the
candidate.

### Checking and binding a landing

These flags combine with every mode and with each other. Scripts that land
several runs together use them.

**`--check`** does everything the landing would check, with `--squash` or
`--merge` also the gate, and then stops:

```
$ gogol land 20260105-101500-a1b2c3 --check
Check: run 20260105-101500-a1b2c3 would land into main by fast-forward: 22c630e..1d1b1ab, after committing leftover changes (1 path) on gogol/20260105-101500-a1b2c3
Nothing was landed: no commit was made and no branch, index or file was changed by gogol; a landing runs its own checks
Journal: 8 events, head 7a3c90e4b1d2...
```

It exits 0 when the same command without `--check` would land now (or the run
is already landed), 2 with the refusal the landing would print, and 1 when an
operation failed. gogol may write git objects, and a gate records its
verification as in a landing. Two things to know:

- The checks the gate re-runs are your commands and can have effects of their
  own; with `--no-sandbox` they run with your privileges.
- A passed check promises nothing about a later landing. The repository can
  change in between, so the landing checks everything again.

**`--into BRANCH[@COMMIT]`** refuses unless your checkout is on BRANCH and,
with COMMIT, unless `HEAD` is that commit or the run's landing is already in
BRANCH. COMMIT is a full commit hash; a short one is a usage error. If you
switch the checkout to another branch while the gate runs, nothing is moved.

**`--require-tree DIR=HASH`**, repeatable, refuses unless the directory DIR,
outside the run, still has the tree HASH. gogol hashes the tracked and the
untracked, not ignored files of DIR, which must be a git work tree, after the
gate and before anything is committed or moved. HASH is the full 64 hex
digits, as in the `Gogol-Tree-SHA256` trailer of a run's commits. A landing
found already made is recorded whatever the directory looks like now.

**`--require-snapshot DIR=HASH`**, repeatable, does the same for a
[dependency snapshot of a group](groups.md#dependency-snapshots); `gogol group
land` passes it. DIR is the snapshot's root, which holds `snapshot.json` and
`tree/`. The snapshot must name the tree HASH and hold exactly the files,
contents, links and permissions it was made with, with no write bit on any
directory. A directory that is not a snapshot is refused.

All of these refusals exit 2 and change nothing.

## Pushing a run

`gogol push <run> --remote NAME` publishes a succeeded worktree run for a pull
request. It verifies the run, creates one new branch on the remote you name,
at the commit it verified, and records the push. With `--open-pr` it also
opens the pull request; without it, you open one from the pushed branch.

```
$ gogol push 20260105-101500-a1b2c3 --remote origin --branch feature/add-x --body pr.md
Pushing run 20260105-101500-a1b2c3 to origin (https://github.com/acme/app.git) as branch feature/add-x at 4c1d2e9a7b3f
Pushed:   to origin feature/add-x at 4c1d2e9a7b3f (land commit 4c1d2e9a7b3f)
Verified: verified at 9e0f5b8a1c27 (uncommitted snapshot) (3 reproduced), 2026-12-13 11:31:02
Journal: 12 events, head 7a3c90e4b1d25f6a8c03e9d7b4a1f25c6e8d0b3a9f47c1e2d5b6a8f0c3e9d71b
Summary:  pr.md
Open the pull request from feature/add-x, or run the same command with --open-pr
$ gh pr create --head feature/add-x --body-file pr.md
```

Or let gogol open it, with the same summary as its description:

```
$ gogol push 20260105-101500-a1b2c3 --remote origin --branch feature/add-x --open-pr --base main
...
PR:       #42 https://github.com/acme/app/pull/42 (feature/add-x into main), opened
```

`push` needs git 2.31 or newer.

### What is verified

Everything [`gogol verify <run>`](verification.md#verifying-a-run) checks,
with the trusted workflow from the run's base commit or `--workflow FILE`. The
verification is recorded, and `status` shows it.

The checks run under the sandbox, unless you give `--no-sandbox` or the machine
has no working sandbox: they then run unconfined, with your privileges, and the
push goes on. `status` says so.

- A run that does not verify is refused with the report, and there is no
  override. You can still publish it with `git push` yourself; gogol records
  nothing of that.
- The worktree must still hold the run's final anchor; there is no
  `--accept-changes`.
- `--expect-head HASH` pushes only if the run's journal holds a head you saved.

### What is sent

- **The commit.** The run's branch tip or, when the run left changes
  uncommitted, the commit `land` would make of them, made on the run's branch
  after the verification passed.
- **The branch.** `--branch NAME`, by default `gogol/<run-id>`. It is only
  created: nothing is ever forced, updated or deleted. If the branch exists at
  another commit, the push is refused (pick another `--branch`); at the same
  commit it is recorded as `already on the remote`.
- **Nothing else.** No tag, submodule or push option is sent, whatever
  `push.followTags`, `push.recurseSubmodules` or `push.pushOption` say.

**The history is published too.** The verification judges trees, but every
commit reachable from the pushed one is sent, with content a task added and a
later task removed.

### The remote

`--remote` is required and names a configured remote; a URL is refused. gogol
reads its one push URL (`git remote get-url --push`) and uses exactly that
repository to the end, also if the remote is re-pointed meanwhile. The
destination is printed before anything is sent, without credentials.

Refused before anything is contacted:

- a remote with several push URLs, and a mirror remote;
- a URL that a configured `insteadOf` or `pushInsteadOf` rule names exactly;
- a remote that points at this repository itself or one of its worktrees.

No local ref changes: `refs/remotes/<remote>/<branch>` appears at your next
`git fetch`.

### Hooks and credentials

- **Your `pre-push` hook runs.** A secret scanner belongs there, and Git LFS
  uploads from it. Its two arguments are a temporary remote name,
  `gogol-push-<id>`, in place of your remote's name, and the URL. `git config
  remote.$1.url` gives the URL too.
- **Credentials** come from your credential helper or SSH agent. Nothing
  prompts: a missing credential fails at once, and git and ssh run without
  your terminal. Askpass programs do not run (`GIT_ASKPASS`, `core.askPass`
  and `SSH_ASKPASS` are overridden), so a token supplied that way is not used.
  A credential helper that opens a window of its own is not stopped.
- **Git's traces** (`GIT_TRACE*`, `GIT_CURL_VERBOSE`, `trace2` targets) are
  off for these commands, as an HTTP trace holds credentials.

### The record

The journal records the destination (without credentials), the remote's name,
the branch, the commit and the verification the push rests on. It records
what git reported then: the remote branch may be moved or deleted later.
`status` shows one line per destination and branch: `Pushed:   to origin
feature/add-x at 4c1d2e9a7b3f (land commit 4c1d2e9a7b3f), <time>`.

Running the same command again says `already pushed` and exits 0 without
contacting the remote or verifying. Another remote, another branch name, or a
remote whose URL changed is a new push with its own verification.

### The summary: `--body FILE`

`--body FILE` writes a Markdown summary for the pull request's description,
from gogol's records only:

- the run id, the workflow file and its SHA-256, the base and pushed commits,
  the final anchor and the gogol version;
- one row per task: executor, state, attempts, checks passed, reviewed,
  decided by an operator;
- the verification the push rests on, also after a later `gogol verify`;
- the journal head, with the command that checks it. This is a copy of the
  head outside the state directory (see [Verification](verification.md)).

It holds no prompt, reply, review, decision reason, log line, cost, absolute
path or URL. The same records give the same file. It is also written for a
push already recorded, and never on a refusal.

### Opening the pull request: `--open-pr`

`--open-pr` opens one pull request from the pushed branch, titled `gogol run
<run-id>`, with the summary as its description, and records it (`status` shows
a `PR:` line).

| Flag | Meaning |
|---|---|
| `--base BRANCH` | The branch to merge into; by default the repository's default branch |
| `--draft` | Open it as a draft |
| `--forge github` | The hosting service of a self-hosted GitHub. By default it is chosen by the push URL's host (`github.com`) |

gogol uses your `gh` login. Before anything is verified or sent, `gh` must be
on `PATH`, signed in to the host (`gh auth status`) and able to see the
repository (`gh repo view`), since git may push with other credentials.
Otherwise the command refuses with exit code 2 and nothing is pushed. Once the
branch is pushed, a problem with `gh` exits 1: the branch is published, the
pull request is not.

If a pull request exists already:

- One that gogol recorded is printed, even without `gh`.
- An open one from the branch at the pushed commit is recorded, and no second
  one is opened.
- An open one at another commit or into another base is left as it is, and
  the command fails.
- If several are open from the branch at the pushed commit, the command fails
  and asks for `--base`.

If the remote branch was moved after the push, no pull request is opened and
the command fails, since its head would not be the verified commit. A run
pushed earlier without `--open-pr` gets its pull request by running the same
command with it; nothing is verified or sent again.

### Exit codes of `gogol push`

| Code | Meaning |
|---|---|
| 0 | Pushed, or already pushed |
| 1 | Reading the remote, the transfer, the record, the summary or the pull request failed. A push that was recorded stays recorded |
| 2 | Refused before anything was sent, also `--open-pr` without a usable `gh` |

After exit code 1 the message says what is left, for example a commit on the
run's branch. Run the same command again: it continues where the last one
stopped.

### After the merge

A pushed branch is not a landing. Once your checkout contains the merged pull
request (`git pull`), `gogol worktree remove <run>` deletes the run's branch
if it is [proven to be merged](#remove). Delete the remote branch on the
hosting service.

### Limits of a push

- The pushed commits carry gogol's identity and no signature, and gogol does
  not sign or re-author them. A remote that requires signed commits or
  verified authors rejects them (exit code 1, nothing recorded).
- The hosting service's checks and merge are outside the run's evidence.
- `--open-pr` works only on GitHub and opens no pull request from a fork. If
  the summary is longer than the service accepts, the command fails and the
  push stays recorded. gogol never edits, retargets, merges or closes a pull
  request, and does not track what happens to it later.
- The push URL and the `pre-push` hook come from the repository's git
  configuration, which a run executed without the sandbox could have changed.
  `push` trusts them as your own `git push` would. A rewriting rule for exactly
  that URL, or a remote named `gogol-push-<id>`, added while the command runs
  is not detected.

## What a worktree does not give you

- **Not a sandbox.** It separates checkouts, not processes. An agent can still
  write anywhere your user can, also into your own checkout, unless the run
  also has a [sandbox](sandbox.md).
- **Hooks** configured in the repository (`post-checkout`) run when the
  worktree is created.
- **Submodules** are not initialised in the worktree (a warning is printed);
  a [setup](#preparing-a-checkout) can initialise them.
- **Ignored files are absent,** such as build caches and `node_modules`; a
  [setup](#preparing-a-checkout) can make them.
- **Guarded tasks still run alone** within the run, since its tasks share the
  one worktree (see [Write
  boundary](agent-tasks.md#write-boundary-protected_files-and-writes)). But
  your own edits in your checkout are no longer reported as their violations.
- **The base commit is fixed** when the run starts. If your branch moves
  meanwhile, land with `--squash` or `--merge`.
