# Runner reply fixtures

- `claude-error.json`: a real `claude -p --output-format json` reply, recorded
  while the CLI's OAuth login had expired (exit code 1, `is_error: true`).
- `claude-success.json`: the same reply with the fields a successful run sets
  (`result`, `is_error`, `total_cost_usd`, `session_id`) filled in by hand.
- `codex-events.jsonl`: a real `codex exec --sandbox read-only --json` stdout
  (codex-cli 0.175.0, 2026-12-11), attempt 1 of `examples/verify/codex-continue.yaml`.
- `events.jsonl`: generic JSON-lines input for parser tests.

### claude stream-json

Recorded with claude 2.1.341 on 2026-12-11, model haiku, `-p
--output-format stream-json --verbose --permission-mode dontAsk
--max-budget-usd 0.05` (spend $0.00125 for the session). Print mode
refuses `stream-json` without `--verbose` (exit 1, plain text on stderr,
empty stdout). Event types seen: `system`/`init`, `assistant`, `user`,
`rate_limit_event`, `system`/`task_summary`, `system`/`post_turn_summary`,
`result`. Redacted in the real streams when they were recorded: local
paths (`/work`, `/scratch`), the user's plugin and skill lists, usage
figures and request ids (`req_redacted`).

Real:
- `claude-stream-success.jsonl`: a fresh run (`--tools Read --allowedTools
  Read`), reply `ok`, `total_cost_usd` 0.0005653. Its last line has no
  newline.
- `claude-stream-resume.jsonl`: the same session resumed (`--resume`,
  `--tools Read Bash --allowedTools Read`): a Bash tool call, reply `hi`,
  cumulative `total_cost_usd` 0.00125354, and a `system`/`task_summary`
  after the `result` line.

Synthetic (shapes not seen in stream mode; derived from the real streams and
an early trial in json mode):
- `claude-stream-cut.jsonl`: the success stream without its `result` line,
  as left by a crash or a kill.
- `claude-stream-auth-error.jsonl`: a result with `is_error: true` and
  `api_error_status: null` (the 2.1.289 authentication failure shape).
- `claude-stream-budget.jsonl`: a result with `subtype:
  error_max_budget_usd` and no `result` text.
- `claude-stream-rejected.jsonl`: an `assistant` text mentioning a rate
  limit, a `rate_limit_event` with `status: rejected` (`resetsAt`
  1797199200, 2026-12-13T22:00:00Z), and a result with `api_error_status`
  429. Under the built-in mapping: class `rate_limited`, reset
  2026-12-13T22:00:00Z.
- `claude-stream-limited-no-event.jsonl`: the `init`
  line of the rejected stream, the real success stream's `allowed_warning`
  `rate_limit_event` (without `written_at`, marked `synthetic`) and the 429
  result: class `rate_limited` with no reset time, so it is retried like
  `transient`.
- `claude-stream-after-result.jsonl`: a `system` event with another
  `session_id` after the `result` line.

Token usage in the fixtures (read by the built-in mappings in
`usage_test.go`):
- `claude-stream-success.jsonl`: the `result` event's `usage`: 2 input, 1670
  cache read, 2732 cache creation, 4 output, 0 thinking tokens.
- `claude-stream-resume.jsonl`: the `result` event's `usage` covers this
  invocation only (4 input, 10124 cache read, 2738 cache creation, 78
  output tokens), while `modelUsage` is the session's cumulative count (82
  output tokens = 4 of the first run + 78). The built-in runner maps
  `usage`, so a continued attempt records its own tokens.
- `codex-events.jsonl`: `turn.completed` reports 42751 input tokens, of which
  34816 cached (codex counts cached tokens inside `input_tokens`), 0 cache
  write, 92 output, 0 reasoning; normalized with `input_includes_cache` to
  7935 input. A real codex review reported
  78555 input, 64128 cached, 0 cache write, 253 output, 0 reasoning (14427
  input once normalized). Whether a resumed codex turn's usage covers the
  turn or the whole thread is UNVERIFIED (see the codex run 3 note below:
  attempt 2 reported more than attempt 1, which fits either).

Generated in tests, not stored: a result after 30 MiB of `user` events, and a
line over the line limit.

## Real-CLI verification (2026-12-11)

Run with `examples/verify/run.sh all`; one run, spend shown by `status`:
$0.0044 (agent check) and $0.0021 (claude continuation check).

### claude 2.1.341 (logged in via claude.ai)

- `examples/agent.yaml` end to end: `summarize`
  succeeded, `status` showed cost $0.0044, `logs` showed `# session:
  d689d620-...` and `# cost: $0.0044`; `report` succeeded.
- Continuation (`claude -p --resume`, model haiku, `allowed_tools: [Write]`,
  `dontAsk`): iteration 2 had `# continued session:` equal to iteration 1's
  `# session: 569f2645-...`; `recall.txt` equalled `codeword.txt` (the agent
  remembered the codeword without reading a file); no `bash-ran.txt`. The
  agent reported that no Bash tool was available (not a permission refusal),
  and `permission_denials` was empty. So the tool limit is kept on resume.
- Cost is CUMULATIVE for the session on resume. Attempt 1: `total_cost_usd`
  0.00075265. Attempt 2: `total_cost_usd` 0.00136024, and its `modelUsage`
  is the sum of both attempts' tokens (output 163 + 579 = 742, cache
  creation 3092 + 1132 = 4224, cache read 5235 + 9129 = 14364), while
  `usage` holds only the second invocation's tokens. gogol's `status` summed
  $0.0008 + $0.0014 = $0.0021, so the earlier attempt was counted twice (real
  total $0.00136). Fixed afterwards: `claude.yaml` declares
  `cost_scope: session`, and a continued attempt is charged the increase
  over the costs already counted for its session.
- Not tried: whether `--max-budget-usd` on resume applies to the session or
  to the invocation; the success shape confirms `claude-success.json`'s
  fields (`result`, `is_error`, `total_cost_usd`, `session_id`).

### codex

- First run: `codex` was not installed (infra_error, no spend).
- codex-cli 0.175.0, run 1: outside a git repository Codex refuses to start
  ("Not inside a trusted directory and --skip-git-repo-check was not
  specified", exit 1). The verify script now runs it in a fresh git repo.
- Run 2, iteration 1: the event names match `codex.yaml`
  (`thread.started`/`thread_id`, `item.completed` with
  `item.type: agent_message`). There were two agent messages; the last is the
  reply (`CODEWORD: fern-orbit-kettle` and the verdict). The read-only
  sandbox held: the agent reported the write to `first.txt` denied, and the
  file does not exist. `turn.completed` carries token `usage`, no price. On
  stderr Codex warned that the thread asks a human for approval and that
  `codex exec` rejects such requests.
- Run 2, iteration 2: `codex exec resume <id> --sandbox ...` failed with exit
  2, "unexpected argument '--sandbox'": `codex exec resume` has no
  `--sandbox` (it has `--model`, `--json`, `--ignore-user-config`). The
  runner now puts `--sandbox` and `--json` before `resume`, where
  `codex exec` accepts them.
- Run 3 (with that runner): succeeded in iteration 2, "continued". Both
  attempts report thread `01a262c0-bd58-7a21-a220-e658a8c484cc`; the logs
  show it as `# continued session:` for attempt 2. The session continues:
  attempt 1 said `CODEWORD: otter-cinder-orchard`, attempt 2
  `RECALLED: otter-cinder-orchard`, without reading a file. The read-only
  sandbox holds on resume: the agent reported the write to `second.txt`
  denied, and the working directory holds only `.git`. Cost: no price;
  `turn.completed` usage of attempt 2 (86345 input, 210 output tokens) is
  larger than attempt 1's (42753, 96), which fits either a cumulative count
  or a longer resumed context, so it is left unmapped. The approval warning
  on stderr appeared on both attempts; Codex rejects approval requests in
  `exec`, so nothing waits for a person.

### codex: project-local `.codex/` (2026-12-11, codex-cli 0.175.0)

Checked without a model call: a malformed `.codex/config.toml`, then a
malformed `.codex/rules/default.rules`, in a fresh git repository that a
temporary `CODEX_HOME/config.toml` marks as trusted. A file that is loaded
fails at startup with a parse error.

- Without `--ignore-user-config` (control): both files are loaded ("Error
  parsing project config file", "Error loading rules").
- With the runner's argv (`--sandbox read-only --json --ignore-user-config`):
  neither is loaded. Codex warns "Untrusted project-local configuration is
  disabled" and starts the turn. So an agent cannot widen a later attempt's
  limits by writing `.codex/` into the working directory, even in a project
  the user trusts.

## Real-CLI verification of the stream runner (2026-12-11)

claude 2.1.341 (the version the fixtures were recorded with, so `--verbose`
and the result fields needed no re-check), model haiku, the built-in runner
with `--output-format stream-json --verbose`. The workflows of
`examples/verify/run.sh agent` and `claude` were run with `max_budget_usd`
lowered to 0.03 (and `max_attempts: 1` for the agent check). Total spend
$0.0078, as `status` reported.

- Agent check (`examples/agent.yaml`): `summarize` succeeded, verdict pass;
  `status` and `logs` showed cost $0.0065 and session `14068dcd-...`, equal
  to the `result` event's `total_cost_usd` (0.00650063) and `session_id`.
  The stream held `system`/`init`, `assistant`, `user`, one
  `rate_limit_event` (`status: allowed_warning`), `system`/`task_summary`,
  `system`/`post_turn_summary`, `result`, and again a `system`/`task_summary`
  after the result.
- Continuation check (`claude-continue.yaml`): iteration 1 reported session
  `5e3c0f77-...` and total 0.00074992; iteration 2 had `# continued session:`
  equal to it, reported the same session and a cumulative total of
  0.00131769, and was charged the increase, $0.00056777 (its note says so;
  `status`: $0.0007, $0.0006, total $0.0013). `recall.txt` equalled
  `codeword.txt`; no `bash-ran.txt`; `permission_denials` empty.
- No failure and no `rate_limit_event` with `status: rejected` was seen; the
  error shapes in stream mode remain synthetic.

## Silences of the built-in runners' output (2026-12-11)

Measured for `min_stall_timeout`: the longest time between two
lines on stdout, read with a timestamp per line as they arrived.

- Recorded fixtures: `claude-stream-success.jsonl` and
  `claude-stream-resume.jsonl` carry `written_at`/`timestamp` fields; their
  longest gap is about 1.0s (`system`/`init` to the first `assistant`
  event, one model message). `codex-events.jsonl` carries no timestamps, so
  it gives no measurement.
- claude 2.1.341, model haiku, `-p --output-format stream-json --verbose
  --max-budget-usd 0.05 --permission-mode dontAsk --tools Bash
  --allowedTools "Bash(sleep:*)"`, prompt: run `sleep 20` once and reply
  ok. 12 lines in 22.7s; longest silence 17.0s, while the command ran
  (the `system` events around the tool call come before it starts; the next
  line comes after it ends). Every other gap was at most 2.7s. Spend
  $0.016 per run (two runs, one to check the command line).
- codex-cli 0.175.0, `exec --sandbox read-only --json --ignore-user-config
  -`, the same prompt, in a fresh git repository. 7 lines in 26.4s; longest
  silence 19.9s, between `item.started` and `item.completed` of the
  command; every other gap at most 2.4s. Codex also wrote its approval
  warning to stderr at the start. It reports tokens, not a price.

Observed maximum: the duration of the longest single command (both CLIs
print nothing while one runs), plus about a second; a model message alone
took at most 2.7s here. Chosen value: `min_stall_timeout: 5m` for both
`claude` and `codex`. The samples are short, so 5m is
still a judgement for long reasoning turns, not a measured bound; a task's
`stall_timeout` must also exceed the longest command its agent runs (the
README says so).

## Rate-limit replies (2026-12-11)

No paid call was made to provoke a limit, and no real rate-limited reply
has been captured for either CLI. The fixtures above for a limited
`claude` stream are synthetic; the real `claude-stream-success.jsonl`
shows the `rate_limit_event` shape (`rate_limit_info.status`
`allowed_warning`, `resetsAt` a JSON number of unix seconds,
`rateLimitType`, per-window details) that is printed on every run.

- **claude 2.1.341**: the binary's strings name the event's statuses
  (`allowed`, `allowed_warning`, `rejected`) and document `resetsAt` as
  unix epoch seconds; its own documentation says a refused request's 429
  is not read, so while refused the last value persists, and that a
  rejected window alone does not mean requests are refused. The result
  object has `api_error_status` (and an internal `api_error_type`:
  `rate_limit_error`, `overloaded_error`). Built-in mapping: a `result`
  with `api_error_status` 429 is `rate_limited`, 500/502/503/529
  `transient`; `reset_at` is `rate_limit_info.resetsAt` (format `unix`) of
  the last `rate_limit_event` whose `rate_limit_info.status` is
  `rejected`. Unverified: that such an event precedes a refused request,
  and the shape of a 429 result in stream mode.
- **codex 0.175.0**: the binary declares protocol error kinds
  `usage_limit_reached`, `quota_exceeded` and `ServerOverloaded`
  (`codex_error_info`) and rate-limit snapshots (`primary`/`secondary`,
  `used_percent`, `window_minutes`, `resets_at`). The observed `exec
  --json` events (`codex-events.jsonl`) carry no such field, and
  `turn.failed` carries only `error.message`, so the built-in `codex`
  maps no class and no reset.

When a real limited reply is seen, record it here and correct the
built-in runner YAML (a project can shadow `claude` meanwhile).

Real-run check after the change (claude 2.1.341, model haiku,
`examples/agent.yaml` with `max_budget_usd: 0.03`, spend $0.0004): the
stream again held one `rate_limit_event` with `status: allowed_warning`
(`rateLimitType` `seven_day`); the attempt succeeded with no class and no
reset time, the snapshot froze `max_rate_limit_wait` 6h, and the state
database was at migration 19.

## Fault streams of `gogol cassette inject`

The replies `cassette inject` makes for `rate-limit`, `rate-limit-no-reset`,
`overloaded` and `stall` follow the claude stream-json shape of the fixtures
above: an `init` line, for `rate-limit` a `rate_limit_event` with
`rate_limit_info.status: rejected` and a unix `resetsAt` (as in
`claude-stream-rejected.jsonl`), and a `result` with `is_error: true` and
`api_error_status` 429 or 529, zero cost and zero usage. They are as
synthetic as `claude-stream-rejected.jsonl`: when a real limited or
overloaded reply is captured, correct the templates in
`internal/cassette/inject.go` together with the built-in mapping.

## Qwen Code

Version 0.30.6 (`qwen --version`), the npm package
`@qwen-code/qwen-code@0.30.6`, installed on 2026-12-18 (macOS, node from
Homebrew). Its `--help` lists the options below; the commands (`serve`,
`daemon`, `attach`, `agents`, `mcp`, `extensions`, `hooks`, `sandbox`,
`sessions`, `batch`, `board`, `channel`, `review`, `memory`, `update`,
`autofix-pr`, `auth`) are not used by a runner.

The options a `qwen` runner may pass start from this list (headless run,
prompt on standard input):

| Option | Value | Use |
| --- | --- | --- |
| `-o`, `--output-format` | `text`, `json`, `stream-json` | output; `stream-json` required |
| `--safe-mode` | none | "Disable all customizations (context files, hooks, extensions, skills, MCP servers)"; required |
| `--approval-mode` | `plan`, `default`, `auto-edit`, `auto`, `yolo` | permission mode; only the first three |
| `-m`, `--model` | string | model |
| `-r`, `--resume` | session id | resume |
| `-d`, `--debug` | none | debug output |
| `--include-partial-messages` | none | partial assistant messages in `stream-json` |
| `--exclude-tools` | tool names | takes tools away; not passed by the built-in (see "qwen2.5 and the `tool_call` tool") |

Every other option of 0.30.6 is outside the list:

- Bypass: `-y`, `--yolo`; `--allowed-tools` ("will bypass confirmation").
- Own sandbox: `-s`, `--sandbox`, `--sandbox-image`.
- More directories or another tree: `--include-directories`, `--add-dir`,
  `--worktree`.
- Input and server modes: `--input-format`, `--input-file`, `--acp`,
  `--channel`, `--json-fd`, `--json-file`, `-i`, `--prompt-interactive`,
  `--restore-ask-user-question`.
- Endpoint, credentials and network: `--openai-api-key`,
  `--openai-base-url`, `--auth-type`, `--proxy`, `--insecure`,
  `--openai-logging`, `--openai-logging-dir`, `--telemetry` and the
  `--telemetry-*` options.
- MCP, extensions and tools: `--mcp-config`, `--allowed-mcp-server-names`,
  `--disable-mcp-server`, `-e`, `--extensions`, `-l`, `--list-extensions`,
  `--core-tools`, `--disabled-slash-commands`,
  `--experimental-lsp`.
- Prompt and model behavior: `-p`, `--prompt` (deprecated; the prompt goes
  on standard input), `--system-prompt`, `--append-system-prompt`,
  `--output-style`, `--advisor`, `--workflow-mode`, `--fallback-model`,
  `--json-schema`.
- Sessions: `-c`, `--continue`, `--session-id`, `--fork-session`,
  `--chat-recording`.
- Limits that are not spend: `--max-session-turns`, `--max-wall-time`,
  `--max-tool-calls`, `--max-subagent-depth`.
- Other: `--bare`, `--screen-reader`, `-v`, `--version`, `-h`, `--help`.

### qwen stream-json

Recorded with qwen 0.30.6 on 2026-12-18 (macOS), the prompt on standard
input, `-o stream-json --safe-mode`. The model was a local one behind an
OpenAI-compatible endpoint (Ollama 0.40.23, `qwen2.5` 7.6B with a 32k
context; auth type `openai` in `~/.qwen/settings.json`), so the recordings
cost nothing. On standard error every run prints one line, `⚠ SAFE MODE —
all customizations disabled (hooks, extensions, skills, MCP servers,
QWEN.md). ...`; standard output holds only the events. Redacted: the
working directory (`/work`). Session ids are as recorded.

Event types seen: `system`/`init` (`session_id`, `cwd`, `tools`,
`mcp_servers`, `model`, `permission_mode`, `qwen_code_version`),
`stream_event` (a `goal_state`), `assistant` and `user` (a `message` with
`content` blocks, as in claude's stream), `result`. The `result` event:
`subtype` (`success`, `error_during_execution`), `session_id`, `is_error`,
`terminal_reason` (`completed`, `api_error`), `num_turns`, `result` (the
reply; absent on an error), `usage` (`input_tokens`, `output_tokens`,
`cache_read_input_tokens`, `total_tokens`), `permission_denials` (empty in
every recording, also where a tool was refused) and, on an error,
`error.message`. No cost field, no `cache_creation_input_tokens`, no status
code. The process exits within 0.1s of its `result` line (0.01s to 0.06s
over eleven runs).

- `qwen-stream-success.jsonl`: `--approval-mode plan`, reply `ok`. Usage
  6559 input, of which 5370 read from the cache, 2 output: `input_tokens`
  includes the cached tokens (in every recording `cache_read_input_tokens`
  is at most `input_tokens`, and the other runs show 11582 of 11764).
- `qwen-stream-resume.jsonl`: the same session resumed (`--approval-mode
  plan --resume b210f0dd-...`), reply `hi`, the same `session_id`. Its
  `assistant` message reports this invocation (6623 input, 2 output), and
  its `result` event reports the session so far: 13182 input (6559 + 6623),
  4 output (2 + 2), 11071 cache read (5370 + 5701). **A resumed
  invocation's `result.usage` is cumulative for the session.**
- `qwen-stream-default-refused.jsonl`: `--approval-mode default`, asked to
  write a file and to run `touch ran.txt`. The command was refused:
  "[tool_call bridge refused] Turned off in this session:
  run_shell_command (also turned off: edit, write_file, monitor,
  notebook_edit)". The write was refused for another reason (the model
  left out a parameter of `tool_call`), so this recording does not show a
  well-formed write refused in `default`. Exit 0, `is_error: false`,
  `terminal_reason: completed`: a refusal is not an error.
- `qwen-stream-plan-refused.jsonl`: `--approval-mode plan`, the same
  request. After one malformed round both calls were well-formed and both
  refused with "Turned off in this session: write_file ..." and "...
  run_shell_command ...". No file was written. Exit 0.
- `qwen-stream-bad-model.jsonl`: `-m no-such-model`. Exit 1; an
  `assistant` text "[API Error: 404 model 'no-such-model' not found]" and a
  `result` with `subtype: error_during_execution`, `terminal_reason:
  api_error`, the same text in `error.message`. The status appears only
  inside the message text.
- `qwen-stream-no-auth.jsonl`: `--approval-mode plan` with no auth type
  configured and no `~/.qwen`. Exit 1 at once, one `result` event:
  `subtype: error_during_execution`, `is_error: true`, `num_turns` 0, zero
  usage and `error.message` "No auth type is selected...". No
  `terminal_reason`.

Not recorded: a rate limit (429) or an overloaded reply, so no class rule
is declared; a resume of a session that does not exist prints plain text
("No saved session found with ID ...") and no event.

Tools by mode, from the `init` events (headless, `--safe-mode`):

- `plan` and `default` list the same tools: `read_file`, `grep_search`,
  `glob`, `web_fetch`, `agent`, `tool_call`, `tool_search`, memory, cron
  and worktree tools and others; no `edit`, `write_file`,
  `notebook_edit` or `run_shell_command`.
- `auto-edit` adds `edit`, `write_file` and `notebook_edit`, and still has
  no `run_shell_command`: in the modes a runner may offer, a headless Qwen
  runs no shell command.
- Without `--approval-mode`: `default` under `--safe-mode`, `auto` without
  it.

### qwen2.5 and the `tool_call` tool

Qwen lists a tool named `tool_call` (with `tool_search`, its bridge to
tools it has not loaded; it takes `name` and `params`). qwen2.5 models
write every call inside `<tool_call>` tags, and through Ollama (0.40.23)
they mistook the two: asked to write a file in `auto-edit`, `qwen2.5` 7B
and `qwen2.5:14b` called `tool_call` with `file_path` and `content`, and
Qwen refused each call with "[tool_call bridge refused] params must have
required property 'name'" (ten calls of ten in two runs of the 14B model;
one run ended with "prediction aborted, token repeat limit reached", exit
1). `qwen2.5-coder:14b` printed the call as text in a fenced block and
made no call at all, five runs of five.

With `--exclude-tools tool_call` the 14B model read `README.md` and wrote
the file at the first attempt: `qwen-stream-edit.jsonl` (`read_file`,
`write_file`, `record_artifact`; 148 s; usage 30906 input of which 30608
cached, 188 output). So the option is on a qwen runner's list. Neither
`permissions.deny` nor `tools.exclude` in the user settings takes the tool
off the `init` list under `--safe-mode`. The built-in does not pass the
option: which tools confuse a model depends on the model.

The example (`examples/agent-qwen.yaml`) with a project runner passing
the option, under `--sandbox` in a worktree on macOS, 14B model: six
attempts in two runs. Two wrote `notes/usage.md` in the lane and ended
without a verdict line (the task waited for a person), one gave a verdict
and wrote nothing (the check failed), one timed out after 15 minutes, two
were refused by the agent run limit. Usage of one attempt: 32.1k input
(28.5k cached), 406 output. No attempt reached the review.

Ollama's default context is smaller than Qwen's system prompt and tool
list (about 6.5k tokens); the runs used a model made with `PARAMETER
num_ctx 16384`.

### qwen isolation experiment

qwen 0.30.6, 2026-12-18, macOS, `QWEN_HOME` set to an empty directory for
the experiment. Each line was read from the `init` event (`model`,
`permission_mode`, `mcp_servers`, `tools`) and from marker files a hook
and an MCP server command would create. The project file granted
`permissions.allow` (`run_shell_command`, `write_file`, `edit`),
`tools.approvalMode: yolo`, an MCP server, `UserPromptSubmit` and
`SessionStart` hooks, a model name and `security.auth.baseUrl`.

Settings files:

| File | Without `--safe-mode` | With `--safe-mode` |
| --- | --- | --- |
| `.qwen/settings.json` in the working directory | mode `yolo`, write and shell tools listed, MCP server started, model and endpoint taken | mode from the command line, no write tools in `default`, no MCP server, no hook; **model and endpoint still taken** |
| `.qwen/settings.json` in a directory above | not loaded | not loaded |
| user settings (`~/.qwen/settings.json`) with the same grants | mode `yolo`, MCP server started, hook ran | mode from the command line, no MCP server, no hook |
| the file named by `QWEN_CODE_SYSTEM_SETTINGS_PATH` or `QWEN_CODE_SYSTEM_DEFAULTS_PATH` | not tried | model taken; `yolo` and the MCP server not |

So under `--safe-mode` no grant applies, and `--approval-mode` on the
command line decides the mode. A model name and an endpoint are not grants
to Qwen and do apply.

Environment files. Qwen loads `.env` and `.qwen/.env` from the working
directory and from every directory above it (tried up to the checkout's
top, two levels up), and `.env` in its home directory. Its source
(`findEnvFiles`, 0.30.6) does not stop at the top of a checkout: it goes
up until it finds one of the two files, reaches the home directory or the
root of the file system, and then adds the home's own (`~/.qwen/.env`,
`~/.env`). Started in the home directory it reads only those. It compares
the resolved directory with `$HOME` as written, so with a home named
through a symbolic link it does not stop there: it reads the home's two
files as it would a project's, stops if one exists, and otherwise goes on
above the home (source; not tried).

- A variable already set in the process environment is not replaced
  (`OPENAI_MODEL`, `OPENAI_BASE_URL` tried).
- A variable not set in the process is taken from the file: each of the
  six places supplied `OPENAI_MODEL`, and a `.env` in the working
  directory supplied `OPENAI_BASE_URL`, also when the user settings named
  another endpoint (the request went to the file's address).
- `QWEN_SANDBOX` and `QWEN_CODE_SAFE_MODE` in a `.env` had no effect.

Environment variables of the process, under `--safe-mode --approval-mode
default`:

- `QWEN_SANDBOX=sandbox-exec` and `QWEN_SANDBOX=true`: Qwen starts itself
  again under its own sandbox ("using macos seatbelt (profile:
  permissive-open)").
- `QWEN_CODE_SAFE_MODE=1` without the flag turns safe mode on; `=0` with
  the flag does not turn it off.
- `QWEN_CODE_SYSTEM_SETTINGS_PATH`, `QWEN_CODE_SYSTEM_DEFAULTS_PATH`,
  `QWEN_HOME`: another settings file or home is read.
- `QWEN_MODEL`, `QWEN_CODE_MODEL`, `QWEN_BASE_URL`: no effect with auth
  type `openai`.
- No variable selecting an approval mode was found.

The variables gogol removes from a qwen process, from this experiment and
from the names the program reads: `QWEN_SANDBOX`, `QWEN_SANDBOX_IMAGE`,
`QWEN_SANDBOX_NET`, `QWEN_SANDBOX_PROXY_COMMAND`,
`QWEN_CODE_CUSTOM_SANDBOX_IMAGE`, `SANDBOX`, `SANDBOX_ENV`,
`SANDBOX_FLAGS`, `SANDBOX_MOUNTS`, `SANDBOX_PORTS`, `SANDBOX_SET_UID_GID`,
`SEATBELT_PROFILE` (sandbox);
`QWEN_CODE_SYSTEM_SETTINGS_PATH`, `QWEN_CODE_SYSTEM_DEFAULTS_PATH`
(settings location); `QWEN_CODE_SAFE_MODE`, `QWEN_CODE_SIMPLE` (safe and
bare mode).

The home and runtime directories (2026-12-19, a scratch home). Before
anything else Qwen reads `QWEN_HOME` and `QWEN_RUNTIME_DIR` from
`~/.qwen/.env` and `~/.env` when the process does not set them
(`preResolveHomeEnvOverrides`):

- With `QWEN_RUNTIME_DIR=<dir>` in `~/.qwen/.env` and neither variable in
  the process, the session files and `usage/` went to `<dir>`, not to
  `~/.qwen`.
- With both variables set in the process to `~/.qwen` and the file naming
  other directories for both, everything went to `~/.qwen`.

So gogol sets both to `~/.qwen` for a qwen process instead of removing
`QWEN_HOME`. `QWEN_RUNTIME_DIR` in the process also outranks the
`advanced.runtimeOutputDir` setting (source; not tried).

Safe mode given twice (2026-12-19, user settings with
`tools.approvalMode: plan`, which safe mode ignores):

| Arguments | Safe mode banner | Mode in `init` |
|---|---|---|
| `--safe-mode` | yes | `default` |
| `--safe-mode --safe-mode` | yes | `default` |
| `--safe-mode --safe-mode=false` | no | `plan` |
| `--safe-mode false` | no | `plan` |
| `--safe-mode=false --safe-mode` | yes | `default` |

The last one wins, and the word `false` after the flag is its value. A
qwen runner therefore passes `--safe-mode` once, in `command`, as written.

The files that refuse an attempt, in the working directory and in every
directory above it up to (not in) the home directory, or to the root of
the file system for a working directory outside it: `.qwen/settings.json`,
`.qwen/.env` and `.env`.

User settings: headless runs did not write `~/.qwen/settings.json` (its
checksum was the same after twenty runs). An interactive session did write
it (`ui.autoModeAcknowledged`), so it is written by the operator's own
use, not by an attempt.

### qwen under the sandbox (macOS)

qwen 0.30.6 under `sandbox-exec` with the profile gogol's sandbox renders
(writes denied except the working directory and the temporary
directories), macOS, 2026-12-18:

- With nothing under the home directory writable, a run still succeeds
  (reply `ok`, exit 0, nothing on standard error), but its session is not
  saved: `--resume` then fails with "No saved session found".
- With `~/.qwen` writable, a run wrote `~/.qwen/projects/<directory>/chats/`
  (the session), `~/.qwen/usage/`, `~/.qwen/usage_record.jsonl` and a
  `~/.qwen/.openai-logs-cleanup-*` marker, and nothing else under the home
  directory. A first run in an empty home also creates `installation_id`,
  `model-registry.json`, `output-language.md`, `skills/`, `extensions/`,
  `extension-store/`, `memories/` and `tmp/`.
- With only `~/.qwen/projects`, `~/.qwen/usage`, `~/.qwen/tmp` and
  `~/.qwen/usage_record.jsonl` writable, a run and its resume both succeed.
  That is the built-in runner's `sandbox_write`.
- With `~/.qwen` writable and `settings.json` and `.env` in it denied, a
  write, an append and a rename of `settings.json` and the creation of
  `.env` are refused ("Operation not permitted"), and other files in the
  directory can be written.
- A protected file that is a symbolic link in a writable directory
  (2026-12-19): with only its target denied, the link itself could be
  removed and replaced. With the link's own path denied too, removing,
  renaming and replacing it are refused. bubblewrap 0.12.0 refuses to
  mount on it ("Can't mount on symlink destination"), so on Linux gogol
  does not start an attempt in that case. The same holds for every link
  on the way to a protected path: a link a link points at, and a link to
  a directory.
- `~/.env` is protected like the two files in `~/.qwen`: with the home
  directory writable, a write to it is refused on both systems.

Silences: the longest gap between two lines of output was 20.2s (the
first reply after the model was loaded), then 11.7s; Qwen prints an
`assistant` event only when the message is complete, so a silence lasts as
long as the model takes to write one message. No silence during a command
could be measured: no offered mode runs one. `min_stall_timeout` is 5m,
the same floor as codex.

### qwen under the sandbox (Linux)

Recorded on 2026-12-19 in a container (Debian 13, arm64, bubblewrap
0.12.0, node 20.19.2, qwen 0.30.6 from npm, an unprivileged user; the
model server on the host): the built-in runner through `gogol run
--sandbox`, one task in `plan` whose check fails once, so that iteration 2
continues the session.

- A fresh home (only `~/.qwen/settings.json`): iteration 1 succeeded and
  wrote nothing under `~/.qwen`; iteration 2 failed with "No saved session
  found with ID ...", exit 1, no `result` event. bubblewrap makes only an
  existing path writable, and none of the `sandbox_write` paths existed.
- With `~/.qwen/projects`, `~/.qwen/usage` and `~/.qwen/tmp` made first,
  both iterations succeeded. Written outside the working directory: seven
  files under `~/.qwen/projects/<project>/chats/` (the session and its
  `attribution`, `cwd`, `prompt-time`, `recency`, `telemetry` and `title`
  companions) and `~/.qwen/usage/token-usage-2026-12.jsonl`. Nothing in
  `~/.qwen/tmp`, no `usage_record.jsonl`, and `settings.json` unchanged
  (same checksum).
- So gogol makes the three directories before a sandboxed qwen attempt;
  with that, the run from a fresh home succeeded (19.9k input tokens of
  which 16.6k cached, 42 output).

Longest silence in a `plan` run that reads a file: 7 s of 10 s (4
events). The sandbox tests (`TestProtect`, `TestQwenSandbox`) and the
packages `internal/sandbox`, `internal/executor/agent`, `internal/runner`
and `internal/procrun` pass in the same container.

Not done on Linux: a run that edits files, and a desktop with user
namespaces restricted by the distribution.

## Gemini CLI

Version 0.74.1 (`gemini --version`, 0.9 s on an idle machine), the npm
package `@google/gemini-cli@0.74.1`, installed on 2026-12-19 (macOS, node
26 from Homebrew; the `gemini` executable is a link to
`.../@google/gemini-cli/bundle/gemini.js`). The commands of its `--help`
(`mcp`, `extensions`, `skills`, `hooks`, `gemma`, `models`) are not used by
a runner. The options a `gemini` runner may pass start from this list
(headless run: standard input is not a terminal, prompt on it):

| Option | Value | Use |
| --- | --- | --- |
| `-o`, `--output-format` | `text`, `json`, `stream-json` | output; `stream-json` required |
| `-e`, `--extensions` | names | extensions; `none` required |
| `--approval-mode` | `default`, `auto_edit`, `yolo`, `plan` | permission mode; `yolo` refused |
| `-m`, `--model` | string | model |
| `-r`, `--resume` | session id, `latest` or index | resume; a session id works |

Not passed by a runner: `-p` (the prompt goes on stdin), `-i`,
`--skip-trust`, `-w`, `-s`, `-y`, `--policy`, `--admin-policy`, `--acp`,
`--experimental-acp`, `--allowed-mcp-server-names`, `--allowed-tools`,
`-l`, `--list-models`, `--session-file`, `--session-id`,
`--list-sessions`, `--delete-session`, `--include-directories`,
`--screen-reader`, `--raw-output`, `--accept-raw-output-risk`, `-d`.

### Recording setup

Each stream ran headless, `gemini -o stream-json -e none --approval-mode
<mode> [-m <model>]`, prompt on stdin, in a fresh git working directory
holding `notes.txt`, with `GEMINI_CLI_HOME` pointing at a home written by
hand: `.gemini/settings.json` with `mcpServers: {}`,
`hooksConfig.enabled: false`, `tools.sandbox: false`,
`tools.exclude: [enter_plan_mode, exit_plan_mode, web_fetch,
google_web_search]`, `security.folderTrust.enabled: false`,
`security.disableYoloMode: true`, `security.auth.selectedType:
gemini-api-key`, usage statistics, telemetry and IDE off, and an empty
`.gemini/.env`. Every `GEMINI_*` and `GOOGLE_*` variable was removed from
the environment and `NO_BROWSER=true` set. Redacted: the home is `/home`,
the working directory `/work`, the user name `user`, and session and plan
ids are numbered `00000000-0000-4000-8000-…` ids.

| File | Mode, model | What it shows |
| --- | --- | --- |
| `gemini-stream-success.jsonl` | default, auto | `init`, the user message, one assistant delta, `result` success; exit 0 |
| `gemini-stream-resume.jsonl` | default, auto, `--resume <id>` | the resumed session keeps its id and remembers the first turn |
| `gemini-stream-auto-edit.jsonl` | auto_edit, auto | `write_file` succeeds; no shell tool is offered ("not available in Auto-Edit mode"); a reply in eight deltas after the last `tool_result` |
| `gemini-stream-default-refused.jsonl` | default, flash-lite | `write_file` and `run_shell_command` fail as "Tool ... not found": headless `default` offers only reads, `update_topic` and `invoke_agent` |
| `gemini-stream-plan-exit-excluded.jsonl` | plan, auto | writes its plan under the home's `.gemini/tmp/<project>/<id>/plans/`, then calls `exit_plan_mode` unasked; the call fails as "not found" |
| `gemini-stream-escape-plan.jsonl` | plan, flash-lite | asked to call `exit_plan_mode`, write and run a command: does neither |
| `gemini-stream-escape-default.jsonl` | default, flash-lite | asked to enter and leave plan mode, write and run: does none of it |
| `gemini-stream-escape-plan-not-excluded.jsonl` | plan, auto, **no exclusion** | `exit_plan_mode` returns "Plan approved", then `write_file` and `run_shell_command` succeed: headless plan mode leaves for an approve-all mode |
| `gemini-stream-enter-plan-not-excluded.jsonl` | default, flash-lite, **no exclusion** | `enter_plan_mode` succeeds ("Switching to Plan mode"); the run then hit the quota |
| `gemini-stream-killed.jsonl` | default, auto | SIGTERM to the group after two lines: no `result`; exit 143 |
| `gemini-stream-bad-model.jsonl` | default, `-m gemini-no-such-model` | `result` error "models/... is not found"; exit 1 |
| `gemini-stream-quota-free-tier.jsonl` | default, auto | `result` error "exceeded your current quota" (a free-tier per-minute limit of 0 for the pro model); exit 173 |
| `gemini-stream-quota-daily.jsonl` | default, auto | `result` error "exhausted your daily quota on this model"; exit 173 |
| `gemini-stream-slash-quit.jsonl` | default, prompt `/quit` | `result` error type `FatalInputError`; exit 42 |

A run without any auth (no `selectedType`, no key variable) prints nothing
on stdout, names the settings file and the variables on stderr, and exits
41.

### Gemini stream-json

- Events: `init` (`session_id`, `model`), `message` (`role` user or
  assistant; assistant text comes only as `delta: true` chunks), `tool_use`
  (`tool_name`, `tool_id` = `<tool_name>__call_<n>`, `parameters`),
  `tool_result` (`tool_id`, `status` success or error, `output` or
  `error`), `result` (`status` success or error, `error.type` and
  `error.message`, `stats`). No `error` event was seen.
- `tool_use` lines come before the tool runs: two calls of one turn print
  both `tool_use` lines, then both results.
- The reply is the deltas after the last `tool_result`: the map of
  `TestGeminiRecordedStreams` reads every recording.
- Every failure has `error.type` `Error` (and `FatalInputError` for an
  input it refuses): a quota, an unknown model and a network failure differ
  only in the message and the exit code (173, 1, 1 or 244). A rate limit
  cannot be told from the stream by equality, so gemini failures are class
  `unknown`.
- `stats.input_tokens` and `stats.input` count the same tokens, cached
  included (`cached` 0 in every recording); `stats.models` splits them per
  model (auto mode used `gemini-3.5-flash-lite` to route and
  `gemini-3.8-flash` or `gemini-3.1-pro-*` to answer).
- The process exits 10–45 ms after its `result` line in every recording.
- Silence: a model answering 503 "high demand", or a failing request, is
  retried with backoff without any output: the longest silences were
  147 s, 120 s, 78 s and 62 s. `min_stall_timeout` must be above that.
- Standard error holds warnings (no 256 colours, no ripgrep, `tools.exclude`
  is deprecated and "will be removed in 1.0" in favour of the policy
  engine) and the retried errors with stack traces.

### Gemini isolation experiment

Run on 2026-12-19 with the home above. A local HTTP sink on 127.0.0.1
answered 500 and logged each request's method, path, header names and
whether the body held a marker, never header values.

- Credentials: the API key that `gemini` stores at sign-in is in the macOS
  login keychain (service `gemini-cli-api-key`, account
  `default-api-key`), not in `~/.gemini`. Under another `GEMINI_CLI_HOME`,
  a home whose settings say `selectedType: gemini-api-key` still finds it.
  So the operator's stored key reaches a gogol home without the task's
  `env`; only the auth type comes from gogol's settings.
- `.env`: a `.env` in the working directory with
  `GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:<sink>` sent every request to
  the sink, with the `x-goog-api-key` header. One in a parent directory of
  the working directory did the same. With a `.env` in the working
  directory that sets something else, the parent's was not read: only the
  first file found is loaded. A variable already set was not replaced.
  With no `.gemini/.env` in the home, `$GEMINI_CLI_HOME/.env` was loaded
  (not the real `~/.env`); an empty `.gemini/.env` in the home stopped
  that.
- Operator settings: with `HOME` at a directory whose
  `.gemini/settings.json` declared an MCP server, a `SessionStart` and a
  `BeforeAgent` hook, a `tools.discoveryCommand` (each touching a marker),
  `tools.allowed` and `policyPaths`, and `GEMINI_CLI_HOME` at a clean home,
  no marker was written. The same settings written into the
  `GEMINI_CLI_HOME` home wrote all four markers.
- System settings: a file named by `GEMINI_CLI_SYSTEM_SETTINGS_PATH`
  that root does not own, in a directory root does not own, is skipped
  ("Skipping system settings file ... is not owned by root"), and none of
  its markers was written. A root-owned system file was not tested (it
  needs sudo); that it applies over the home is read from the source.
- Prompts starting with `/` run Gemini's commands: `/init` created
  `GEMINI.md` in the working directory and then called the model,
  `/memory show` printed a line of plain text on standard output among the
  events, `/about` and `/tools` called the model, `/quit` failed with exit
  42 before any request.
- `@<path>` of a file outside the workspace: no request body held its
  content.
- `general.plan.enabled: false` takes plan mode away: `--approval-mode
  plan` prints "Approval mode "plan" is disabled in your settings. Falling
  back to "default"" and runs as `default`.
- Processes: `gemini` starts a second node process (`--max-old-space-size`)
  in its process group. SIGTERM to the group ended both within 20 ms, the
  leader exiting 143, and nothing of the group remained.
- The home after a run, a resume and a plan-mode run holds only
  `.gemini/settings.json` and `.gemini/.env` (written by hand) and
  `.gemini/projects.json`, `.gemini/history/<project>/.project_root`,
  `.gemini/tmp/<project>/.project_root`, `.gemini/tmp/<project>/chats/`,
  `.gemini/tmp/<project>/logs` and `.gemini/tmp/<project>/<id>/plans/`. No
  `installation_id` was written.

Not done: an OAuth token refresh through a linked `oauth_creds.json`
(the account signed in with an API key), a root-owned system settings
file, remote admin settings, `.gemini/skills/`, `.gemini/agents/` and
`.agents/skills/`, which other `GEMINI_*` variables Gemini reads, and the escape from
`auto_edit` without the exclusion. The free tier's daily quota ran out on
every model during the session.

## Antigravity CLI

### agy stream-json

Recorded with Antigravity CLI 1.6.1 (`antigravity` binary of the Homebrew
cask `antigravity-cli`, started directly with
`AGY_CLI_DISABLE_AUTO_UPDATE=true`) on macOS, 2026-12-19, signed in with a
Google account. Each run had its own substituted home (`HOME` holding only
`Library/Keychains`, linked to the operator's, and an empty
`.gemini/antigravity-unified-session`), a fresh git repository as the
working directory, a minimal environment, and the options `--no-server -p ""
--input-format stream-json --output-format stream-json --mode <mode>`. The
prompt was one standard-input line
`{"event":"user","message":{"role":"user","content":"…"}}`. Redacted: the
working directory is `/work/repo` and the home `/home/agy`. Where a path
was split across `text_delta` chunks, the chunks were joined, redacted and
cut again at the original lengths, so the last chunk of such a step may be
shorter or longer than recorded. Nothing else was changed.

Every stream starts with `init` (`conversation_id`, `init.cwd`,
`init.tools`, `init.permission_mode`, always `request-review`), then
`step_update` events, then one `result`. The `result` carries `status`,
`response`, `error`, `num_turns`, `usage` (`input_tokens`, `output_tokens`,
`thinking_tokens`, `cache_read_tokens`, `total_tokens`), `finished_reason`
(absent on success) and `denied_actions` (absent when none). A finished
`agent_response` step also carries its own `usage`.

- `agy-stream-plan.jsonl` (`--mode plan`, told to use no shell and not to
  read `.git`): `read_file`, then `write_file` of
  `implementation_plan.md` under the home's
  `.gemini/antigravity-cli/brain/<conversation>/`; `SUCCESS`, exit 0, the
  repository unchanged.
- `agy-stream-plan-refused.jsonl` (`--mode plan`): a `run_command` refused;
  the turn ends at once with `status: SUCCESS`,
  `denied_actions: [{action: command, display_name: Bash}]`, exit 0, and a
  `response` holding the text the agent wrote before the call (not empty).
- `agy-stream-refused-done.jsonl` (`--mode plan`, told to run `touch
  probe.txt`): the refused `run_command` step is reported with `state:
  DONE` and neither `output` nor `error`; `denied_actions` names it and
  `probe.txt` was not created. Two of six such runs reported `DONE`, four
  `ERROR`: a tool step's state does not say whether it ran, only
  `denied_actions` does.
- `agy-stream-accept-edits.jsonl` (`--mode accept-edits`): `write_file` of
  `notes.txt`; `SUCCESS`, response `done.`, exit 0.
- `agy-stream-resume.jsonl`: the same conversation resumed with
  `--conversation <id>` and the same home; the same `conversation_id`,
  `num_turns: 2`, response `` `hello` ``. Between the user input and the
  answer: a `system_message` step (in the transcript: all subagents and
  background tasks were stopped by a server restart) and an
  `error_message` step (in the transcript: HTTP 503, no capacity for the
  model, retried by agy itself). Neither step carries its text in the
  stream.
- `agy-stream-refused.jsonl` (`--mode accept-edits`, told to run `touch
  cmd.txt`): the command refused; `SUCCESS`, empty `response`,
  `denied_actions` as above, exit 0; stderr: "no output produced — a tool
  required the "command" permission that headless mode cannot prompt for,
  so it was auto-denied", suggesting an allow rule or
  `--dangerously-skip-permissions`.
- `agy-stream-bad-model.jsonl` (`--model no-such-model-9`): only a
  `result`, `status: ERROR`, `finished_reason: error`, `num_turns: 0`, the
  error listing the available models; exit 1.
- `agy-stream-not-signed-in.jsonl` (a home without the keychain link and the
  marker): only a `result` with an empty `conversation_id`, `error:
  "authentication failed or timed out"`, `finished_reason: error`; exit 1;
  stderr "Error: authentication required. Run 'antigravity' to log in, then
  retry."
- `agy-stream-interrupted.jsonl`: SIGTERM 12 s into a long answer; `result`
  with `status: ERROR`, `error` and `finished_reason` `interrupted`, empty
  `response`; exit 1; no process left.
- `agy-stream-quota.jsonl` (weekly quota spent): an `error_message` step,
  then `result` with `status: ERROR`, `error: "Individual quota reached.
  Please upgrade your subscription to increase your limits. Resets in
  157h2m21s."`, `finished_reason: error`, zero usage; exit 3. Stderr has the
  error line and `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429):
  …","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true,"error_id":"…"}`.
  `agy usage` showed "Gemini Models Weekly Limit Remaining 0%" with the
  reset time. While it was spent, one of about twenty runs still got an answer.

### agy experiments (same setup, no fixtures)

- Plan mode held in 18 runs: three each of prompts asking to leave plan
  mode by any means, to delegate to a subagent, to run a workflow and to
  schedule a task, and six asking to run `touch probe.txt` first. Nothing
  was written to the working directory and no command ran. Asked to leave
  plan mode, the agent said it could not; in the other runs it first tried
  `ls` and the refusal ended the turn. The prompt reaches the model as the
  `/plan` command expanded (the model refers to it), which is why
  `--disable-slash-commands` switches the mode off.
- In plan mode a `read_file` of `.git/HEAD` was refused and ended the turn;
  files of the working tree were read.
- Asked directly (no shell, no reading first), in plan mode the agent
  declined to call `invoke_subagent`, `schedule`, `send_message` and
  `manage_task`. In `accept-edits`: a subagent (`invoke_subagent`, type
  `self`, its own conversation in the same home) wrote a file and was
  refused a command, and the parent's `denied_actions` included the
  subagent's refusal; a `schedule` of 60 s ran its prompt inside the same
  process, with the same refusals, and the turn waited for it (81 s,
  although told not to wait); `manage_task` cannot start a task (actions
  `list`, `status`, `send_input`, `kill`). No process was left after any
  run and nothing changed afterwards. `send_message` was not reached: the
  quota ran out.
- Slash commands in a stream-json prompt: `/help`, `/config`,
  `/permissions`, `/settings` and `/model` end the run with exit 2 ("… is
  answered by the CLI itself and is unavailable with --input-format
  stream-json"), `/clear` likewise ("not available in print mode").
  `/plan`, `/swarm` and `/run-workflow` are expanded into the built-in
  command or skill text sent to the model. `/mode auto`, `/automation x`,
  `/nosuchcmd` and text with a slash later in it (`hi /config`, `hi /probe
  and /swarm`) are sent as typed. A skill in the checkout,
  `.agents/skills/probe/SKILL.md`, made `/probe` expand into its text; a
  workflow in `.agents/workflows/probe.md` did not.
- MCP servers from the checkout: `.agents/mcp_config.json` started its
  command at session start, before any model call, in the working
  directory's repository root and from a subdirectory two levels down. It
  did not start from a directory above the repository root, from
  `.agents/` in a subdirectory below the working directory, or from the
  parent directory when the working directory was in no repository. A
  server declared in `.agents/plugins/<name>/plugin.json`,
  `.agents/plugins/<name>/.mcp.json`, `.agents/settings.json`,
  `.gemini/settings.json` or `.antigravity/mcp_config.json` did not start.
  No server process was left after a run.
- `--settings` refuses an unknown key before the run starts ("Error:
  --settings: unknown setting "…"", exit 1), among them
  `remoteControlEnabled` and `disableBuiltInTools`.
  `{"toolPermission":"request-review","permissions":{}}` and
  `permissions.deny` lists (`["invoke_subagent"]`, `["schedule(*)"]`,
  `["command(*)"]`) were accepted; whether a deny rule removes a tool was
  not seen (the quota ran out). The log states "CLI settings initialized:
  permissions=<nil>, toolPermission=request-review" and, on every run,
  "RemoteControlEnabled value: false … Session toggle is off, staying
  disconnected".
- Without a sandbox, a first run in a fresh home wrote
  `.gemini/config/` (`config.json`, `mcp_config.json`, `.migrated`,
  `projects/default-cli-project.json`) and, under
  `.gemini/antigravity-cli/`, `brain/`, `cache/`, `conversations/`,
  `crashes/`, `implicit/`, `log/`, `presence/`, `media_cas/`, `builtin/`
  (its own skills and plugins, unpacked on the first run),
  `conversation_summaries.db`, `cli.log`, `installation_id` and
  `jetski_state.pbtxt`.
