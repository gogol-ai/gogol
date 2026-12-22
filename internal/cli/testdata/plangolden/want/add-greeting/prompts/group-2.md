# add-greeting: group 2. The command

You are implementing one part of a change that a specification in this
repository describes. Other parts are done by other tasks of the same workflow.

## Read first

- `openspec/changes/add-greeting/tasks.md` (the task list; your group is "## 2. The command")
- `openspec/changes/add-greeting/proposal.md` (why the change is made and what it changes)
- `openspec/changes/add-greeting/design.md` (the decisions the implementation must follow)
- `openspec/changes/add-greeting/specs/greeting/spec.md` (requirements and scenarios the result must satisfy)

## Your tasks

Do these tasks of group 2, in this order:

- 2.2 Print usage and exit 2 without a name; a test covers the exit code
- 2.3 Document the command in `docs/greet.md` and check that the documented call runs as written

Already done; do not redo them:

- 2.1 Add `greet NAME` to the command line; a test runs it and reads standard output

## Rules

- Do only the tasks listed under "Your tasks". Do not start tasks of other groups.
- When a task is finished, tick its checkbox in `openspec/changes/add-greeting/tasks.md`: change `- [ ]` to
  `- [x]` on that task's line. Change nothing else in that file.
- A check fails while a checkbox of group 2 is not ticked. Tick a box only when
  its task is really done, including the verification the task names.

## Project instructions

Run commands one at a time, never chained with && or ; or pipes: a chained
command is denied if any part of it is not allowed.
Run `go vet ./...` and `go test ./...` before you report a pass.

## Verdict

End your reply with one line holding only a JSON object with your verdict,
e.g. {"verdict": "pass", "reason": "all tasks of the group are done and ticked"}.
Use "fail" with the reason if you could not do it, or "human" if a person
should decide.
