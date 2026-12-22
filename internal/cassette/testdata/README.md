# Recorded cassette of a real run

`replay-claude/` is the cassette of a run of
`replay-claude-repo/workflow.yaml`, recorded with real `claude` agents
(2.1.341, haiku, $0.03 in all) in the fixture repository described below
(base commit 843dcc14fc85) and exported with `gogol cassette export`. Task `colour` wrote `red`, failed its check
(`blue` expected), was rolled back to the task start, read the failed check
in its earlier-attempts block, wrote `blue`, and passed a claude review;
the shell task `show` printed the file and its check `kept` found the
line. `checks/` holds what the three checks printed: the failed one's
message, nothing for the one that passed, and `blue`.

`internal/cli/real_cassette_test.go` builds the fixture repository in a
temporary directory and replays the cassette there with no agent: unchanged
(everything must match), and with a `rate-limit` fault inserted before
`colour` attempt 2. It is skipped with `-short` only, and fails when the
fixture's commit id is not the cassette's base commit.

What the streams hold besides the agents' work: the `init` line of each
stream (claude version, model, the tool names, session ids), the
`rate_limit_event` lines as claude sent them (status `allowed`: the only
real rate-limit events in this repository), and the agents' replies. Paths
of the worktree, state directory, repository, home and the run id are
placeholders. Details of the machine and account it was recorded on were
then scrubbed by hand: the skill, slash-command, agent and plugin lists of
the `init` lines are empty, the scratchpad path is `@@SCRATCHPAD@@`, the
rate-limit utilization values are 0.1, the reason overage is disabled is
`disabled`, and `credential_expires_at` of the result lines is a fixed
date. Request ids are `req_redacted`. The output of the checks was read and needed no change. The cassette was re-hashed with
`gogol cassette rehash`, so its replay notes that it was edited by hand.

## The fixture repository

`replay-claude-repo/` holds the files of a small repository made for
recording this cassette, and `make-replay-repo.sh DIR` makes that repository
in DIR: one commit, whose id is

    843dcc14fc85c5b38a5e5611e8d28bb256d9c1e1

on every machine (checked on macOS with git 2.56 and on Linux with git
2.47, also with `GIT_CONFIG_COUNT`, `GIT_DIR`, `GIT_INDEX_FILE`,
`GIT_TEMPLATE_DIR` and other author variables exported). The script fixes
the file modes, the identity, the dates and the message, and runs git with
an emptied environment and no user or system configuration. A cassette
recorded there replays in a repository built by the same script, so its
replay needs nothing of this repository's history. Any change to a file of
`replay-claude-repo/` changes that id: record the cassette again after one.

To re-record after a change that makes it stale (a changed prompt block, a
changed file of `replay-claude-repo/`), make the fixture repository with the
script, run `workflow.yaml` there with `claude` logged in, export the run,
review and scrub the cassette as above (the streams and `checks/`), re-hash
it, and replace this directory. The test reads the base commit from the
cassette.
