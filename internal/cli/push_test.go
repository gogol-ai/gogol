//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Usage errors: exit 2, and no state was opened.
func TestPushUsageErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	os.Symlink(filepath.Join(dir, "elsewhere.md"), filepath.Join(dir, "link.md"))
	for name, args := range map[string][]string{
		"no remote":          {"push", "r1"},
		"force":              {"push", "r1", "--remote", "origin", "--force"},
		"accept-changes":     {"push", "r1", "--remote", "origin", "--accept-changes"},
		"accept-unverified":  {"push", "r1", "--remote", "origin", "--accept-unverified"},
		"reason":             {"push", "r1", "--remote", "origin", "--reason", "x"},
		"squash":             {"push", "r1", "--remote", "origin", "--squash"},
		"merge":              {"push", "r1", "--remote", "origin", "--merge"},
		"short expect-head":  {"push", "r1", "--remote", "origin", "--expect-head", "abc123"},
		"no run":             {"push", "--remote", "origin"},
		"body symbolic link": {"push", "r1", "--remote", "origin", "--body", "link.md"},
		"base without pr":    {"push", "r1", "--remote", "origin", "--base", "main"},
		"draft without pr":   {"push", "r1", "--remote", "origin", "--draft"},
		"forge without pr":   {"push", "r1", "--remote", "origin", "--forge", "github"},
	} {
		t.Run(name, func(t *testing.T) {
			_, errOut, code := gogol(t, dir, append(args, "--state-dir", state)...)
			if code != 2 {
				t.Errorf("exit %d: %s", code, errOut)
			}
			if _, err := os.Stat(state); err == nil {
				t.Errorf("state directory created")
			}
		})
	}
	if _, errOut, _ := gogol(t, dir, "push", "r1", "--state-dir", state); !strings.Contains(errOut, "--remote is required") {
		t.Errorf("no remote: %s", errOut)
	}
	if _, errOut, _ := gogol(t, dir, "push", "r1", "--remote", "o", "--body", "link.md", "--state-dir", state); !strings.Contains(errOut, "symbolic link") {
		t.Errorf("symlink: %s", errOut)
	}
	if _, errOut, _ := gogol(t, dir, "push", "r1", "--remote", "o", "--draft", "--state-dir", state); !strings.Contains(errOut, "--draft needs --open-pr") {
		t.Errorf("draft: %s", errOut)
	}
}

func TestHelpListsPush(t *testing.T) {
	out, _, code := inproc(t, "--help")
	flat := strings.Join(strings.Fields(out), " ")
	if code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"gogol push <run-id> --remote NAME", "--branch NAME", "--body FILE", "verifies the run first",
		"creates one new branch", "never forces, updates or deletes a remote branch", "It opens a pull request only with --open-pr", "one push URL",
		"[--open-pr [--base BRANCH] [--draft] [--forge NAME]]", "gogol never changes a pull request", "without gh, or signed out, it refuses before anything is pushed",
		"sends no tag", "changes no local ref", "For push: 0 pushed or already pushed, 2 refused", "1 the transfer, the recording, the summary or the pull request failed",
		"land never rebases, resolves conflicts or pushes"} {
		if !strings.Contains(flat, want) {
			t.Errorf("help lacks %q", want)
		}
	}
	if strings.Contains(flat, "never pushes") {
		t.Errorf("help still says land never pushes")
	}
}

// pushProject is the stand-in agent's project (replayProject) with a
// workflow whose last task leaves an uncommitted change, a bare
// repository as remote origin, and a committed workflow file.
func pushProject(t *testing.T) (dir, state, bare, wf string) {
	t.Helper()
	dir, state, _ = replayProject(t)
	body := fileText(t, filepath.Join(dir, "examples", "replay.yaml")) + `
  - id: notes
    executor: shell
    depends_on: [show]
    command: "printf 'notes\n' > notes.txt"
`
	wf = filepath.Join(dir, "examples", "push.yaml")
	os.WriteFile(wf, []byte(body), 0o644)
	os.WriteFile(filepath.Join(dir, "examples", "push-fail.yaml"), []byte(strings.Replace(body, "grep -qx ok replay-demo/build.txt", "grep -qx never replay-demo/build.txt", 1)), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "push workflow")
	bare = filepath.Join(t.TempDir(), "origin.git")
	git(t, dir, "init", "-q", "--bare", bare)
	git(t, dir, "remote", "add", "origin", bare)
	return dir, state, bare, wf
}

func refsOf(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
}

func journalEvents(t *testing.T, dir, state, id string) string {
	t.Helper()
	out, _, _ := gogol(t, dir, "journal", id, "--state-dir", state)
	return regexp.MustCompile(`\d+ events`).FindString(out)
}

// End to end: a worktree run of the stand-in agent, pushed to a local bare
// repository under the real verifier.
func TestPushCommand(t *testing.T) {
	t.Parallel()
	dir, state, bare, wf := pushProject(t)
	out, errOut, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s\n%s", code, out, errOut)
	}
	id := landRunID(t, out)
	branch := "gogol/" + id
	wt := worktreeOf(state, id)
	tip := git(t, wt, "rev-parse", branch)
	if git(t, wt, "status", "--porcelain") == "" {
		t.Fatal("no leftover change in the worktree")
	}
	if status, _, _ := gogol(t, dir, "status", id, "--state-dir", state); strings.Contains(status, "Pushed:") {
		t.Errorf("never pushed, yet:\n%s", status)
	}

	// A check that fails under the trusted workflow: refused, nothing sent.
	_, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--workflow", "examples/push-fail.yaml", "--body", "pr.md", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "did not verify") || !strings.Contains(errOut, "git push") {
		t.Fatalf("failing check: %d %s", code, errOut)
	}
	if refs := refsOf(t, bare); refs != "" {
		t.Errorf("remote after a refusal: %s", refs)
	}
	if _, err := os.Stat(filepath.Join(dir, "pr.md")); err == nil {
		t.Error("summary written on a refusal")
	}
	if git(t, wt, "rev-parse", branch) != tip {
		t.Error("land commit made on a refusal")
	}

	// Two push URLs: refused before any verification.
	git(t, dir, "remote", "set-url", "--add", "--push", "origin", bare)
	git(t, dir, "remote", "set-url", "--add", "--push", "origin", filepath.Join(t.TempDir(), "other.git"))
	before := journalEvents(t, dir, state, id)
	_, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "push URL") {
		t.Errorf("two push URLs: %d %s", code, errOut)
	}
	if after := journalEvents(t, dir, state, id); after != before {
		t.Errorf("journal changed by a refusal before verification: %s -> %s", before, after)
	}
	git(t, dir, "config", "--unset-all", "remote.origin.pushurl")

	// Hostile configuration: follow tags, a tag, and a fetch refspec onto a
	// local branch.
	git(t, dir, "config", "push.followTags", "true")
	git(t, dir, "tag", "-a", "-m", "t", "v1", "HEAD")
	git(t, dir, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/heads/mirror/*")
	// Every local ref but the run's branch, which gets the land commit.
	otherRefs := func() string {
		var keep []string
		for _, l := range strings.Split(refsOf(t, dir), "\n") {
			if !strings.HasPrefix(l, "refs/heads/"+branch+" ") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	localRefs := otherRefs()

	out, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--body", "pr.md", "--state-dir", state)
	if code != 0 {
		t.Fatalf("push: %d\n%s\n%s", code, out, errOut)
	}
	pushed := git(t, wt, "rev-parse", branch)
	if pushed == tip || git(t, wt, "rev-parse", branch+"^") != tip {
		t.Fatalf("no land commit on top of %s: %s", tip, pushed)
	}
	for _, want := range []string{"Pushing run " + id + " to origin (" + bare + ") as branch " + branch + " at " + pushed[:12],
		"Pushed:   to origin " + branch + " at " + pushed[:12] + " (land commit " + pushed[:12] + ")",
		"Verified: verified at ", "Journal: ", ", head ", "Summary:  pr.md", "Open the pull request from " + branch + ", or run the same command with --open-pr"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if refs := refsOf(t, bare); refs != "refs/heads/"+branch+" "+pushed {
		t.Errorf("remote refs: %q", refs)
	}
	if got := git(t, bare, "log", "--format=%H", branch); !strings.Contains(got, tip) || !strings.HasPrefix(got, pushed) {
		t.Errorf("remote log: %s", got)
	}
	if after := otherRefs(); after != localRefs {
		t.Errorf("local refs changed:\n%s\n---\n%s", localRefs, after)
	}
	status, _, _ := gogol(t, dir, "status", id, "--state-dir", state)
	if !strings.Contains(status, "Pushed:   to origin "+branch+" at "+pushed[:12]+" (land commit "+pushed[:12]+"), ") || !strings.Contains(status, "Verified: verified") {
		t.Errorf("status:\n%s", status)
	}
	if _, errOut, code := gogol(t, dir, "journal", id, "--state-dir", state); code != 0 {
		t.Errorf("journal: %d %s", code, errOut)
	}

	// The summary.
	sum := fileText(t, filepath.Join(dir, "pr.md"))
	for _, want := range []string{"# gogol run `" + id + "`", "- **Workflow:** `examples/push.yaml`, sha256 `",
		"- **Pushed commit:** `" + pushed + "`", "| `build` | agent | succeeded | 2 | 1/1 passed | yes | no |",
		"| `notes` | shell | succeeded | 1 | — | no | no |", "- **Result:** verified (", "gogol journal " + id + " --expect-head "} {
		if !strings.Contains(sum, want) {
			t.Errorf("summary lacks %q:\n%s", want, sum)
		}
	}
	for _, bad := range []string{bare, dir, "the change does what was asked", "$", "0.0125"} {
		if strings.Contains(sum, bad) {
			t.Errorf("summary holds %q:\n%s", bad, sum)
		}
	}
	head := regexp.MustCompile(`--expect-head ([0-9a-f]{64})`).FindStringSubmatch(sum)
	if head == nil {
		t.Fatalf("no head in the summary:\n%s", sum)
	}
	if _, errOut, code := gogol(t, dir, "journal", id, "--expect-head", head[1], "--state-dir", state); code != 0 {
		t.Errorf("journal --expect-head of the summary: %d %s", code, errOut)
	}
	// The head in the summary is that of run.pushed, the last event, as printed.
	if !strings.Contains(out, ", head "+head[1]+"\n") {
		t.Errorf("summary head %s is not the journal head printed:\n%s", head[1], out)
	}

	// Again: already pushed, nothing sent or verified, the same summary.
	before = journalEvents(t, dir, state, id)
	out, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--body", "pr.md", "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already pushed to origin "+branch+" at "+pushed[:12]) {
		t.Errorf("again: %d\n%s\n%s", code, out, errOut)
	}
	if after := journalEvents(t, dir, state, id); after != before {
		t.Errorf("journal changed by an already recorded push: %s -> %s", before, after)
	}
	if again := fileText(t, filepath.Join(dir, "pr.md")); again != sum {
		t.Errorf("summary differs from the same records:\n%s\n---\n%s", sum, again)
	}

	// A later verification changes the journal head in the summary, and
	// nothing else.
	if out, errOut, code := gogol(t, dir, "verify", id, "--state-dir", state); code != 0 {
		t.Fatalf("verify: %d\n%s\n%s", code, out, errOut)
	}
	gogol(t, dir, "push", id, "--remote", "origin", "--body", "pr.md", "--state-dir", state)
	later := fileText(t, filepath.Join(dir, "pr.md"))
	if later == sum || strings.ReplaceAll(later, summaryHead(t, later), head[1]) != sum {
		t.Errorf("summary after a later verify differs in more than the head:\n%s\n---\n%s", sum, later)
	}

	// A second remote is a second push and a second line; a renamed remote
	// keeps the name it was pushed under.
	backup := filepath.Join(t.TempDir(), "backup.git")
	git(t, dir, "init", "-q", "--bare", backup)
	git(t, dir, "remote", "add", "backup", backup)
	if out, errOut, code := gogol(t, dir, "push", id, "--remote", "backup", "--state-dir", state); code != 0 {
		t.Fatalf("push to backup: %d\n%s\n%s", code, out, errOut)
	}
	git(t, dir, "remote", "rename", "origin", "upstream")
	status, _, _ = gogol(t, dir, "status", id, "--state-dir", state)
	if strings.Count(status, "Pushed:") != 2 || !strings.Contains(status, "Pushed:   to origin "+branch) || !strings.Contains(status, "Pushed:   to backup "+branch) {
		t.Errorf("status after two pushes:\n%s", status)
	}
}

func summaryHead(t *testing.T, sum string) string {
	t.Helper()
	m := regexp.MustCompile(`--expect-head ([0-9a-f]{64})`).FindStringSubmatch(sum)
	if m == nil {
		t.Fatalf("no head in:\n%s", sum)
	}
	return m[1]
}

// A summary that cannot be written after a recorded push: exit 1, and the
// same command writes it later from the records.
func TestPushSummaryFails(t *testing.T) {
	t.Parallel()
	dir, state, bare, wf := pushProject(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := landRunID(t, out)
	body := filepath.Join(dir, "out", "pr.md")
	out, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--body", body, "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "and recorded; only the summary could not be written") || !strings.Contains(errOut, "run the same command again") {
		t.Fatalf("summary failure: %d\n%s\n%s", code, out, errOut)
	}
	if status, _, _ := gogol(t, dir, "status", id, "--state-dir", state); !strings.Contains(status, "Pushed:   to origin gogol/"+id) {
		t.Errorf("not recorded:\n%s", status)
	}
	refs := refsOf(t, bare)
	before := journalEvents(t, dir, state, id)
	os.MkdirAll(filepath.Dir(body), 0o755)
	out, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--body", body, "--state-dir", state)
	if code != 0 || !strings.Contains(out, "already pushed") {
		t.Fatalf("again: %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(fileText(t, body), "# gogol run `"+id+"`") {
		t.Errorf("summary: %s", fileText(t, body))
	}
	if after := journalEvents(t, dir, state, id); after != before || refsOf(t, bare) != refs {
		t.Errorf("the second command verified or sent: %s -> %s", before, after)
	}
}

// Credentials in a push URL never appear in the output or the journal.
func TestPushMasksCredentials(t *testing.T) {
	t.Parallel()
	dir, state, _, wf := pushProject(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := landRunID(t, out)
	git(t, dir, "remote", "set-url", "origin", "http://alice:s3cr3t-token@127.0.0.1:1/x.git")
	out, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--state-dir", state)
	if code != 1 {
		t.Errorf("unreachable remote: %d\n%s\n%s", code, out, errOut)
	}
	jr, _, _ := gogol(t, dir, "journal", id, "--state-dir", state)
	for _, s := range []string{out, errOut, jr} {
		if strings.Contains(s, "s3cr3t-token") || strings.Contains(s, "alice") {
			t.Errorf("credentials shown:\n%s", s)
		}
	}
	if !strings.Contains(errOut, "127.0.0.1:1/x.git") {
		t.Errorf("destination not named: %s", errOut)
	}
}

// --open-pr that cannot reach a hosting service refuses before anything is
// verified, committed, pushed or recorded.
func TestPushOpenPRRefused(t *testing.T) {
	t.Parallel()
	dir, state, bare, wf := pushProject(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := landRunID(t, out)
	wt := worktreeOf(state, id)
	tip := git(t, wt, "rev-parse", "gogol/"+id)
	before := journalEvents(t, dir, state, id)
	nothing := func(name string) {
		t.Helper()
		if refs := refsOf(t, bare); refs != "" {
			t.Errorf("%s: remote %s", name, refs)
		}
		if git(t, wt, "rev-parse", "gogol/"+id) != tip {
			t.Errorf("%s: land commit made", name)
		}
		if after := journalEvents(t, dir, state, id); after != before {
			t.Errorf("%s: journal %s -> %s", name, before, after)
		}
	}

	// A local destination: no hosting service.
	_, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--open-pr", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "is not on a hosting service") || !strings.Contains(errOut, "nothing was pushed") {
		t.Errorf("local: %d %s", code, errOut)
	}
	nothing("local")
	_, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--open-pr", "--forge", "gitea", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--forge gitea: no such hosting service (known: github)") {
		t.Errorf("unknown forge: %d %s", code, errOut)
	}
	nothing("unknown forge")

	// No gh on PATH.
	bin := t.TempDir()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	os.Symlink(gitPath, filepath.Join(bin, "git"))
	setenv(t, "PATH", bin+":/usr/bin:/bin")
	if p, err := lookPath(t, "gh"); err == nil {
		t.Skipf("gh is in a system directory: %s", p)
	}
	_, errOut, code = gogol(t, dir, "push", id, "--remote", "origin", "--open-pr", "--forge", "github", "--state-dir", state)
	if code != 2 || !strings.Contains(errOut, "--open-pr needs the github client") || !strings.Contains(errOut, "gh is not on PATH") ||
		!strings.Contains(errOut, "nothing was pushed") {
		t.Errorf("no gh: %d %s", code, errOut)
	}
	nothing("no gh")
}

// A pull-request failure after a recorded push is not hidden by a summary
// that cannot be written: both are reported, exit 1.
func TestPushOpenPRAndSummaryFail(t *testing.T) {
	t.Parallel()
	dir, state, _, wf := pushProject(t)
	out, _, code := gogol(t, dir, "run", wf, "--state-dir", state)
	if code != 0 {
		t.Fatalf("run: %d\n%s", code, out)
	}
	id := landRunID(t, out)
	if out, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--state-dir", state); code != 0 {
		t.Fatalf("push: %d\n%s\n%s", code, out, errOut)
	}
	// The destination is a local path: no hosting service, now that the
	// branch is published a failure of the pull-request step.
	_, errOut, code := gogol(t, dir, "push", id, "--remote", "origin", "--open-pr", "--body", filepath.Join(dir, "missing", "pr.md"), "--state-dir", state)
	if code != 1 || !strings.Contains(errOut, "no pull request was recorded") || !strings.Contains(errOut, "is not on a hosting service") ||
		!strings.Contains(errOut, "the summary could not be written") || strings.Contains(errOut, "nothing was pushed") {
		t.Errorf("%d %s", code, errOut)
	}
}
