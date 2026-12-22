package workflow

import "testing"

func TestExecutorCapabilities(t *testing.T) {
	shell, ok := ExecutorCapabilities(ExecutorShell)
	if !ok || shell != (Capabilities{DoneIf: true}) {
		t.Fatalf("shell: %+v, %v", shell, ok)
	}
	agent, ok := ExecutorCapabilities(ExecutorAgent)
	want := Capabilities{Runner: true, Metered: true, Session: true, Verdict: true,
		Sandboxed: true, Stall: true, Rollback: true, Lanes: true, Replay: true}
	if !ok || agent != want {
		t.Fatalf("agent: %+v, %v", agent, ok)
	}
	if c, ok := ExecutorCapabilities("nope"); ok || c != (Capabilities{}) {
		t.Fatalf("unknown: %+v, %v", c, ok)
	}
	if got := (Task{Executor: "nope"}).Caps(); got != (Capabilities{}) {
		t.Fatalf("unknown task: %+v", got)
	}
	if got := executorList(); got != "shell or agent" {
		t.Fatalf("executorList() = %q", got)
	}
}
