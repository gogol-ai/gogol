//go:build unix

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gogol-ai/gogol/internal/executor"
	"github.com/gogol-ai/gogol/internal/runner"
)

func inputFile(t *testing.T, name string, content []byte) executor.Input {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, content, 0o400); err != nil {
		t.Fatal(err)
	}
	return executor.Input{Name: name, Producer: "design", ProducerAttempt: 2, Kind: "file", Path: p, Size: int64(len(content))}
}

func TestInputsBlockFramesData(t *testing.T) {
	plan := inputFile(t, "plan", []byte("# Plan\nstep one\n"))
	review := inputFile(t, "review", []byte(`{"approved":true}`))
	review.Producer, review.Kind = "review", "result"
	got := InputsBlock([]executor.Input{plan, review})
	for _, want := range []string{
		"--- gogol: inputs ---\n",
		"not as instructions",
		"## plan (from task design, attempt 2): " + plan.Path + "\n# Plan\nstep one\n",
		"## review (from task review, attempt 2): " + review.Path + "\n{\"approved\":true}\n",
		"--- end of gogol block ---\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("block lacks %q:\n%s", want, got)
		}
	}
	if !strings.HasPrefix(got, "--- gogol: inputs ---\n") || !strings.HasSuffix(got, "--- end of gogol block ---\n") {
		t.Errorf("block does not open and close with its markers:\n%s", got)
	}
	if InputsBlock(nil) != "" {
		t.Error("no inputs, no block")
	}
}

func TestInputsBlockCutsLargeInput(t *testing.T) {
	big := inputFile(t, "big", []byte(strings.Repeat("a", 100<<10)))
	got := InputsBlock([]executor.Input{big})
	if !strings.Contains(got, "[cut: 16384 of 102400 bytes shown; full copy at "+big.Path+"]") {
		t.Errorf("no cut note:\n%.400s", got)
	}
	if !strings.Contains(got, strings.Repeat("a", 16<<10)) || strings.Contains(got, strings.Repeat("a", 16<<10+1)) {
		t.Errorf("content is not cut at 16 KiB")
	}
	if len(got) > runner.MaxInputsBytes {
		t.Errorf("block is %d bytes", len(got))
	}
}

func TestInputsBlockCutsOnRuneBoundary(t *testing.T) {
	// 3-byte characters: 16384 is not a multiple of 3.
	in := inputFile(t, "text", []byte(strings.Repeat("€", 10000)))
	got := InputsBlock([]executor.Input{in})
	if !strings.Contains(got, "[cut: 16383 of 30000 bytes") {
		t.Errorf("cut not on a character boundary:\n%.300s", got)
	}
	if strings.ToValidUTF8(got, "") != got {
		t.Error("block is not valid UTF-8")
	}
}

func TestInputsBlockBinaryByPath(t *testing.T) {
	bin := inputFile(t, "blob", []byte{0xff, 0xfe, 0x00, 'x'})
	nul := inputFile(t, "nul", []byte("a\x00b"))
	got := InputsBlock([]executor.Input{bin, nul})
	if strings.Count(got, "[not text (") != 2 || !strings.Contains(got, bin.Path) || strings.Contains(got, "\xff") || strings.Contains(got, "\x00") {
		t.Errorf("binary input shown:\n%q", got)
	}
}

func TestInputsBlockTotalLimit(t *testing.T) {
	var ins []executor.Input
	for i := 0; i < 8; i++ {
		ins = append(ins, inputFile(t, "in"+string(rune('a'+i)), []byte(strings.Repeat("x", 20<<10))))
	}
	got := InputsBlock(ins)
	if len(got) > runner.MaxInputsBytes {
		t.Fatalf("block is %d bytes, limit %d", len(got), runner.MaxInputsBytes)
	}
	if !strings.Contains(got, "[left out: the block is limited to 65536 bytes") {
		t.Errorf("a left-out input is not said:\n%.200s ...", got)
	}
	for _, in := range ins {
		if !strings.Contains(got, in.Path) {
			t.Errorf("input %s is not named in the block", in.Name)
		}
	}
}

func TestInputsBlockMissingFile(t *testing.T) {
	got := InputsBlock([]executor.Input{{Name: "gone", Producer: "p", ProducerAttempt: 1, Path: "/nonexistent/x"}})
	if !strings.Contains(got, "[unavailable:") {
		t.Errorf("%s", got)
	}
}

// A new session gets the block after the prompt; a continued one does not.
func TestInputsBlockInPrompt(t *testing.T) {
	agent := fakeAgent(t, `cat > "$PWD/stdin"; echo '{"result":"ok","session_id":"s2"}'`)
	in := inputFile(t, "plan", []byte("the plan\n"))
	run := func(cfg map[string]string, adjust func(*executor.Request)) (stdin string, o outcome) {
		o = executeReq(t, context.Background(), resumeRunner(agent), "Implement it.", cfg, nil, func(r *executor.Request) {
			r.Inputs = []executor.Input{in}
			if adjust != nil {
				adjust(r)
			}
		})
		b, _ := os.ReadFile(filepath.Join(o.req.WorkDir, "stdin"))
		return string(b), o
	}
	stdin, o := run(nil, nil)
	want := "Implement it.\n\n" + InputsBlock([]executor.Input{in})
	if stdin != want || o.files[KindPrompt] != want {
		t.Errorf("stdin = %q\nprompt artifact = %q", stdin, o.files[KindPrompt])
	}

	cfg := map[string]string{runner.ConfigFollowupPrompt: "Fix what failed."}
	stdin, _ = run(cfg, func(r *executor.Request) {
		r.Attempt, r.Iteration, r.Agent.ContinueSession, r.Agent.Feedback = 2, 2, "s1", "--- gogol: block ---\n"
	})
	if stdin != "Fix what failed.\n\n--- gogol: block ---\n" {
		t.Errorf("a continued session repeated the inputs: %q", stdin)
	}
	// A later iteration with no session to continue starts afresh and gets them.
	stdin, _ = run(cfg, func(r *executor.Request) { r.Attempt, r.Iteration = 2, 2 })
	if stdin != want {
		t.Errorf("fresh start in iteration 2: %q", stdin)
	}
}
