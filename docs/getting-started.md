# Getting started: a first verified change

This guide takes one small change from a prompt to a pull request: an agent
makes the change in a git worktree of its own, your tests decide whether it
counts, `gogol verify` re-runs them, and the result lands in your branch or
goes out as a pull request.

It uses the `claude` runner and a Go project. Any other built-in runner and
any other test command work the same way; the fields that differ are in
[Agent tasks](agent-tasks.md#permissions).

The run starts a real agent, which **spends money** on your account. To see
the same steps for free first, run `examples/replay.yaml` from a clone of
gogol: its stand-in agent costs nothing (the comments at its top say how).

## What you need

- macOS or Linux, and git. `gogol push` needs git 2.31 or newer.
- Go 1.27 or newer, to install gogol.
- The agent CLI, installed and signed in: here `claude`.
- A git repository with at least one commit, no uncommitted changes to
  tracked files, and a command that tells whether the project works, such as
  `go test ./...`.
- For the pull request at the end: a remote, and `gh` signed in if gogol is
  to open the pull request for you.

## 1. Install

```sh
go install github.com/gogol-ai/gogol/cmd/gogol@latest
gogol runners
```

`gogol runners` lists the agent CLIs gogol knows: `claude`, `codex`, `qwen`
and `agy` are built in. Whether the program of a runner is found on this
machine, `gogol doctor` tells in step 3.

## 2. Write the workflow and the prompt

A workflow file lists tasks. This one has a single agent task. Put it in the
root of your repository as `workflow.yaml`:

<!-- with files: prompts/implement.md -->
```yaml
version: v1
name: first-change

tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md       # relative to this file
    allowed_tools: [Read, Edit, Write, "Bash(go test:*)"]
    permission_mode: dontAsk           # deny what is not allowed, ask nobody
    max_budget_usd: 2                  # the agent stops at this spend
    timeout: 30m
    max_iterations: 3                  # redo until the checks pass
    protected_files: ["**/*_test.go"]  # the agent may not edit the tests
    checks:
      - name: tests
        command: go test ./...
```

What matters in it:

- **`allowed_tools` and `permission_mode`** are all the agent may do. With
  `dontAsk`, anything no rule allows is denied, so the agent never waits for
  an answer nobody will give.
- **`checks`** are your commands. The task succeeds only when the agent
  reports success *and* every check passes; the agent cannot mark a check as
  passed.
- **`protected_files`** keeps the agent from changing what the checks rely
  on. Without it an agent could make the tests pass by editing them.
- **`max_iterations`** lets the agent try again, with the check's output,
  when a check fails.

The prompt is a plain Markdown file, `prompts/implement.md`. Say what to
change, what to leave alone, and ask for the verdict line gogol reads:

```markdown
Add a `--version` flag to the command in `cmd/app`. It prints the value of
the `version` variable in `cmd/app/main.go` and exits with status 0. Add a
line about the flag to README.md.

Do not edit any test file, `go.mod` or `go.sum`.

Run commands one at a time, never chained with && or ; or pipes: a chained
command is denied if any part of it is not allowed. Run `go test ./...`
before you finish.

End your reply with one line holding only a JSON object with your verdict,
e.g. {"verdict": "pass", "reason": "the flag works, tests pass"}.
Use "fail" with the reason if you could not do it, or "human" if a person
should decide.
```

A prompt has no templating: write the task into the file.

Commit both files. The run's worktree is made from `HEAD`, and `gogol verify`
takes the checks from the workflow as it is committed there:

```sh
git add workflow.yaml prompts/implement.md
git commit -m "Add a gogol workflow"
```

Every field of a workflow is in [Workflow format](workflows.md); verdicts,
checks and loops are in
[Agent tasks](agent-tasks.md#earned-success-verdicts-and-checks).

## 3. Check the machine

```sh
gogol validate workflow.yaml
gogol doctor workflow.yaml --worktree
```

`validate` checks the file. `doctor` checks what a run with the same flags
would need, creates nothing and starts no agent. It prints one line per
finding, `ok`, `warn` or `FAIL`:

```text
ok    workflow  "first-change" is valid (1 tasks, max_parallel 1)
ok    runner    claude: /usr/local/bin/claude (task implement)
ok    git       a worktree can be made from HEAD 32088e2 of /home/me/app
ok    state     /home/me/.local/state/gogol/app-3e3339d877ac (the run will create it)
warn  sandbox   no sandbox: the agents of implement run with your privileges and can read and write whatever you can; --sandbox (or execution.sandbox: true) confines them, --no-sandbox (or execution.sandbox: false) accepts this

Ready: gogol run workflow.yaml --worktree
```

Fix every `FAIL` before you go on. The sandbox warning is a choice you make:
add `--sandbox` to both commands to confine where the agent writes and keep
it from common credential files, or `--no-sandbox` to accept that it runs
with your privileges. See [Sandbox](sandbox.md) for what the sandbox does and
does not confine.

## 4. Run

```sh
gogol run workflow.yaml --worktree
```

With `--worktree` the agent works in a checkout and on a branch of its own,
`gogol/<run-id>`, so your checkout stays as it is. The run prints its id
first and a summary at the end:

```text
Run 20261222-095746-00d3ed started (state: /home/me/.local/state/gogol/app-3e3339d877ac)
Worktree: /home/me/.local/state/gogol/app-3e3339d877ac/worktrees/20261222-095746-00d3ed (branch gogol/20261222-095746-00d3ed from 32088e2)

Run:      20261222-095746-00d3ed
Workflow: first-change
Status:   succeeded
...
TASK       STATE      ATTEMPTS  COST   DETAIL
implement  succeeded  1/1       $0.41  verdict pass (the flag works, tests pass); checks 1/1 passed: tests; verified at 7cbbbaa72d24
...
review with: git -C <worktree> diff 32088e2c7295ee3128c5351c2f5c8e83554ecbbc   (new files: git -C <worktree> status)
land with: gogol land 20261222-095746-00d3ed
Journal: 6 events, head 2fa44a43b93ace64643cc7d5ad68841f79401a0d8f9ed4677dbe1dc617eb9f7d
```

- `verified at 7cbbbaa72d24` is the commit gogol made on the run's branch
  once the verdict and the checks were in.
- The `Journal:` line ends with the head of the run's record. Save it
  somewhere outside the state directory if you want to prove later that the
  record was not rewritten; see
  [Journal integrity](verification.md#journal-integrity-save-the-head).

Ctrl-C cancels the run, and `gogol resume <run-id>` continues it. While it
runs, or afterwards, from the directory you started it in:

```sh
gogol list                         # the runs of this directory
gogol status <run-id>              # the summary above, at any time
gogol logs <run-id> implement      # what the agent said and did
gogol serve                        # the same in a browser
```

### When the run does not succeed

| Status | What happened | What to do |
|---|---|---|
| `failed`, class `unmet` | The agent said `fail`, or a check still failed after the last iteration | Read `gogol logs <run-id> implement`, improve the prompt, then `gogol resume <run-id> --retry implement` or start a new run |
| `needs_human` | The agent said `human`, or its reply had no valid verdict line | Look at the diff, then `gogol resume <run-id>` with `--approve implement`, `--reject implement` or `--retry implement` |
| `failed`, class `budget` | The agent reached `max_budget_usd` | Raise the limit or narrow the task, and start a new run |

`resume` uses the workflow and prompt stored with the run, not the files as
they are now: an edited prompt takes effect in a new run. The other classes
and what `resume` does are in [Agent tasks](agent-tasks.md#outcomes-and-retries)
and [Recovery](recovery.md).

## 5. Review and verify

Read the change with the command `run` printed:

```sh
git -C <worktree> diff <base-commit>
```

Then let gogol check its own record. Run this in your checkout:

```sh
gogol verify <run-id>
```

`verify` trusts neither the state directory nor the run's worktree. It makes
a temporary checkout of the run's result, re-runs the checks there under the
sandbox where the machine has one, and compares what it finds with the
journal and with git. After a few header lines it prints:

```text
TASK       ITEM                 RECORDED           NOW                RESULT
-          final tree           tree 1927cbdc8915  tree 1927cbdc8915  reproduced  target 7cbbbaa72d24 holds the final anchor
implement  attempt 1 judgement  -                  -                  note  completed
implement  commit 7cbbbaa72d24  tree 1927cbdc8915  tree 1927cbdc8915  reproduced
implement  check tests          pass 0             pass 0             reproduced  at 7cbbbaa72d24
implement  boundary             -                  1 path             held
verify: verified: 1 reproduced (run succeeded)
```

Exit code 0 means verified, 1 a mismatch, 2 that it could not verify. Add
`--expect-head <head>` with the head you saved to check the journal against
it too. What `verify` can and cannot prove is in
[Verifying a run](verification.md#verifying-a-run).

## 6. Land it, or open a pull request

Both commands work only on a succeeded run. Use one of them.

**Into your branch.** In your checkout, with no uncommitted changes to
tracked files:

```sh
gogol land <run-id>
```

```text
Landed run 20261222-095746-00d3ed into main by fast-forward: 32088e2..7cbbbaa (1 run commit, 0 land commits)
```

This is a fast-forward to exactly the tree that was verified. If you
committed on your branch since the run started, use `--squash` or `--merge`:
both re-run the checks on the new tree first. `land` never pushes. See
[Landing a run](worktrees.md#landing-a-run).

**As a pull request.** `push` is the only gogol command that contacts a git
remote. It verifies the run, creates one new branch on the remote at the
commit it verified, and with `--open-pr` opens the pull request with your
`gh` login:

```sh
gogol push <run-id> --remote origin --branch feature/version-flag --open-pr --base main
```

Without `--open-pr` it only pushes the branch, and you open the pull request
yourself. Without `--branch` the branch is named `gogol/<run-id>`. A run that
does not verify is not pushed. See [Pushing a run](worktrees.md#pushing-a-run).

## 7. Clean up

The worktree is a full checkout, and nothing removes it for you:

```sh
gogol worktree remove <run-id>
```

It deletes the run's branch too once the work is proven to be in your branch:
at once after `land`, and after a pull request once your checkout has the
merge (`git pull`). The run's records and logs stay; to free the space the
largest of them take, see [Pruning](pruning.md).

## Where to go next

| You want to | Read |
|---|---|
| Have a second agent judge the change | [Independent review](review.md) |
| Run several tasks: a test first, then the change | [Workflow format](workflows.md), `examples/tdd.yaml` |
| Generate the workflow from an OpenSpec change or a Spec Kit feature | [Planning](planning.md) |
| Limit what a whole run may spend | [Cost](cost.md) |
| Install dependencies in every checkout gogol makes | [Preparing a checkout](worktrees.md#preparing-a-checkout) |
| Know what gogol does not guarantee | [Limitations](limitations.md) |
