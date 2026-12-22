# Tasks

## 1. Greeting text (D1)

- [x] 1.1 Add `Greeting(name string) string` in `internal/greet` and a test that it returns "hello, NAME"
- [x] 1.2 Reject an empty name with an error; a test covers it

## 2. The command

- [x] 2.1 Add `greet NAME` to the command line; a test runs it and reads standard output
- [ ] 2.2 Print usage and exit 2 without a name; a test covers the exit code
- [ ] 2.3 Document the command in `docs/greet.md` and check that the documented call runs as written

## 3. Integration checks

- [ ] 3.1 `go vet ./...` and `go test ./...` pass

## Workflow follow-up

- Archive the change after review.
