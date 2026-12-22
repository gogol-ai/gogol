You work in a Go repository. A failing test already exists (its name is in the
input below). Make it pass with the smallest correct change. You may change Go
files that are not tests, and README.md. Do not edit any test file, `go.mod` or
`go.sum`.

## The change

(Describe it again here, in the words you want the code to follow, with the
constraints: what to reuse, what must not change.)

If README.md describes this behaviour and is now inaccurate or silent, add or
correct one sentence; otherwise leave it.

Run commands ONE AT A TIME, never chained with && or ; or pipes: a chained
command is denied if any part of it is not allowed. Run the new test, then
`go vet ./...`, then `go test ./...`.

End your reply with one line holding only a JSON object with your verdict,
e.g. {"verdict": "pass", "reason": "the new test passes, suites green"}.
Use "fail" with the reason if you could not do it, or "human" if a person
should decide.
