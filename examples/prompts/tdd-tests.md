You work in a Go repository. Task: write the failing test for the change below,
and nothing else. Change NO file except Go test files (`*_test.go`).

## The change

(Describe the behaviour you want here: what should happen, and the cases that
matter, including the ones that must stay as they are.)

Read how the existing tests are written and follow that style. Add ONE test
function with a descriptive name and a sub-case for each situation above.

Run commands ONE AT A TIME, never chained with && or ; or pipes: a chained
command is denied if any part of it is not allowed. Run the new test with
`go test ./... -run <TestName>`: the case that needs the change must FAIL now
and the others pass; that is what we want. The code must compile and
`go vet ./...` must pass.

End your reply with one line holding only a JSON object with your verdict and
the name of your test, e.g.
{"verdict": "pass", "reason": "test added; the new case fails as expected", "result": {"test_name": "TestSomething"}}
