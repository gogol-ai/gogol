# Tasks

## 1. Report model

- [ ] 1.1 Add the `Report` type in `internal/report` and a test that builds one from two entries
- [ ] 1.2 Sort the entries by date; a test covers entries given out of order

## 2. Number formatting

Depends on: none

- [ ] 2.1 Add `FormatAmount` in `internal/format` and a test with a negative amount
  Depends on: the locale being fixed to English for now

## 3. Text output

Depends on: 1, 2

- [ ] 3.1 Print a report as text with `FormatAmount`; a test compares the output with a golden file
- [ ] 3.2 Document the output in `docs/report.md` and check that the documented call runs as written

## 4. Command

Depends on: 3

- [x] 4.1 Add `report FILE` to the command line; a test runs it and reads standard output

## 5. Release notes

Depends on: 4

Written by hand when the change is released.

## 6. Integration checks

- [ ] 6.1 `go vet ./...` and `go test ./...` pass

## Workflow follow-up

- Archive the change after review.
