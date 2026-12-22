# add-report: group 3. Text output

You are implementing one part of a change that a specification in this
repository describes. Other parts are done by other tasks of the same workflow.

## Read first

- `openspec/changes/add-report/tasks.md` (the task list; your group is "## 3. Text output")
- `openspec/changes/add-report/proposal.md` (why the change is made and what it changes)

## Builds on

- Group 1: Report model
- Group 2: Number formatting

Use the results of these groups.

## Your tasks

Do these tasks of group 3, in this order:

- 3.1 Print a report as text with `FormatAmount`; a test compares the output with a golden file
- 3.2 Document the output in `docs/report.md` and check that the documented call runs as written

## Rules

- Do only the tasks listed under "Your tasks". Do not start tasks of other groups.
- When a task is finished, tick its checkbox in `openspec/changes/add-report/tasks.md`: change `- [ ]` to
  `- [x]` on that task's line. Change nothing else in that file.
- A check fails while a checkbox of group 3 is not ticked. Tick a box only when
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
