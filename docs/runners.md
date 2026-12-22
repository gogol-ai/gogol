# Runners

A runner is a YAML file that tells gogol how to start one agent CLI and how to
read its reply. A task names it with `runner:`. Four are built in:

| Runner | Program | Mapping recorded with |
|---|---|---|
| `claude` | Claude Code, `-p --output-format stream-json --verbose` | 2.1.341 |
| `codex` | Codex, `codex exec --json` | 0.175.0 |
| `qwen` | Qwen Code, `-o stream-json --safe-mode`; see [The built-in qwen runner](#the-built-in-qwen-runner) | 0.30.6 |
| `agy` | Antigravity CLI; see [The built-in agy runner](#the-built-in-agy-runner-antigravity-cli) | 1.6.1 |

All four take the prompt on stdin, so it never appears in the process list.

## Where a runner comes from

A runner name is looked up in this order:

1. `runners/<name>.yaml` next to the workflow file;
2. `$XDG_CONFIG_HOME/gogol/runners/<name>.yaml` (default `~/.config/...`);
3. the built-ins.

The first match wins and hides the rest, so a project can replace
`claude.yaml`, for example to correct its class table.

`validate` and `run` warn about every runner taken from the project, and about
user runners that replace a built-in. Check a project runner before you run
it: an agent allowed to edit the project could have written it.

The runner definition and the prompt text are frozen into the run when it
starts; `resume` never re-reads them. A prompt file must be UTF-8 text.

## The runner file

```yaml
name: mytool                      # must match the file name
description: My agent CLI.
custom_program: true              # required for a program other than claude,
                                  # codex, qwen or agy: its flags cannot be checked
command: [mytool, run, "{@model}", "{@effort}", "{@permission_mode}", "{@tools}",
          "{@budget}", "{@resume}", --json, "{prompt}"]    # argv, no shell; each
                                  # declared option spliced exactly once
prompt_via: argv                  # argv (default), stdin or stdin_json; see below
# prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
                                  # stdin_json only
output:
  format: json                    # text | json | jsonl
  text: result                    # dotted path to the reply text (required for json/jsonl)
  session: session_id             # optional
  cost: total_cost_usd            # optional, a number in USD
  cost_scope: session             # optional: invocation (default) or session, when a
                                  # resumed run reports the whole session's cost
  error: is_error                 # optional; true or a non-empty value fails the attempt
  denials:                        # optional; list of actions refused for lack of permission
    path: permission_denials
    name: tool_name               # in each entry: the tool, and the first of
    detail: [tool_input.command]  # these paths for what it tried ("Bash: rm x")
    # fail: true                  # a reply with a refused action fails as fatal
                                  # (for a program whose refusal ends its turn)
  classes:                        # optional; first match gives the failure class
    - {path: status, equals: 429, class: rate_limited}  # equals is required; numbers
                                  # compare by value, "null" (quoted) matches null
    # - {exit_code: 75, class: transient}  # or the program's exit code, 1 to 255,
                                  # in place of path, where and equals
                                  # class: transient, rate_limited, fatal, budget, unmet
                                  # or unknown
  reset_at:                       # optional; when a rate limit resets, read only for
    path: limit.resets_at         # class rate_limited (needs a rule naming it)
    format: unix                  # unix | unix_ms | rfc3339 | seconds (after the attempt)
  # usage:                        # optional token counts, each read like cost; input and
  #   input: usage.input_tokens   # output required, cache_read, cache_write, reasoning optional
  #   cache_read: usage.cached_input_tokens
  #   output: usage.output_tokens
  #   input_includes_cache: true  # the input count contains the cache read and write
  #                               # counts (codex); gogol subtracts them
  # live_usage: ...               # optional, jsonl only: token usage while the
  #                               # program runs, for the live spend stop (below)
  # completed:                    # optional, jsonl only: the value that shows the
  #   path: status                # program finished; without it the attempt fails
  #   where: {type: result}
  #   equals: success
  # forbidden_tools:              # optional, jsonl only: tool calls that stop the
  #   path: tool_name             # program at once and fail the attempt as fatal
  #   where: {type: tool_use}
  #   names: [exit_plan_mode]
  #   id: tool_id                 # optional, with result: stop only once the
  #   result:                     # call's result shows it succeeded
  #     where: {type: tool_result, status: success}
  #     id: tool_id
options:                          # optional capabilities, spliced where {@name} is
  model: [--model, "{model}"]
  effort: [--effort, "{effort}"]
  permission_mode: [--mode, "{permission_mode}"]
  tools: [--tools, "{tools}"]     # allowed_tools, comma-separated; {tool_names}
                                  # gives bare names ("Bash(go test:*)" -> "Bash")
  budget: [--budget, "{budget}"]  # max_budget_usd
  resume: [--resume, "{session}"] # requires output.session
permission_modes: [safe, edit]    # values a task may use; required with options.permission_mode
requires: [tools]                 # optional; fields every task must set
broad_permission_modes: [edit]    # optional; modes that approve beyond tool rules
# read_only: {permission_modes: [safe], tools: [Read, Grep]}
                                  # optional; what the program cannot write with,
                                  # required for a runner that may review
# sandbox_write: [~/.mytool]      # optional; paths it must write under --sandbox
# own_sandbox: true               # optional; the program confines itself, so gogol does
                                  # not wrap it (needs options.permission_mode,
                                  # excludes sandbox_write)
progress: output                  # optional; any byte on stdout/stderr is progress,
                                  # so tasks may set stall_timeout
min_stall_timeout: 2m             # optional, needs progress, at least 10s: the
                                  # longest silence the program has in normal work
```

Rules and fields may use YAML anchors and merge keys (`<<: *rule`).

If a task sets a `model` or `effort` that its runner does not declare, the
value is not passed: `validate` warns and the attempt records a note.

### Passing the prompt

| `prompt_via` | How the prompt is passed |
|---|---|
| `argv` (default) | As the argument `{prompt}`, which `command` must hold exactly once. A prompt may not start with `-` unless `--` precedes `{prompt}`. |
| `stdin` | On standard input. `command` holds no `{prompt}`. |
| `stdin_json` | As one line of JSON on standard input, which is then closed. `command` holds no `{prompt}`. `prompt_message` is the JSON object to send; exactly one of its string values must be `"{prompt}"`, and the prompt replaces it. |

With `argv` the whole prompt is limited to 131071 bytes, and gogol keeps part
of that free for the text it may append:

- 16 KiB always, for the report on earlier attempts;
- 64 KiB more for a task with `inputs`;
- 32 KiB more for a task under assumption approval;
- 64 KiB, for the feedback, in a `followup_prompt`.

A review needs more than the limit leaves, so an `argv` runner cannot review.
Prefer `stdin` when the program supports it.

### Selecting lines of a `jsonl` reply

For `jsonl`, a field can name the lines it is read from. The keys of `where`
are dotted paths too:

<!-- not validated: part of a runner file -->
```yaml
text: {path: item.text, where: {type: item.completed, item.type: agent_message}}
```

- Each field, `reset_at` included, takes its own last matching line. A value
  may therefore come from an event other than the reply's.
- `where` values compare like `equals` in a class rule (below) and must not be
  YAML null.
- A line longer than the log cap (10 MiB) is skipped and counted in the
  attempt's notes.
- The log cap does not cut a `jsonl` reply: gogol reads it as the program
  writes it. When the log itself was cut, the last whole lines, up to 64 KiB,
  are kept as a `stream tail` artifact, which `gogol logs` shows. A `json` or
  `text` reply longer than the cap fails the attempt as `unknown`.
- A stream with no line for the text field, and no reported error or class,
  fails as `unknown` ("the stream ended without a type=result line").

**Replies printed in chunks.** For a program that never prints its reply whole,
set `join: true` on `text` (`jsonl` only, `text` only). The string values of all
matching lines are concatenated in stream order. `restart`, a condition like
`where`, empties the text at each line it matches, so the reply is what came
after the last such line. This reads the assistant's last turn:

<!-- not validated: part of a runner file -->
```yaml
text: {path: content, where: {type: message, role: assistant}, join: true,
       restart: {type: tool_result}}
```

A joined text over 4 MiB keeps its end, with an attempt note. A chunk that is
not a string makes the reply unusable.

**Streams that may be cut short.** A joined reply does not end in one event that
carries everything, so a stream that broke off could still hold a reply text.
Set `completed` to detect that: the last line matching its `where` must hold
`equals` at its `path`. A missing line, a missing value or another value fails
the attempt as `unknown`, even with exit code 0 and a reply text.

### Failure classes

A failure class says what kind of failure an attempt had; gogol uses it to
decide on a retry. The first matching rule in `output.classes` gives the class,
and a match fails the attempt even with exit code 0.

- A rule with `path`, `where` and `equals` reads the reply. Numbers compare by
  value (`1.0` matches `1`); strings, `true`, `false` and `null` (quoted)
  compare as text.
- A rule with `exit_code` (1 to 255) in their place matches when the program
  exited by itself with that code. It never matches an attempt gogol stopped (a
  timeout, a stall, a cancellation, a forbidden tool) or a program a signal
  ended. It is the only kind of rule a `format: text` runner may list.

A rule may not name a class that only gogol sets: `schema_unmet`, `violation`,
`stalled`, `anchor_failed`, `rollback_failed`, `merge_conflict`,
`merge_unverified`, `branch_moved`, `commit_missing`, `checkpoint_missing` and
`setup_failed`.

The class table of the built-in `claude` is provisional. It maps status 429 to
`rate_limited` and other overload statuses to `transient`, but the only failure
observed so far is a failed authentication, which carries no typed signal and
is `unknown`.

`reset_at` says when a rate limit resets. The built-in `claude` reads:

<!-- not validated: part of a runner file -->
```yaml
reset_at: {path: rate_limit_info.resetsAt, where: {type: rate_limit_event,
           rate_limit_info.status: rejected}, format: unix}
```

A value of the wrong type, negative or more than 365 days ahead gives no reset
time and an attempt note.

### Refused actions and forbidden tools

`denials` lists the actions the program refused for lack of permission. By
default they are recorded and decide nothing. Set `fail: true` for a program
that ends its turn when it refuses an action, often with a reply that reads as a
success: the attempt then fails as `fatal`, naming the refused actions. It is not
retried, since the task's permission mode would refuse them again.

`forbidden_tools` names tools the program must never call. On the first matching
line gogol stops the program's process group, and the attempt fails as `fatal`,
naming the tool.

- With `id` and `result` (they go together), a call only counts once it
  succeeded. The call's line records its id, read at `id`; the program is
  stopped at the line that matches `result.where` and holds that id at
  `result.id`. A call the program refused, or one to a tool it does not offer,
  then stops nothing.
- A line longer than the log cap (10 MiB) cannot be checked, so it stops the program and
  fails the attempt as `fatal` too.
- After such a stop, the error also gives the reply's own reasons, and the
  session, cost and usage are recorded. A cassette records the stop as the end
  `forbidden_tool` ([replay.md](replay.md)).

### What decides the outcome

The first of these that applies decides the outcome of an attempt. The error
keeps the reasons of every rule that applied.

1. A timeout, stall, cancellation or infrastructure error.
2. A forbidden tool, or a line that could not be checked for one. It wins over
   (1) too, once the line that stops the program was read.
3. A matching `classes` rule, so `rate_limited` keeps its wait and retry.
4. A refused action, when `denials` sets `fail: true` (`fatal`).
5. A reported error, an unusable reply or a non-zero exit.
6. `completed` not met.

### Progress and stalls

Declare `progress: output` only if the program writes while it works. A task may
set `stall_timeout` only with such a runner, and not below its
`min_stall_timeout`.

A `claude` runner may declare it only with `--output-format stream-json`: with
`json` or `text` claude prints nothing until it exits, so every attempt would
stall. A project runner that replaces `claude` and uses JSON output is valid
without `progress`; its tasks cannot use `stall_timeout`.

### Read-only modes

A runner that may [review](review.md) declares what it cannot write with:
`read_only: {permission_modes: [plan], tools: [Read, Grep]}`. The modes must be
among `permission_modes` and not broad; the tools are plain tool names.

## Live usage

`output.live_usage` says where a `jsonl` stream reports token usage while the
program runs. gogol reads it only in a run that sets `execution.live_spend_stop`
([Stopping a running attempt](cost.md#stopping-a-running-attempt)), to stop an
attempt whose spending passes its cap or the run's limit. The spending is priced
by `execution.token_prices`.

Of the built-ins only `claude` declares it. `gogol runners` shows `yes` under
`LIVE_USAGE` for a runner that does.

```yaml
name: streamer
custom_program: true
command: [streamer, "{@budget}"]
prompt_via: stdin
options:
  budget: [--max-budget-usd, "{budget}"]
output:
  format: jsonl
  text: {path: result, where: {type: result}}
  cost: {path: total_cost_usd, where: {type: result}}
  live_usage:
    where: {type: assistant}      # required: the lines that carry usage
    id: message.id                # the message a line belongs to
    model: message.model          # the model that answered
    input: message.usage.input_tokens        # required: input outside the cache
    cache_read: message.usage.cache_read_input_tokens
    cache_write: message.usage.cache_creation_input_tokens
    output: message.usage.output_tokens      # required
```

`where`, `input` and `output` are required, `format` must be `jsonl`, and unknown
keys are refused.

`output.usage` takes the reply's totals from the last matching line. Live usage
is **summed** over the matching lines instead:

- **What a line must report.** The usage of its message as known when the line
  was printed, with counts that only grow. A line with no count, or with a count
  that is not a whole number from 0 to 2^53, counts as nothing and is noted.
- **One message, several lines.** A program may print one message on several
  lines (one per content block), each with the usage known so far. With `id`,
  gogol keeps the largest value of each count per message, so a message counts
  once. A matching line without an id then counts as nothing. Without `id` every
  matching line counts on its own.
- **The model is per line.** With `model`, a message is priced as the model its
  first line names. Until a line names one, its tokens count zero and are noted.
  The task's `model` never stands in for it, because a stream may answer with
  another model (a subagent on a cheaper one). A later line that names another
  model for the same id changes nothing and is noted as a conflict. Without
  `model`, messages are priced as the task's model, as an estimate is.
- **Input outside the cache only.** `input` must not include cached tokens;
  `input_includes_cache` is refused here.

The built-in `claude` reads the `assistant` lines. In the recorded streams their
input and cache counts add up to those of the final `result` line, but output
tokens are under-reported (17 of 78 in one recording). The live figure is
therefore a lower bound.

## Listing runners

`gogol runners [--workflow FILE]` lists every runner: its source, what it hides,
whether its program is on `PATH`, its capabilities, and its read-only modes and
tools.

The `RECORDED` column names the program version a built-in's mapping was
recorded with (see the table at the top); a runner from a file shows `-`. A newer
program may print other events. A changed shape then fails attempts as
`unknown`; it is not read wrongly.

For every name the listing shows what a task would get: the definition, or the
error. The command exits 1 when:

- a runner file is invalid;
- `<name>.yaml` is a directory or a dangling link. It is listed with an error
  and still hides the built-in of the same name. A symbolic link to a runner
  file works like the file;
- a runner directory exists and cannot be listed. It is reported, and runners
  defined only there are not shown.

## The built-in qwen runner

`qwen` runs [Qwen Code](https://github.com/QwenLM/qwen-code) headless:
`qwen -o stream-json --safe-mode --approval-mode <permission_mode>`, with
`--model` and `--resume` when the task sets a model or continues a session.

What it supports:

- **Reply, session and error**, from the `result` event.
- **Token usage**, from the `result` event. On a resumed session Qwen reports the
  session's total so far, so the usage of a continued attempt counts its earlier
  invocations again in totals and estimates (never in the run budget).
- **Permission modes** `default`, `auto-edit` and `plan`; every task must set
  one. `plan` is read-only, so it may [review](review.md).
- **Progress**: any output. `stall_timeout` may not go below 5m.

What it does not support:

- **No cost.** Qwen reports none; set `execution.token_prices` and a `model` for
  an estimate ([Cost](cost.md)).
- **No tool list and no spend limit.** A task with `allowed_tools` or
  `max_budget_usd` is rejected.
- **No failure classes.** Qwen's failures carry no typed code, so they are
  `unknown` and are not retried. Rate-limit waits do not apply.
- **No shell commands.** Headless, Qwen turns its shell tool off in every mode
  gogol offers, and its file tools too in `default` and `plan`; `auto-edit` lets
  it edit files. Put commands in checks and shell tasks.
- **No live usage**, so the live spend stop never stops a qwen attempt.

### Qwen settings and environment

**Settings do not apply.** `--safe-mode` keeps the permission rules, approval
mode, MCP servers, hooks, extensions and skills of the user's and the project's
settings from applying. It also turns off `QWEN.md` context
files. A runner must pass the flag exactly once, in `command` and without a
value; one that could turn it off is not loaded.

**Files that refuse an attempt.** Even in safe mode Qwen takes a model, an
endpoint or a key from `.qwen/settings.json` in the working directory, and from
`.env` and `.qwen/.env` there and in every directory above. An agent can write
those files, so **an attempt is refused** while one of them exists there. It
fails as `fatal`, is not started and does not count against the run budget.

- The search goes up to your home directory, past the top of the checkout. Your
  home's own files (`~/.env`, `~/.qwen`) are yours and are not searched.
- For a working directory outside your home it goes up to the root of the file
  system. The same happens when `$HOME` names your home through a symbolic link,
  unless `~/.env` or `~/.qwen/.env` exists.
- So a project that keeps a `.env` in its checkout, or lies below a directory
  with one, cannot use a qwen runner there. A task in a worktree is below the
  checkout it was made from.

Qwen's endpoint and credentials come from your environment and your own home
only.

**Environment variables.** gogol changes these for a qwen process, whether
inherited or listed in the task's `env`; `validate` warns about a task that lists
one:

| Variables | What gogol does |
|---|---|
| `QWEN_SANDBOX` and its companions, `SANDBOX*`, `SEATBELT_PROFILE` (Qwen's own sandbox) | removed |
| `QWEN_CODE_SYSTEM_SETTINGS_PATH`, `QWEN_CODE_SYSTEM_DEFAULTS_PATH` (another settings file) | removed |
| `QWEN_CODE_SAFE_MODE`, `QWEN_CODE_SIMPLE` (safe and bare modes) | removed |
| `QWEN_HOME`, `QWEN_RUNTIME_DIR` | set to `~/.qwen` |

So a qwen task always uses the settings and state in `~/.qwen`. gogol adds
nothing else: a key that the task's `env` leaves out does not reach Qwen.

A runner file of your own for Qwen (`runners/qwen.yaml`, or any runner whose
program is `qwen` or `node /abs/path/qwen.js`) gets the same checks: see
[agent tasks](agent-tasks.md#checks-on-runner-files).

### Qwen with a local model

Qwen works with any server your own `~/.qwen/settings.json` or environment
names, a local one included (for example Ollama's OpenAI-compatible
endpoint). Three things to know:

- **Context.** Qwen's system prompt and tool list take about 6.5k tokens
  before the task's prompt. A model served with a smaller context fails or
  forgets its task; make one with a larger context (for Ollama, a Modelfile
  with `PARAMETER num_ctx 16384` or more).
- **The `tool_call` tool.** Qwen offers a tool named `tool_call`. qwen2.5
  models write every tool call inside `<tool_call>` tags and mistake the
  two: every write goes to that tool and is refused, so no file is ever
  written. Take the tool away with a runner of your own: copy the built-in
  ([`internal/runner/builtin/qwen.yaml`](../internal/runner/builtin/qwen.yaml)
  in the source) to `runners/qwen.yaml` next to the workflow
  and add `--exclude-tools, tool_call` after `--safe-mode`:

  <!-- not validated: part of a runner file -->
  ```yaml
  command: [qwen, -o, stream-json, --safe-mode, --exclude-tools, tool_call,
            "{@permission_mode}", "{@model}", "{@resume}"]
  ```

  `--exclude-tools` only takes tools away, so a qwen runner may pass it.
  `validate` warns that a project runner replaces the built-in.
- **Small models are unreliable workers.** One may forget to write a file,
  or its verdict line; gogol then fails the check or asks a person. Use
  [loops](agent-tasks.md#loops-redo-until-the-checks-pass) and expect
  retries, or a larger model.

## The built-in agy runner (Antigravity CLI)

`agy` runs Antigravity CLI headless. It works on macOS only and with a recorded
version only, today 1.6.1; anything else refuses the attempt as `fatal`. Keep agy
at that version: after an upgrade attempts are refused until gogol records the
new one. `gogol doctor` reports an unsupported system before a run.

This is the runner. A runner file of your own whose program is `agy` or
`antigravity` (by name or absolute path) needs no `custom_program` and gets the
same checks:

```yaml
name: agy
command: [agy, --no-server, --output-format, stream-json, --input-format, stream-json,
          -p, "", "{@permission_mode}", "{@model}", "{@effort}", "{@resume}"]
progress: output
min_stall_timeout: 5m
prompt_via: stdin_json
prompt_message: {event: user, message: {role: user, content: "{prompt}"}}
permission_modes: [plan, accept-edits]
read_only: {permission_modes: [plan]}
requires: [permission_mode]
options:
  permission_mode: [--mode, "{permission_mode}"]
  model: [--model, "{model}"]
  effort: [--effort, "{effort}"]
  resume: [--conversation, "{session}"]
output:
  format: jsonl
  text: {path: result.response, where: {event: result}}
  session: {path: result.conversation_id, where: {event: result}}
  error: {path: result.error, where: {event: result}}
  completed: {path: result.status, where: {event: result}, equals: SUCCESS}
  denials: {path: result.denied_actions, where: {event: result}, name: display_name, detail: [action], fail: true}
  usage:
    input: {path: result.usage.input_tokens, where: {event: result}}
    cache_read: {path: result.usage.cache_read_tokens, where: {event: result}}
    output: {path: result.usage.output_tokens, where: {event: result}}
    reasoning: {path: result.usage.thinking_tokens, where: {event: result}}
```

### What an agy task can do

- **Permission mode.** Required: `plan` or `accept-edits`. `auto` is refused, as
  it runs commands no one approved. Only `plan` is read-only.
- **Prompt.** It may not start with `/`, spaces aside: agy would read it as one
  of its own commands. `validate` and `run` refuse a task whose prompt,
  `followup_prompt` or review prompt does; put words before the slash. An attempt
  that would still send such a text is refused before the program starts (class
  `fatal`, counted against no limit).
- **Token usage, no cost.** Tokens come from the `result` line. Output includes
  the thinking, which is also shown as reasoning. agy reports no price.
- **No failure classes.** Failures are `unknown` and are not retried. That
  includes a spent quota, which agy reports only in its error text ("Individual
  quota reached ... Resets in ..."). The attempt fails without waiting for the
  reset, and the tasks after it fail the same way. `agy usage` shows what is left.
- **Silences.** agy writes nothing while the model composes a reply, which can
  take more than a minute.
  `stall_timeout` may not go below `5m`.

### Signing in to agy

agy uses the account you signed in with (`agy login`), which it keeps in the macOS
keychain. Without it agy fails as not signed in. These do not work under gogol:

- **An API key.** `GEMINI_API_KEY` and `GOOGLE_API_KEY` reach agy (a task with an
  `env` list must name them), but the recorded version ignored both.
- **gcloud's application default credentials**, which `AGY_ADC_AUTH` selects.
  gogol removes the variable, and the credentials file under `~/.config/gcloud`
  is not in the home agy runs with.

### Home and environment of agy

gogol runs agy with `HOME` set to a directory of its own:
`<state>/runs/<run>/homes/<task>/worker/` for the task's attempts and
`.../reviewer/` for its reviews.

- Your own `~/.gemini` is never read or changed.
- Every run, task and role has its own home. The attempts of one role share it,
  `gogol resume` included, so a conversation can be continued.
- The home links `Library/Keychains` to yours for the sign-in. Nothing else of
  yours is linked or copied.
- Commands the agent runs see that home too, so your `~/.gitconfig`, `~/.ssh` and
  tool caches are not there.
- A task's `env` cannot set another `HOME` (`validate` warns).

gogol removes every `AGY_*`, `ANTIGRAVITY_*` and `JETSKI_*` variable, inherited or
listed in the task's `env` (`validate` warns about a task that lists one): they can
name other permission grants, servers or gateways. It then sets `HOME` and
`AGY_CLI_DISABLE_AUTO_UPDATE=true`, and adds nothing else.

### When an agy attempt is refused

gogol checks these before every attempt. A refused attempt fails as `fatal`, and
the program does not start.

- **Files in the checkout that run commands.** `.agents/hooks.json`,
  `.agents/mcp_config.json`, `.agents/plugins/` or `.agents/plugins.json` in the
  working directory or a directory above it, up to the repository's root. Outside
  a repository only the working directory is checked. (An empty `.git` that an
  agent made does not count as a root.) agy runs the commands these
  files name in every permission mode. The same files in `.agent/`, `_agents/`
  and `_agent/` are refused too. Instruction files such as `GEMINI.md` are
  allowed.
- **An administrator's settings.** `/Library/Application
  Support/Antigravity/admin_settings.json`, installed for every user of the Mac.
  It can change agy's permissions, network route, MCP servers and plugins, and
  gogol cannot override it. A file there that cannot be examined refuses the
  attempt too. `gogol doctor` reports either.
- **Something unknown in agy's home.** A `hooks.json` or `mcp_config.json`, an
  unexpected symbolic link, or any path that neither gogol nor a recorded agy
  writes. The error names the path. So an agent cannot leave a hook for the next
  attempt. (agy itself creates an empty `.gemini/config/mcp_config.json`, which is
  allowed.)
- **A program gogol cannot identify.** The program must be a native executable or
  the unmodified `agy` command of the Homebrew cask. gogol refuses any other
  wrapper script, since it cannot tell what the script runs. It starts the
  `antigravity` binary directly, not the wrapper.

### Your own agy runner

- `--no-server`, `--output-format stream-json`, `--input-format stream-json` and
  `-p ""` are required in `command`, each once, with `prompt_via: stdin_json`.
- `--mode` is required. A runner may also pass `--model`, `--effort`,
  `--conversation` (or `--resume`, `-r`) and `--json-schema`.
- Any other option and any subcommand is refused; for the common ones the error
  gives the reason. In particular, use gogol's timeouts in place of
  `--print-timeout` and gogol's `--sandbox` in place of agy's.
- A runner may not set `own_sandbox`. Under `gogol run --sandbox` agy is wrapped
  by gogol's sandbox ([sandbox.md](sandbox.md)).
