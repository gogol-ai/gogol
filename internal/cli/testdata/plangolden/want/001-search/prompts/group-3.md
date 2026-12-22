# 001-search: phase 3. User Story 1 - Search by word (Priority: P1) 🎯 MVP

You are implementing one part of a change that a specification in this
repository describes. Other parts are done by other tasks of the same workflow.

## Read first

- `specs/001-search/tasks.md` (the task list; your phase is "## Phase 3: User Story 1 - Search by word (Priority: P1) 🎯 MVP")
- `specs/001-search/spec.md` (what is being built and why: user stories and requirements)
- `specs/001-search/plan.md` (the technical plan the implementation must follow)
- `specs/001-search/research.md` (decisions made while planning, with their reasons)
- `specs/001-search/contracts/query.yaml` (an interface contract the result must keep)

## Your tasks

Do these tasks of phase 3, in this order:

- T005 [P] [US1] Contract test for the query in `search/query_test.go`
- T006 [US1] Implement `Query` in `search/query.go` (depends on T003)
  with the ranking the plan describes
- T007 [US1] Wire the command in `cmd/search/main.go`

## Rules

- Do only the tasks listed under "Your tasks". Do not start tasks of other phases.
- When a task is finished, tick its checkbox in `specs/001-search/tasks.md`: change `- [ ]` to
  `- [x]` on that task's line. Change nothing else in that file.
- A check fails while a checkbox of phase 3 is not ticked. Tick a box only when
  its task is really done, including the verification the task names.

## Project instructions

Run commands one at a time, never chained with && or ; or pipes: a chained
command is denied if any part of it is not allowed.
Run `go vet ./...` and `go test ./...` before you report a pass.

## Verdict

End your reply with one line holding only a JSON object with your verdict,
e.g. {"verdict": "pass", "reason": "all tasks of the phase are done and ticked"}.
Use "fail" with the reason if you could not do it, or "human" if a person
should decide.
