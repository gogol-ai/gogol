# Console and API

`gogol serve` shows the runs of a working directory in a browser, and serves
them over HTTP to scripts and editors. You can watch a run live, read its logs
and decide tasks that wait for you.

```sh
gogol serve
```

```text
Serving /home/me/.local/state/gogol/myproject-3e3339d877ac
Open http://127.0.0.1:53817/#token=6c1e…
(the token in the URL is required; it is also in …/serve.json, readable by you only. Ctrl-C stops the server.)
```

Open the URL. Ctrl-C (or SIGTERM) stops the server, which changes nothing about
any run.

| Flag | Effect |
|---|---|
| `--addr HOST:PORT` | A loopback address: `127.0.0.1`, `::1` or `localhost`, and a port; `0` picks a free one. Default `127.0.0.1:0` |
| `--read-only` | Offer nothing that changes a run: the console shows the commands that take decisions instead |
| `--open` | Open the URL in the default browser |
| `--state-dir DIR` | The [state directory](commands.md#state-directory) to serve |

Exit status: 0 when stopped, 2 for a usage error (an address that is not
loopback, a port in use, another server on the same state directory, a
database of another schema version), 1 for any other failure.

The server itself only reads the state. A decision you take in the console is
handed to `gogol resume`, which applies it as it would from a terminal.

## What it shows

- **Runs**: every run of the state directory, newest first, with a status
  filter and the number of tasks waiting for a person. Refreshed every
  5 seconds.
- **A run**, live: what `gogol status` shows (tasks, the last attempt, checks,
  verdicts, reviews), the worktree with its branch and base commit, cost,
  tokens and run budget, and the journal, at most its last 2000 events. A
  waiting task offers the [decisions](#decisions) it accepts, and the
  `gogol resume` command for each under "or in a terminal".
- **The graph**: the run's tasks, each right of the tasks it depends on,
  coloured by its state. A dashed line leads to a task whose trigger rule is
  not `all_success`.
- **The journal check**: **Check the chain** checks the run's journal as
  `gogol journal` does, and shows the recomputed head or the first event that
  breaks the chain.
- **The report**: `gogol report` as text.
- **Logs**: the output of every attempt, followed while it runs. For the last
  attempt also the output of its checks and its review, and for the attempt
  that was probed the output of its `done_if` probe. The checks and reviews of
  earlier attempts are served by the [API](#logs). A log larger than 1 MiB
  opens at its last MiB.
- **Groups**: every [group](groups.md) of the state directory, and a group's
  status as `gogol group status` prints it: each member with its run, state,
  launches and landing, the landing intents (what a landing recorded before it
  started), and the command that goes on. Overrides, a landing outside the
  intent and an intent taken with `--no-sandbox` are marked. Groups are shown,
  not changed: copy the `gogol group` command. A member's run is in the state
  of its own directory; open it with `gogol serve` there.

The report, log and group pages show the command that prints the same thing in
a terminal.

## Notifications

**Notify me** in the header asks the browser for permission to show
notifications. While a console tab is open, the console then tells you:

- when a run starts waiting for a person: the run, the task and why it waits,
  once for each task that starts waiting;
- when a run ends: the run and its status.

A notification holds nothing a run wrote. Notifications are best effort: the
console checks the run list every 5 seconds, a closed tab notifies nothing, and
if the browser refuses the permission, the console says that notifications are
off. **Notifications on** turns them off again. The setting applies to every
open console tab of the browser.

## Decisions

A task waiting for a person shows a button for each decision it accepts:
retry, fail, approve, reject, or decide its assumptions. A button opens a form
that asks for what the decision needs (a reason, whether to accept changes to
the tree, an answer for each rejected assumption) and shows the command it
stands for:

```text
gogol resume 20260105-101500-a1b2c3 --approve review --reason 'schema change looks right' --expect-head 8aac8de7… --state-dir /home/me/.local/state/gogol/myproject-3e3339d877ac
```

**Send** starts that command. The decision is taken on the state the page
shows: if the run has moved since, `gogol resume` refuses it and changes
nothing (see
[Deciding on the state you saw](recovery.md#deciding-on-the-state-you-saw)).
While a form is open the page does not change under it: it announces a change
of the run, with a button that shows the current state.

After **Send** the console shows one of these:

| Shown | Meaning |
|---|---|
| *Decision taken* | `gogol resume` recorded the decision, with the journal event. The run goes on in that process, also when the server stops |
| *Refused* | Nothing was decided: the run moved, another process owns it, the decision does not fit, or the run was pruned. The page shows the run as it is now; decide again on what it shows |
| *Not known* | `gogol resume` ended without saying whether it took the decision, for example killed after the first of two. Some may have been taken; the page shows the run as it is now |
| *Still running* | No answer within 15 seconds; the page follows the operation until it has one |

The console never sends a decision again on its own. After a lost connection,
**Ask again** asks the server about the same operation and never starts a
second one.

The console does not offer:

- a new run budget: use `gogol resume --max-spend-usd` or `--max-agent-runs`
  in a terminal, as `gogol status` suggests, or the [API](#decisions-1);
- `gogol run`, `land`, `push`, `verify`, `prune --apply`, `worktree remove` and
  `resume --kill-orphans`: run them in a terminal;
- any decision, with `--read-only`.

## Access

**The token.** Every request to `/api/` needs the token from the URL. It is new
at every start: after a restart, open the new URL. The browser keeps it for the
tab only and never sends the part of the URL that holds it. The token also
takes decisions, so give it to no one you would not let run `gogol resume`.

**From another machine.** The server listens only on a loopback address.
Forward the port over SSH, with the same port number on both sides:

```sh
ssh -L 8765:127.0.0.1:8765 devbox 'cd ~/project && gogol serve --addr 127.0.0.1:8765'
```

Do not put the server behind a proxy that serves it under another name. It
refuses requests whose `Host` is not its own address, which keeps other web
sites from reaching it, and the token would cross a network.

**From a script.** There is one server per state directory: a second
`gogol serve` exits 2 and names the address of the first. While the server
runs, `serve.json` in the state directory (readable by you only) holds its
address, URL and token:

```sh
STATE=/home/me/.local/state/gogol/myproject-3e3339d877ac   # gogol serve prints it
TOKEN=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["token"])' "$STATE/serve.json")
ADDR=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["addr"])' "$STATE/serve.json")
curl -s -H "Authorization: Bearer $TOKEN" "http://$ADDR/api/v1/runs"
```

`serve.json`, `serve.lock` and `serve/` in the state directory belong to the
server. No other command needs them; you can remove them by hand when no server
runs and no decision you sent is still running (see [Operations](#operations)).

## API

This is version 1. Every request needs the header
`Authorization: Bearer TOKEN`. Every answer that is not a log, a report or a
stream is JSON.

| Request | Answer |
|---|---|
| `GET /api/v1/server` | `state_dir`, `version` and `read_only`: whether the server was started with `--read-only` |
| `GET /api/v1/runs[?status=S]` | what [`gogol list --json [--status S]`](commands.md#json-run-list) prints |
| `GET /api/v1/runs/{id}` | what [`gogol status {id} --json`](commands.md#json-run-status) prints |
| `GET /api/v1/runs/{id}/report` | what `gogol report {id}` prints (`text/markdown`) |
| `GET /api/v1/runs/{id}/journal[?verify=1]` | `events`, `unchained_events` and `head` of the run's journal, as stored; with `verify=1` also [checked](#journal-check) |
| `GET /api/v1/runs/{id}/graph` | the run's [task graph](#graph) |
| `GET /api/v1/runs/{id}/tasks/{task}/attempts/{n}/logs/{stream}[?offset=O&limit=L]` | bytes of a stored [log](#logs) |
| `GET /api/v1/runs/{id}/events[?after=SEQ]` | the run's [event stream](#event-stream) |
| `POST /api/v1/runs/{id}/resume` | take [decisions](#decisions-1) through `gogol resume` |
| `GET /api/v1/operations/{op}` | what became of a decision ([operations](#operations)) |
| `GET /api/v1/groups` | the [groups](#groups) of the state directory |
| `GET /api/v1/groups/{id}` | what `gogol group status {id}` shows ([groups](#groups)) |

An error is `{"schema_version": 1, "error": CODE, "message": TEXT}`:

| `error` | Status | Meaning |
|---|---|---|
| `bad_request` | 400 | an identifier, a filter or a range is not valid |
| `unauthorized` | 401 | the token is missing or wrong |
| `forbidden_host`, `forbidden_origin` | 403 | the request names another host or comes from another site |
| `run_not_found`, `group_not_found`, `log_not_found`, `operation_not_found`, `not_found` | 404 | there is no such thing |
| `log_unavailable` | 500 | the stored log cannot be read safely |
| `internal` | 500 | anything else |
| `too_many_streams` | 503 | 32 event streams are open already |

[Decisions](#decisions-1) have further codes.

### Journal check

`GET /api/v1/runs/{id}/journal?verify=1` adds `verification`, the result of
checking the journal as `gogol journal` does:

| Field | Meaning |
|---|---|
| `verified` | the chain verifies |
| `unchained` | no event is chained, so there is nothing to check |
| `events`, `before_chaining`, `seal_seq` | the number of events, how many of them are not chained, and then the first chained one |
| `head` | the recomputed head; empty when the chain breaks |
| `break` | the first event that breaks the chain: `seq`, `type`, `task_id`, `kind` (`content`, `link`, `gap`, `malformed`), `detail`, and `text`, the line `gogol journal` prints after `broken at` |

```sh
curl -s -H "Authorization: Bearer $TOKEN" "http://$ADDR/api/v1/runs/$RUN/journal?verify=1"
```

The check alone does not find a journal that was rewritten as a whole. Save the
head outside the state directory and compare it with `gogol journal RUN
--expect-head HASH` (see
[Journal integrity](verification.md#journal-integrity-save-the-head)).

### Graph

`GET /api/v1/runs/{id}/graph` is the graph of the workflow the run was started
with, in the order `gogol graph` prints it: `workflow`, `max_parallel`, and
`tasks`, each with `id`, `depends_on`, `trigger` (its trigger rule) and
`always_run` when set.

### Groups

`GET /api/v1/groups` lists `groups`, as `gogol group list` does. Each has
`group_id`, `name`, `status`, `landing`, `members` (how many) and `started_at`.

`GET /api/v1/groups/{id}` is what `gogol group status` prints, as JSON:

| Field | Meaning |
|---|---|
| `status`, `landing` | the group's verdict and the state of its landing |
| `file`, `file_sha256` | the group file |
| `members` | each with `id`, `dir`, `status` as the command prints it, `run_id`, `run_status` in the member's own state, `recorded`, `launches` and `landed` |
| `intents` | the landing intents |
| `next` | the command that goes on |
| `journal` | the group's journal, checked, with its head |

No endpoint changes a group.

### Logs

`{stream}` is one of:

- `stdout`, `stderr`: the attempt;
- `check/<name>/stdout`, `check/<name>/stderr`: one of its checks;
- `review/stdout`, `review/stderr`: its review;
- `probe/stdout`, `probe/stderr`: its `done_if` probe.

`offset` is any non-negative integer (default 0), `limit` is 1 to 1048576
bytes (default 65536). The bytes are sent as stored, with these headers:

| Header | Meaning |
|---|---|
| `X-Gogol-Size` | the log's size now |
| `X-Gogol-Truncated` | `true` when the log was cut at its size limit |
| `X-Gogol-Attempt` | `running` or `finished`; always `finished` for a check, review or probe |

To follow a log, ask again from where the last answer ended until the attempt
is `finished`. An offset at or past the end returns no bytes and the current
size. A log that is not a regular file inside the run's directory is refused
with `log_unavailable`.

```sh
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://$ADDR/api/v1/runs/$RUN/tasks/build/attempts/1/logs/stdout?offset=0&limit=65536"
```

### Event stream

`GET /api/v1/runs/{id}/events` answers `text/event-stream`:

1. `event: status` with the run's status object, at once;
2. `event: journal` for every event of the run after `after` (or the
   `Last-Event-ID` header), in order. `id:` is its sequence number, and the
   data is `{"seq", "type", "task_id", "at", "payload", "hash"}`;
3. `event: status` again whenever the status changes. A gogol process that
   dies is noticed within about 2 seconds. Status messages have no `id:`;
4. `: keep-alive` every 15 seconds.

```sh
curl -sN -H "Authorization: Bearer $TOKEN" "http://$ADDR/api/v1/runs/$RUN/events?after=0"
```

To continue after a broken connection, reconnect with the last `id:` you
received; nothing is repeated or skipped. A run's sequence numbers increase but
are not consecutive, since all runs of the state directory share them. A client
that does not read for 10 seconds is disconnected, and at most 32 streams are
served at once.

### Decisions

`POST /api/v1/runs/{id}/resume` starts `gogol resume` with the decisions of its
JSON body:

```sh
HEAD=$(curl -s -H "Authorization: Bearer $TOKEN" "http://$ADDR/api/v1/runs/$RUN" |
  python3 -c 'import json,sys; print(json.load(sys.stdin)["journal"]["head"])')
curl -s -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $(uuidgen)" \
  -H 'Content-Type: application/json' \
  -d "{\"expected_journal_head\":\"$HEAD\",\"approve\":[\"review\"],\"reason\":\"looked at it\"}" \
  "http://$ADDR/api/v1/runs/$RUN/resume"
```

The body, at most 64 KiB, takes only these keys, each at most once:

| Key | `gogol resume` |
|---|---|
| `expected_journal_head` | `--expect-head`: required, the 64-digit `journal.head` of the status the decision was taken on |
| `retry`, `fail`, `approve`, `reject` | lists of task ids: `--retry`, `--fail`, `--approve`, `--reject` |
| `accept_changes` | list of task ids: `--accept-changes` |
| `reason` | `--reason` (UTF-8, at most 4 KiB) |
| `assumption_decisions` | list of `{"task", "attempt", "decisions": [{"id", "decision", "answer"}]}`: `--assumption-decisions` (each answer at most 4 KiB) |
| `max_spend_usd`, `max_agent_runs` | `--max-spend-usd`, `--max-agent-runs` |

At least one decision is required; `accept_changes` alone is not one. A list
holds at most 256 ids. `kill_orphans` is refused: stop processes from a
terminal.

The server answers within 15 seconds. `gogol resume` keeps running after that,
also when the server stops.

| Outcome | Status | `error` |
|---|---|---|
| decision taken | 202 | — (`decision_state: accepted`, `journal_seq`, `journal_head`) |
| no answer yet | 202 | — (`decision_state: pending`: follow the operation) |
| the run moved since `expected_journal_head` | 409 | `stale_state` |
| another process owns the run | 409 | `run_owned` |
| the decision does not fit, or the run was pruned | 409 | `resume_refused` |
| no such run | 404 | `run_not_found` |
| refused for another reason | 500 | `resume_failed` |
| ended without saying | 500 | `resume_outcome_unknown` (`decision_state: unknown`) |
| a body or header that is not valid | 400 | `bad_request`, `idempotency_key_required` |
| the same key with another request | 409 | `idempotency_conflict` |
| the server runs with `--read-only` | 403 | `read_only` |

A refusal means that no decision was taken; with `stale_state` and `run_owned`
nothing was written either. After a refusal or an unknown outcome, read the run
again and decide on what it shows. Once `gogol resume` was started, every
answer, errors included, is an [operation](#operations), so you always learn
which operation you caused.

**Idempotency.** The `Idempotency-Key` header is required: 1 to 128 printable
ASCII characters, new for every decision. A request repeated with the same key,
body and run answers from the operation it started and starts nothing. The same
key with anything else is refused with `idempotency_conflict`. A key is
remembered as long as its operation is kept, at least 7 days after
`gogol resume` ended. After that the same key is a new request, which is still
refused if the run moved.

### Operations

`GET /api/v1/operations/{op}` reports a decision that was started, or answers
404 `operation_not_found` when it does not exist or was removed:

| Field | Meaning |
|---|---|
| `operation`, `run_id`, `args` | what was started |
| `decision_state` | `pending` (no answer, still running), `accepted`, `refused` (with `refusal_reason`), `unknown` (ended, or cannot be found, without saying) |
| `journal_seq`, `journal_head` | when accepted, the event of the last decision taken; when refused, the run's head then |
| `process_state` | `running`, `exited` (with `exit_code`), `unknown` (the server stopped around the launch, or the process is gone without a recorded exit) |
| `output_tail` | the last 4 KiB of the command's output |
| `created_at` | when the request was stored |

A decision can be taken and the run can still fail afterwards: an accepted
operation may have `exit_code` 1.

Operations are kept in `serve/ops/` of the state directory. A starting server
removes those whose process exited more than 7 days ago. An operation whose
process state is `unknown` is kept and never started again, since its process
may still run. Remove such a directory by hand only when no process owns the
run (`gogol status RUN --json` shows `"orchestrator_active": false`, or the run
is not `running`).

## When the state is of another version

The server never upgrades the database. If a newer gogol made it, use that
gogol. If an older one did, run any command of this version once (for example
`gogol list`) to upgrade it, then start the server again.
