# Cost: token usage and run budget

gogol records what each agent attempt and review used, can estimate a price for
CLIs that report none, and can limit what a whole run may spend.

| To | Set |
|---|---|
| cap one agent run | `max_budget_usd` on the task, enforced by the agent CLI |
| cap the whole run | [`execution.max_spend_usd`, `execution.max_agent_runs`](#run-budget-limit-what-a-whole-run-may-spend) |
| stop a running agent that overspends | [`execution.live_spend_stop`](#stopping-a-running-attempt) |
| see an estimated price | [`execution.token_prices`](#token-usage-and-estimated-cost) |

## Token usage and estimated cost

Of the built-in runners `claude` reports a cost and token counts; `codex`, `qwen`
and `agy` report token counts only. gogol records them per attempt and per
review, as:

- *input*: tokens neither read from nor written to a cache;
- *cache read* and *cache write*;
- *output*;
- *reasoning*: for information only. `claude`, `codex` and `agy` count it inside
  output; `qwen` does not report it.

Usage is unknown for a reply without it and for a runner without `output.usage`.

`status` sums usage in a `Tokens:` line; `logs` shows it per attempt and review:

```
TASK       STATE      ATTEMPTS  COST          DETAIL
implement  succeeded  1/3       $0.50+~$0.03  verdict pass (ok), review pass (codex gpt-x)

Cost:     ~$0.53 (includes estimated costs, marked ~, from execution.token_prices)
Tokens:   274.9k in (234.4k cached, 26.1k cache write) / 6.9k out
```

Here a `claude` worker reported $0.50 (and 196.4k tokens in, 6.7k out). Its
`codex` reviewer reported 78.6k in, of which 64.1k cached, and 253 out, with no
price. `gogol logs <run> implement` shows for the review:

```
# review cost: ~$0.03 (estimated from execution.token_prices, model gpt-x; not reported by the runner)
# review usage: 78.6k in (64.1k cached) / 253 out
```

How to read these lines:

- "in" counts every input token, cached included. Counts below 1000 are exact,
  then `k`/`M`.
- `~` marks an estimated cost.
- `≥` marks a lower bound. The total cost has it when some cost was neither
  reported nor estimated (`≥ $0.53 (some attempts or reviews did not report a
  cost, shown as -; ...)`). `Tokens:` has it when an agent run left a count
  unknown (`Tokens: ≥1.0k in / 800 out`).
- `Tokens:` ends with `; 1 agent run reported no usage` when some did not.

### Estimating a cost

gogol has no price list of its own. To see a dollar figure for a CLI that reports
none, state your provider's prices in the workflow:

```yaml
execution:
  token_prices:            # USD per million tokens, from your provider's price list
    gpt-x: {input: 1.25, cache_read: 0.125, output: 10}   # cache_write optional too
tasks:
  - id: implement
    executor: agent
    runner: codex
    model: gpt-x           # the exact name in token_prices
    prompt: prompts/implement.md
    permission_mode: workspace-write
```

- **When.** An attempt or review gets an estimate when all of these hold:
  - it reported no cost (a reported cost always wins, zero included);
  - its input and output counts are known;
  - it sets a `model` that its runner can pass and `token_prices` lists.
- **How.** Each count times its price per million, summed and **rounded up** to a
  whole micro-USD. An unknown cache count counts as zero. A known count above zero
  of a kind without a price gives no estimate rather than a low one. Reasoning is
  not priced on its own.
- **Exact model name.** `model: haiku` and `claude-haiku-5-5` are different
  entries. Without `model` the CLI runs its default model, which gogol does not
  know, so there is no estimate.
- **Warnings.** When `token_prices` is set, `validate` warns about a task without
  `model`, a model without an entry or one the runner cannot pass, and a
  `cache_read` price above the `input` price.
- **Prices** are numbers (not quoted) from 0 to 1000 with at most 6 decimals.
  `input` and `output` are required.
- **Frozen.** Prices are stored with the run when it starts. Editing the workflow
  file later changes neither its prices nor a stored estimate; `resume` uses the
  stored prices.
- **Kept apart from reported costs.** The journal has it as `cost_estimate_usd` and
  `review_cost_estimate_usd`, not in `cost_usd`, and the run budget never uses it.
  An estimate is only as good as your prices.

**Continued sessions may count twice.** On a resumed session `qwen` reports the
session's total so far, so the usage and estimate of a continued attempt count its
earlier invocations again. Do not rely on the totals of continued `codex`
attempts either.

## Run budget: limit what a whole run may spend

`max_budget_usd` caps one agent run. A loop (`max_iterations` ×
`max_attempts`), operator retries and several agent tasks multiply it, so
the workflow can also cap the whole run:

```yaml
execution:
  max_spend_usd: 20      # total agent spend of the run, USD, at most 2 decimals
  max_agent_runs: 30     # total agent runs, reviews included, 1 to 10000
tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md
    permission_mode: acceptEdits
    allowed_tools: [Edit, Write]
    max_budget_usd: 2    # required on every agent task under max_spend_usd
    max_iterations: 5
    checks:              # a loop needs a check (or a declared result) to end on
      - {name: tests, command: go test ./...}
```

Either limit may be set alone. Shell tasks are not counted.

Under `max_spend_usd` every agent task, and every review, needs its own
`max_budget_usd`; a task's cap and its review's together may not exceed the
limit. Only a runner that can pass the cap to its CLI can be used: of the
built-ins that is `claude`. For `codex`, `qwen` and `agy` use `max_agent_runs`.

### How the budget is counted

- **Reservation.** gogol checks the budget before every agent attempt: a first
  attempt, a retry, a new iteration, an automatic retry after a crash or an
  operator's `--retry`. The attempt starts only if
  - *spent + reserved + the attempt's cap ≤ `max_spend_usd`*, and
  - the agent runs started so far, plus those of the attempt, are within
    `max_agent_runs`.

  *Spent* is the cost of finished attempts, *reserved* the caps of attempts still
  running.
- **A reviewed task counts double.** Its attempt reserves the task's and the
  review's `max_budget_usd` and counts as two agent runs. The second is given back
  if no review ran.
- **An unknown cost is never zero.** An attempt that reported no cost, or a
  negative one (noted in its log), or was interrupted by a crash, counts as its
  cap. `status` then prefixes the spent figure with `≥`. An estimated cost does
  not change that: the attempt still counts as its cap.
- **A cost above the cap** counts as reported. One too large to count is counted
  as the largest amount, which refuses every later start.
- **An agent that did not start costs nothing.** An attempt whose program is known
  not to have started (gogol stopped before it did, or its lane's
  [setup](worktrees.md#preparing-a-checkout) did not succeed) counts as no agent
  run and no spend. While a lane is in its setup, a task that does not fit waits
  for it instead of failing.
- **A rate-limited attempt** after which gogol waits for the reset does not count
  as an agent run; its cost does count.
- **A continued session** whose runner reports the session's total (`cost_scope:
  session`, as `claude` does) is charged the increase. When the increase cannot
  be known safely the total is charged, which errs early.

`status` and the end of `run` show the budget of a run with limits:

```
Budget:   ≥ 12.40 spent + 2.00 reserved of 20.00 · agent runs 8/30
```

The run stays within its budget as long as each agent CLI honours its own cap. If
one overshoots, the real cost is counted, so later attempts see it and the run can
exceed the limit by at most that overshoot. gogol does not stop an attempt that is running unless you set `execution.live_spend_stop`
([below](#stopping-a-running-attempt)).

### When the next attempt does not fit

It does not start. Its task fails with class `budget` and its dependents are
blocked; shell tasks and agent attempts that still fit go on. Parallel attempts
reserve their full caps, so a task may be refused because others are running, even
if they end up costing less.

`status` shows the numbers of the refusal and the command to continue with more:

```bash
gogol resume <run> --max-spend-usd 40 --max-agent-runs 50 --retry <task>
```

- Give either limit or both. They replace the workflow's for the rest of the run
  and are stored with it, so a later resume keeps them.
- Raising a limit alone does not run a refused task: name it with `--retry`.
- A limit below what the run has already used is refused and nothing changes. So
  is `--max-spend-usd` when an agent task or review has no `max_budget_usd`, or
  when a task's caps exceed the new limit.

## Stopping a running attempt

The budget above only decides whether an attempt starts; keeping a running agent
to its `max_budget_usd` is up to its CLI. With `live_spend_stop` gogol watches the
spending of running attempts itself and stops one that goes over:

```yaml
execution:
  live_spend_stop: true            # needs token_prices
  max_spend_usd: 20                # optional: the run's limit
  token_prices:                    # USD per million tokens, from your provider's
    m-large: {input: 3, cache_read: 0.3, cache_write: 3.75, output: 15}   # price list,
    m-small: {input: 1, cache_read: 0.1, cache_write: 1.25, output: 5}    # for every name the stream prints
tasks:
  - id: implement
    executor: agent
    runner: claude
    prompt: prompts/implement.md
    permission_mode: acceptEdits
    allowed_tools: [Edit, Write]
    max_budget_usd: 2
```

### When an attempt is stopped

- **What is metered.** An agent attempt or review whose runner declares
  [`output.live_usage`](runners.md#live-usage) (of the built-ins, only `claude`)
  and to which a limit applies: its own `max_budget_usd` or the run's
  `max_spend_usd`. `validate` warns about every task and review that cannot be
  metered, and says why. Shell tasks are never stopped.
- **The live estimate.** After every usage line of the stream gogol prices the
  tokens so far with `token_prices`, by the model each message names.
- **Two limits.** An attempt is stopped when its live estimate passes its
  `max_budget_usd`, or when the run passes `max_spend_usd`. The run's figure is
  what it spent, plus the measured excess (below), plus the live estimates of all
  running attempts.
- **Who is stopped.** Only the attempt whose line crossed the limit; the others are
  looked at on their own next lines. The program gets SIGTERM and, after the
  task's `kill_grace`, SIGKILL.

**Price the names the stream prints.** A task that says `model: sonnet` gets a
stream that names the full model, and a subagent may answer with another one.
Tokens of a model or of a kind without a price count zero. `status` and `logs`
then warn, whether or not the attempt was stopped (`Warning: the live spend stop
did not cover all spending`). They also warn when lines could not be read or no
usage was read at all.

### How exact it is

- **A stop at a cap comes late, not early.** The estimate is a lower bound: it
  counts only what the stream reported and what has a price. The stop comes on a
  usage line, after the spending that line reports; how late is not promised.
  `claude` reports its output tokens late (17 of 78 in one recorded run, while
  input and cache counts were exact), so its attempts can go past their cap by the
  output not yet reported.
- **A stop at the run's limit can come early.** The spent figure counts an attempt
  of unknown cost at its cap: one that timed out after spending 0.20 of a 10.00
  cap counts 10.00. The stop's record shows what the sum was made of.

### After a stop

A stopped attempt fails with class `budget` and is not retried. Nothing is read
from its partial reply: it counts as its `max_budget_usd`, and `Budget:` gets its
`≥`. A stopped reviewer leaves its task `needs_human`. `status` shows the stop, and
`logs` the limit, the estimate and what the attempt counts:

```
failed (budget): stopped by gogol: its live estimate 2.10 passed its max_budget_usd 1.00 (gogol's estimate ...)
```

To continue:

- **After a stop at the run's limit:** `gogol resume <run> --max-spend-usd <amount>
  --retry <task>`; `status` prints the amount.
- **After a stop at a task's cap:** `gogol resume <run> --retry <task>` runs the
  task again **under the same cap and prices**, since a run keeps the workflow it
  started with. A different cap or other prices take a new run.

**The measured excess.** When an attempt ends without a reported cost and its last
live estimate is above its cap, the difference is the measured excess. It survives
`resume` and is added to the check before every later start: an attempt starts
only if spent + reserved + excess + its cap fit the limit. A start refused for it
says so (`... and 1.10 measured above the caps counted for earlier agent runs
(gogol's estimate)`), and `status` prints a limit that covers it. An attempt due
while another is still being stopped (for up to that one's `kill_grace`) may start
before the other's excess is known.

A replay never meters; it replays a recorded stop as recorded
([replay.md](replay.md#replaying-a-run)).
