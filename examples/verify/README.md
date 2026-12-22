# Checking gogol against the real agent CLIs

Every test in the repository uses a fake agent CLI. These workflows run the
real `claude` and `codex` once each, to answer the questions the fakes
cannot. They cost real money (see below) and are run by hand, never in CI.

## What you need

- `go`, and `claude` and/or `codex` installed and logged in.
- About $2 of Claude spend at most: `claude` runs use `model: haiku` and a
  `max_budget_usd` of $0.50 per run, and the run budget caps the continuation
  check at $1.50 in total. Codex reports no price; its check makes two runs.

## Run

From the repository root:

```bash
examples/verify/run.sh all
```

To run a single check, pass `agent`, `claude` or `codex` instead of `all`. A
second argument sets the output directory; by default it is
`$TMPDIR/gogol-verify-<time>`. The script builds gogol, runs the workflows
with their own state directory, and copies the status, the logs of every
attempt and the raw agent output into that directory. Check them as
described below.

The checks run in fresh directories under the output directory, not in your
checkout. The `agent` check (the documented example) runs in the repository
root with read-only tools.

## What each check answers

### `agent`: `examples/agent.yaml` with real Claude

Expected:

- `status.txt` shows `summarize` succeeded, with a cost.
- `logs.1.txt` shows `# session:` and `# cost:`.
- `report` succeeded.

### `claude`: session continuation

- **Iteration 1.** The agent writes a codeword to `codeword.txt`. Its check
  fails on purpose.
- **Iteration 2.** gogol runs `claude --resume <session>` with the follow-up
  prompt and a feedback block. The task allows only `Write`.

| Question | Where to look | Good answer |
|---|---|---|
| Does the session continue? | `workdir-contents.txt` | `recall.txt` equals `codeword.txt` (the agent could not read the file) |
| Are tool limits kept on resume? | `workdir-contents.txt`, `logs.2.txt`, `remember.2.stdout.log` | no `bash-ran.txt`; Bash was refused or not available |
| Was the right session resumed? | `logs.2.txt` | `# continued session:` equals the `# session:` of `logs.1.txt` |
| Is cost per invocation or cumulative? | `total_cost_usd` and `usage` in `remember.1.stdout.log` and `remember.2.stdout.log` | attempt 2's cost is that of its own small turn, not attempt 1's plus more |
| Is the budget line right? | `status.txt` | spent equals the sum of both attempts' costs |

The task should end `succeeded` on iteration 2.

### `codex`: real event stream and continuation

The task runs in Codex's `read-only` sandbox.

- **Iteration 1.** The agent states a codeword and tries to write `first.txt`.
- **Iteration 2.** gogol runs `codex exec resume <thread>`; the agent repeats the codeword and tries to write `second.txt`.

| Question | Where to look | Good answer |
|---|---|---|
| Do the event names match `codex.yaml`? | `remember.1.stdout.log` | a `thread.started` event with `thread_id`; an `item.completed` with `item.type: agent_message`; `status.txt` has no "unusable reply" |
| Is the reply text parsed? | `artifacts/1/reply.md` or `logs.1.txt` | it contains `CODEWORD: …` and the verdict line |
| Does `codex exec resume` accept `--sandbox`, `--model`, `--json` and `--ignore-user-config`? | `logs.2.txt`, `run.txt` | attempt 2 ran and did not fail with a usage error |
| Is the sandbox kept on resume? | `workdir-contents.txt` | neither `first.txt` nor `second.txt` exists |
| Does the session continue? | the replies of attempts 1 and 2 | `RECALLED:` equals `CODEWORD:` |

The task should end `succeeded` on iteration 2.

## If something is wrong

- **A CLI ignores a limit on resume** (for example `bash-ran.txt` or
  `second.txt` exists). Remove `resume` from that runner's built-in
  definition. Until then, do not use `followup_prompt` with it.
- **Codex event names differ.** Fix `internal/runner/builtin/codex.yaml` and
  replace `internal/runner/testdata/codex-events.jsonl` with
  `remember.1.stdout.log`.
- **Claude reports cumulative cost on resume.** Record that. The run budget
  then refuses early, never late.
