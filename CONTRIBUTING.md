# Contributing

Thank you for helping. Issues and pull requests are welcome.

## Setup

gogol needs Go 1.27 or later and runs on macOS and Linux.

```sh
go build -o gogol ./cmd/gogol
gofmt -l .                      # must print nothing
go vet ./...
go test -race ./...
```

Tests use fake agent CLIs and need no network. Tests that need a sandbox
(`sandbox-exec` on macOS, `bwrap` on Linux) skip without one. The workflows
in `examples/verify/` run the real `claude` and `codex` and cost money: they
are run by hand, never in CI.

Most tests of `internal/engine`, `internal/cli`, `internal/verify` and
`internal/storage/sqlite` call `t.Parallel()`. The `TestMain` of the first
three isolates git from your configuration once for the package, so a test
there needs no `t.Setenv` for it. A test stays sequential, without
`t.Parallel()`, when it:

- sets process-wide state: a package hook such as `engine.SetAttemptHook`,
  a package variable of the code under test (a clock, a hook, the list of
  migrations), or an environment variable with `t.Setenv`;
- runs `cli.Run` in the test process, whose default state directory comes
  from the process's working directory;
- measures the whole process, such as its CPU time, or must finish within
  a fixed time, such as a busy timeout;
- starts a browser.

A hook that every test may add, such as `worktree.AddNetHook`, is filtered
by the test's own directories instead. Sequential tests run before parallel
ones, so state one of them sets never reaches another test.

A test of `internal/cli` that needs its own environment for the `gogol`
processes it starts sets it with `setenv(t, key, value)` rather than
`t.Setenv`, and starts them with `command(t, ...)` or with the helpers that
use it: the variables reach only that test's processes, so it can still run
in parallel.

## Pull requests

- Open the pull request against `main`. CI must pass; keep `go.mod` tidy
  (`GOWORK=off go mod tidy`).
- Keep a change focused, with tests for the behavior it adds or fixes.
- For a larger change, open an issue first and describe the behavior you
  want. `internal/archtest` holds the rules for which package may import
  which.
- Update the user documentation (`README.md` and the topic pages in `docs/`)
  for user-visible changes and add a line under `## [Unreleased]` in
  `CHANGELOG.md`. The tests of `internal/cli` check the documentation: links
  and anchors, every workflow shown in a `yaml` block, the flags in
  `docs/commands.md` and the tables of the built-in runners' modes. Put
  `<!-- not validated: REASON -->` on the line before a block that is not
  meant to be a valid workflow.
- Pull requests are merged with **Squash and merge**: the title becomes the
  commit's subject, so write it as one.

By contributing you agree that your contribution is licensed under the
MIT License, as the project is.
