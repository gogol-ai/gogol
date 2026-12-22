# Independent review: a second agent judges the work

Checks prove what a command can test. A *reviewer* is a second agent, ideally
of another vendor or model, that judges whether the change does what the
task asked. It runs after the agent's `pass` verdict, the result check and
every check, and before outputs are captured. Below, the *worker* is the agent
that did the task:

```yaml
tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md
    allowed_tools: [Read, Edit, Write]
    max_iterations: 3
    followup_prompt: prompts/fix.md
    checks:
      - {name: tests, command: go test ./...}
    review:
      runner: codex                 # required
      prompt: prompts/review.md     # required, relative to the workflow file
      permission_mode: read-only    # must be one of the runner's read_only modes
      # model, effort, allowed_tools, max_budget_usd as for a task;
      # timeout defaults to the task's
```

See `examples/review.yaml`. `validate` warns when the reviewer is the same
runner and model as the worker, and when a reviewed task has no checks.

## Outcomes

The reviewer ends its reply with a verdict line, like any
[agent task](agent-tasks.md#earned-success-verdicts-and-checks):

| Reviewer | The attempt |
|---|---|
| `pass` | succeeds, and its outputs are captured |
| `fail` | fails with class `unmet`; a loop starts its next iteration |
| `human`, no verdict or an invalid one, a timeout or a failed run | the task waits for a person: `resume --approve`, `--reject` or `--retry`, which repeats the work and the review |
| changed a file | fails with class `violation` |

After a `fail` the worker is told `review: fail: <reason>`: in the feedback of
a continued session (`followup_prompt`), else in the earlier-attempts block of
its fresh session. The reason is also in
`$GOGOL_ARTIFACT_DIR/failure/attempt-<n>.txt`. A cancelled run cancels the
attempt.

## The reviewer cannot change the work

- **By its mode.** The runner must declare what is read-only for it, and the
  review must use a mode, and list `allowed_tools`, from that. Anything else
  is a validation error.

  | Built-in runner | Modes | Tools |
  |---|---|---|
  | `claude` | `dontAsk`, `plan` | `Read`, `Grep`, `Glob` |
  | `codex` | `read-only` | |
  | `qwen` | `plan` | |
  | `agy` | `plan` | |

- **By the sandbox.** Under `--sandbox` the reviewer's working directory is
  not writable.
- **By comparison, always.** After the reviewer exits, gogol compares the tree
  with the one it gave it. Any change is put back and fails the attempt with
  class `violation`, recorded as the reviewer's.

## What the reviewer receives

The reviewer always starts a new session. It gets its own prompt, then a block
of facts from gogol's records:

- the task's prompt (and the follow-up sent), and the worker's verdict and
  reason;
- each check with its command and log path;
- the changed paths and a diff (cut at 192 KiB), and the SHA-256 of the
  reviewed tree;
- the paths this attempt changed, and any path something else changed between
  the task's attempts (another task, a person before `--retry`), or that this
  is unknown after an interrupted attempt.

The worker's reply text and its notes are not included. The block is at most
256 KiB, so the reviewer needs a runner that takes its prompt on standard
input, as all built-in runners do.

**The diff is of the whole task**, not of the last attempt: a later attempt or
loop iteration is judged on all the work. Changes earlier tasks made are left
out. A worker that commits, amends or leaves files untracked cannot hide a
change. When the task changed nothing, the block says `no change since the
task started`; the reviewer still runs.

## Budget and scheduling

- An attempt of a reviewed task counts as two agent runs, and reserves the
  budget of both the task and the review. Under `max_spend_usd` the review
  needs its own `max_budget_usd`.
- A reviewed task runs alone, like a
  [guarded](agent-tasks.md#write-boundary-protected_files-and-writes) one, and
  needs the working directory to be in a git work tree.

## Seeing the review

- `gogol status` shows `review pass (codex gpt-5)`, with `, empty diff` when
  the task changed nothing.
- The review's cost comes after the attempt's: `$0.50+$0.25`, or
  `$0.50+~$0.03` when it was estimated from `execution.token_prices`. For a
  codex review the estimate needs a `model` on the review.
- `gogol logs` prints the review's verdict, outcome, session, cost, token
  usage, tree hash and output, any change it made, and the paths of the diff,
  of what it received and of its reply.

The diff line in `logs` names what the diff is against. Here 1 path changed
since the task started in attempt 1, and attempt 2 changed none of it:

```
# review diff: .../review/implement.2/diff.patch (1 paths, 109 bytes, since task start (attempt 1, tree 65bbe9b0de43); this attempt changed 0)
```

## The reviewer and assumptions

For a task under
[assumption approval](agent-tasks.md#assumption-approval-decide-what-the-agent-assumed)
the reviewer reports assumptions as the worker does, and is told what was
assumed and decided:

- Its `pass` must carry `assumptions`, the same list as the worker's, or
  `[]`. Its entries are the decisions it finds in the change that the
  specification does not state and the worker did not report; they are
  named `r<attempt>.<n>` and need your decision like the worker's. So a
  worker that reports nothing and a reviewer that finds one assumption
  leave the task waiting for that one.
- A `pass` without a valid list is no valid verdict: the task waits for a
  person with the cause `review` and the error `review verdict invalid:
  assumptions: ...`. With a `fail` or `human` verdict a valid list is kept
  as a record that needs no decision.
- A `fail` remains a judgement about the work, not an assumption: a change
  that departs from what the specification states is failed, and nothing is
  asked of you.
- The block of facts gains two sections, which are never cut: `## assumptions the worker reported in this attempt`, with
  each identifier, decision, reason and impact, and `## operator decisions
  recorded for this task`, with every decision given so far and the answer
  of each rejection.

gogol does not tell the reviewer what to do with them; the review prompt
does, for example:

```
End your reply with one JSON object on the last line:
{"verdict": "pass" | "fail" | "human", "reason": "...", "assumptions": [...]}
The facts below list the assumptions the worker reported and the operator's
decisions for this task. Fail the attempt if the change departs from the
specification or from a recorded decision: an accepted assumption stands, a
rejected one must have been replaced by the operator's answer. In
"assumptions", list every decision in the change that the specification
does not state and the worker did not report, each as
{"decision": "...", "reason": "...", "impact": "..."}; write [] if there is
none.
```
