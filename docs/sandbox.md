# Sandbox: agents cannot write what gogol trusts

By default an agent runs with your privileges and can write anywhere you can,
including gogol's state directory, where the database, the logs and the
captured copies of task outputs are. With a sandbox the operating system
refuses those writes, and keeps the agent from reading common credential files:

<!-- with files: prompts/do.md -->
```yaml
version: v1
name: sandboxed
execution:
  sandbox: true             # or: gogol run --sandbox wf.yaml
  sandbox_write:            # optional: more places agents may write
    - ~/Library/Caches/go-build
  sandbox_deny_read:        # optional: more paths agents may not read
    - ~/vault
  sandbox_allow_read:       # optional: entries of the built-in list agents may read
    - ~/.aws
tasks:
  - {id: implement, executor: agent, runner: claude, prompt: prompts/do.md,
     permission_mode: acceptEdits, allowed_tools: [Edit, Write]}
```

`--sandbox` and `--no-sandbox` override `execution.sandbox`; both together is a
usage error. The effective setting is stored with the run, so `resume` keeps
it. `run` and `status` print a `Sandbox:` line, and each attempt's `notes.txt`
says whether the agent was wrapped and what it could not read.

`run` and `doctor` warn when agents run unconfined and nobody chose that:
`execution.sandbox: false` or `--no-sandbox` says that you did.

## What it confines

The sandbox confines the **writes** of each agent task's program and everything
it starts, and keeps them from the [denied paths](#denied-paths). It uses Seatbelt (`sandbox-exec`) on macOS and bubblewrap (`bwrap`,
which needs unprivileged user namespaces) on Linux.

It does not confine:

- **Other reads, the network and signals to other processes.** An agent can
  still read the rest of your files and use the network. The sandbox guards what
  survives the attempt, and credentials an agent has no use for; it is not a way
  to run code you do not trust.
- **Shell tasks and checks.** They are your own commands. (`gogol verify` and the
  gate of `land --squash|--merge` do re-run checks under the sandbox;
  `--no-sandbox` turns that off for one invocation and is recorded, see
  [Verifying a run](verification.md#verifying-a-run).)
- **A runner with `own_sandbox`**, such as the built-in `codex`: it confines
  itself (see [Runners](#runners)).

## Where agents may write

- the working directory (the run's worktree, if it has one), except in a review,
  where it is read-only;
- scratch space: `/tmp`, `/var/tmp`, your temporary directory and, on macOS, the
  per-user cache directory next to it;
- the task's notes directory (`GOGOL_ARTIFACT_DIR`), except in a review;
- the paths in `execution.sandbox_write` and in the runner's `sandbox_write`;
- what git needs to commit in the working directory (below).

Everything else is refused. The state directory is refused even when it is
inside one of those places; the only exception is what gogol itself opens in the
home of an [agy](#agy) attempt.

On Linux only a path that exists can be made writable: a `sandbox_write` path
that does not exist when the attempt starts is skipped.

Tools that write caches outside the working directory (`go build`, package
managers) need those directories in `sandbox_write`, or an `env` that points
their caches into the working directory.

### Git

Git's `hooks`, `config` and `config.worktree` stay read-only, because your next
`git` command would run, outside the sandbox, what an agent put there. Which
branches an agent can move depends on the checkout:

- **In a worktree**, only the checked-out branch. On Linux there is a gap for
  branches in the same directory of refs, for a run's `gogol/<run>` the other
  `gogol/` branches: one that git has packed (`git gc` does that), or that was
  made or moved after the attempt started, is not protected.
- **In a plain checkout**, every branch.

On Linux only something that exists can be kept read-only. So before a
sandboxed attempt gogol creates what is missing of these git paths, and of a
runner's [protected files](#qwen) in a directory the agent may write: an empty
directory, an empty file, or `{}` for a `.json` file. It leaves them there.

## Denied paths

A sandboxed agent, worker or reviewer, can neither read nor write these paths,
nor anything below them:

`~/.ssh`, `~/.aws`, `~/.azure`, `~/.config/gcloud`, `~/.config/gh`,
`~/.config/glab-cli`, `~/.kube`, `~/.gnupg`, `~/.netrc`, `~/.git-credentials`,
`~/.config/git/credentials`

`execution.sandbox_deny_read` adds paths, absolute or starting with `~/`.
`execution.sandbox_allow_read` takes an entry off the built-in list, written
exactly as above; a path inside an entry (`~/.ssh/config`) cannot be allowed
alone. Neither setting has an effect without the sandbox.

**When you need `sandbox_allow_read`.** An agent CLI that signs in with a cloud
provider's credentials (`claude` through Amazon Bedrock or Google Vertex AI)
needs `~/.aws` or `~/.config/gcloud`. An agent that pushes over SSH, uses `gh`,
or signs commits with an SSH or GnuPG key needs the path that holds the key. The
agent's own error rarely says so: look at the denied paths in the attempt's
`notes.txt`.

What the denied paths do not cover:

- a runner with `own_sandbox` (Codex), which is not wrapped; `run` warns when you
  set `sandbox_deny_read` for such a task;
- shell tasks, checks, and the checks `verify` re-runs;
- secrets in environment variables: limit those with the task's
  [`env`](workflows.md);
- keys that another program uses for the agent: `ssh-agent`, the macOS keychain,
  a Docker socket;
- credentials kept elsewhere: a copy, a hard link made before the run, a location
  set by a variable such as `KUBECONFIG`. Files that also hold ordinary settings
  (`~/.npmrc`, `~/.docker/config.json`) are not on the list; add them if your
  agents do not need them;
- on Linux, a path that does not exist when the attempt starts.

A run started by a gogol without denied paths gets the built-in list when you
resume it. An older gogol that resumes a run ignores both settings.

## Runners

| Built-in | Under the sandbox |
|---|---|
| `claude` | Wrapped; may also write `~/.claude` and `~/.claude.json`. |
| `codex` | Not wrapped (`own_sandbox: true`): it confines itself in both its modes, and the task's `permission_mode` is the sandbox it gets. |
| `qwen` | Wrapped, as a worker and as a reviewer; see [qwen](#qwen). |
| `agy` | Wrapped, as a worker and as a reviewer; see [agy](#agy). |

A runner of your own sets `sandbox_write` for what its program needs, or
`own_sandbox` if the program confines itself (it must then have a
`permission_mode` option).

gogol trusts the confinement of an `own_sandbox` runner and does not check it.
Such a runner also makes its `retry_safe` tasks
[rollback-eligible](recovery.md#rolling-back-an-interrupted-attempt) in a
worktree run without `--sandbox`; `run`, `status` and the attempt's notes say so.

### claude

On macOS `claude` cannot save a refreshed sign-in token to the keychain from
inside the sandbox: an attempt that starts with an expired one fails with "Failed
to refresh OAuth token". Start `claude` once outside the sandbox, then retry the
task.

### qwen

A qwen runner may not set `own_sandbox` or pass Qwen's own sandbox flags, and
`QWEN_SANDBOX` is removed from its environment.

It may also write `~/.qwen/projects`, `~/.qwen/usage`,
`~/.qwen/usage_record.jsonl` and `~/.qwen/tmp`. Without the first a run cannot be
resumed. gogol creates the three directories before a sandboxed attempt.

Your settings and environment files (`~/.qwen/settings.json`, `~/.qwen/.env`,
`~/.env`) stay read-only even where `execution.sandbox_write` makes `~/.qwen` or
your home writable.

If one of these files is reached through symbolic links (settings kept in a
dotfiles repository, a linked `~/.qwen`):

- on macOS the file and every link on the way are protected;
- on Linux a link cannot be protected, so an attempt that would have such a link
  in a writable directory is not started.

### agy

An agy runner may not set `own_sandbox` or pass agy's own `--sandbox`.

agy runs with a home of its own in the state directory
([Home and environment of agy](runners.md#home-and-environment-of-agy)). gogol
makes writable in it only the paths agy was recorded needing, plus `/dev/ptmx`,
which the shell commands agy runs need. The grant covers only the home of the
attempt's own run, task and role, and no runner or workflow can change it. The
home's settings and any hooks or MCP file stay read-only.

The keychain is readable and not writable, so agy keeps a refreshed access token
in memory only.

## When the sandbox cannot be used

If an agent task needs wrapping, gogol tries the sandbox before the run by
running a trivial program under it. It refuses with exit code 2, and nothing is
created, when:

- `sandbox-exec` or `bwrap` is missing;
- user namespaces are restricted;
- gogol itself already runs in a sandbox;
- a `sandbox_write` path is inside the state directory;
- a [denied path](#denied-paths) is inside the state directory, or covers the
  working directory, the repository, the state directory or a `sandbox_write`
  path. One inside a directory the agent may write is fine.

If the sandbox cannot be applied when an attempt starts, the attempt fails as
`infra_error`: an agent never runs unconfined by accident.

**In a container.** Docker's default seccomp profile does not let an
unprivileged user create a user namespace, so `bwrap` does not start and the run
is refused. Start the container with `--security-opt seccomp=unconfined` (or
`--privileged`) to use the sandbox inside it.
