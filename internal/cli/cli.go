//go:build unix

// Package cli is the command-line front end: a small explicit dispatcher on
// top of the standard flag package.
package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogol-ai/gogol/internal/group"
)

// Version is the program version; override with -ldflags "-X ...cli.Version=".
var Version = "0.1.0"

// Exit codes.
const (
	ExitOK      = 0
	ExitFailure = 1 // a run did not succeed, or an operation failed
	ExitUsage   = 2 // bad usage or an invalid workflow
)

const usageText = `gogol - AI Software Factory execution engine

Usage:
  gogol validate <workflow.yaml>
  gogol doctor <workflow.yaml>    [--state-dir DIR] [--worktree | --no-worktree] [--sandbox | --no-sandbox]
  gogol graph <workflow.yaml>
  gogol runners                   [--workflow FILE]
  gogol run <workflow.yaml>       [--state-dir DIR] [-v] [--worktree | --no-worktree] [--run-id ID]
                                  [--sandbox | --no-sandbox]
  gogol run --replay DIR [<workflow.yaml>] [--state-dir DIR] [-v] [--allow-prompt-drift]
  gogol cassette export <run-id> DIR [--state-dir DIR] [--allow-incomplete] [--scrub TEXT]...
  gogol cassette inject SRC DST --at TASK:N --insert|--replace --fault KIND
                                  [--resets-in DUR] [--exit N]
  gogol cassette rehash DIR
  gogol status <run-id> [--json]  [--state-dir DIR]
  gogol list                      [--state-dir DIR] [--status S] [--json]
  gogol logs <run-id> <task-id>   [--state-dir DIR] [--attempt N]
  gogol logs <run-id> [<task-id>] --setup [--state-dir DIR]
  gogol serve                     [--state-dir DIR] [--addr HOST:PORT] [--read-only] [--open]
  gogol resume <run-id>           [--state-dir DIR] [-v] [--retry TASK]... [--fail TASK]...
                                  [--approve TASK]... [--reject TASK]... [--accept-changes TASK]...
                                  [--assumption-decisions FILE]... [--reason TEXT] [--kill-orphans]
                                  [--max-spend-usd USD] [--max-agent-runs N]
                                  [--expect-head HASH] [--ack-file FILE]
  gogol land <run-id>             [--state-dir DIR] [--expect-head HASH] [--accept-changes --reason TEXT]
  gogol land <run-id> --squash|--merge [--state-dir DIR] [--expect-head HASH] [--workflow FILE]
                                  [--accept-unverified --reason TEXT] [--no-sandbox]
  gogol land <run-id> ...         [--check] [--into BRANCH[@COMMIT]] [--require-tree DIR=HASH]...
                                  [--require-snapshot DIR=HASH]...
  gogol push <run-id> --remote NAME [--state-dir DIR] [--branch NAME] [--workflow FILE]
                                  [--expect-head HASH] [--no-sandbox] [--body FILE]
                                  [--open-pr [--base BRANCH] [--draft] [--forge NAME]]
  gogol worktree remove <run-id>  [--state-dir DIR] [--force]
  gogol journal <run-id>          [--state-dir DIR] [--expect-head HASH]
  gogol report <run-id>           [--state-dir DIR] [--format markdown]
  gogol telemetry export <run-id> [--state-dir DIR] [--endpoint URL [--allow-incomplete]] [--timeout DUR]
  gogol verify <run-id>           [--state-dir DIR] [--workflow FILE] [--expect-head HASH]
                                  [--at COMMIT] [--task T] [--no-sandbox]
  gogol prune [<run-id>]          [--state-dir DIR] [--older-than DUR] [--include-failed] [--apply]
  gogol plan <provider> <spec-dir> --out DIR [--profile FILE] [--force] [--allow-provider-exec]
  gogol providers
  gogol group validate <group.yaml>
  gogol group run <group.yaml>    [-v]
  gogol group status <group-id>
  gogol group list
  gogol group resume <group-id>   [--new-run] [-v] [-- RESUME-ARGS...]
  gogol group land <group-id>     [--squash|--merge] [--no-sandbox] [--expect-head HASH]
  gogol group journal <group-id>  [--expect-head HASH]
  gogol --help | --version

"gogol doctor <workflow.yaml>" checks, before a run, what "gogol run" with the same
flags would need of this machine, and prints one ok, warn or FAIL line for each: the
workflow (as validate), the program of every agent task's and review's runner, found
as the run will find it (in the PATH of the task's env), the git repository (a worktree
that can be made from HEAD, or the work tree that guarded and reviewed tasks need),
the state directory (writable, on a local filesystem) and the requested sandbox. It
creates nothing and starts no agent; it does not check the programs of shell tasks,
the agents' sign-in or the network.
"gogol graph" checks a workflow as validate does and prints each task with its direct
dependencies and its trigger rule, after the tasks it depends on; it starts nothing and
makes none of run's start checks (worktree, write boundary, sandbox).
"gogol serve" serves a local web console and its API over the state directory, on a
loopback address only (default 127.0.0.1 on a free port; use ssh -L to reach it from
another machine). Every API request needs the token in the URL it prints (also in
serve.json in the state directory, readable by you only). It reads the state and never
writes it; decisions taken in the console are handed to "gogol resume" (with
--expect-head and --ack-file), which keeps running if the server stops. --read-only
offers no decision: the console shows the commands to run instead. One server per
state directory. Exit codes: 0 stopped by Ctrl-C or SIGTERM, 1 serving failed after it
started, 2 refused (usage, a non-loopback address, an address in use, another server on
the state directory, a state of another schema version).
resume --expect-head HASH refuses with exit 2, writing nothing (not even the
reconciliation of interrupted tasks), unless the run's journal head is still HASH,
the head status shows: decisions apply only to the state they were taken on.
resume --ack-file FILE, a file that does not exist yet (exit 2 otherwise), writes it
once (mode 0600): "accepted" with the sequence number
and hash of the last decision's event, before the run goes on; or "refused" with a reason
(run_owned, stale_state, bad_decision, pruned, not_found, error) if it ended before any
decision was applied; nothing if it ended after some were.
The state directory defaults to $GOGOL_STATE_DIR, or to a directory of the
current one's own under $XDG_STATE_HOME (~/.local/state/gogol/), outside the
working directory that agents may write. It must be on a local filesystem
(override: GOGOL_ALLOW_NETWORK_FS=1).
With --worktree (or execution.worktree: true) a run works in a git worktree of
its own, on branch gogol/<run-id> made from HEAD, in <state>/worktrees/<run-id>.
After each guarded or reviewed task passes, gogol commits the verified tree on
that branch as "gogol <gogol@localhost.invalid>"; nothing else is committed and
nothing is merged: review the branch, then land it, merge it, or remove it with
"gogol worktree remove". The repository must have no uncommitted changes to tracked files.
A workflow with a task that sets rollback: task_start runs only in a worktree of its
own: without --worktree (or execution.worktree: true), or with --no-worktree, run
refuses to start (and resume refuses such a run without a worktree), since a rollback
rewrites the working tree before each automatic follow-up attempt of the loop.
"gogol land <run-id>", run in your checkout, lands a succeeded run into its current
branch by fast-forward unless --squash or --merge is given, so that you get the
tree the run's evidence judged: changes left uncommitted in the worktree are first
committed on the run's branch in one land commit; a tree that changed since the
evidence needs --accept-changes and --reason (fast-forward only). When your branch
moved since the run started, --squash (one new commit) or --merge (a merge commit)
lands it after a gate: the merged tree is built from git objects without touching
your checkout, the run is verified as "gogol verify" does, and the run's trusted
checks are re-run on the merged tree in a temporary checkout; only if all pass does
your branch move. Conflicts refuse (gogol never resolves them). --accept-unverified
--reason TEXT lands although checks failed, were flaky or timed out on the merged
tree (never for anything else); --workflow FILE names the trusted workflow;
--no-sandbox runs the gate's checks unconfined, as for verify; --expect-head HASH
lands only if the run's journal chain is intact and holds a head you saved. land never
rebases, resolves conflicts or pushes, runs no hooks and removes nothing; "gogol worktree
remove" deletes a landed or squash-merged branch once its integration is proven.
After the gate and before anything moves, --require-tree DIR=HASH refuses unless DIR,
hashed as a working directory, has the tree HASH; --require-snapshot DIR=HASH refuses
unless DIR is an intact dependency snapshot of a group of that tree, checked against
its manifest without git.
"gogol push <run-id> --remote NAME", run in your checkout, publishes a succeeded worktree
run for a pull request: it verifies the run first, as "gogol verify" does (--workflow,
--expect-head and --no-sandbox as there; no override), then creates one new branch,
--branch NAME (default gogol/<run-id>), on the named remote at the commit the
verification judged, after committing leftover changes in one land commit as land does.
It sends to the remote's one push URL (a remote with several, or a mirror, is refused),
sends no tag, passes no push option, changes no local ref, runs your pre-push hook and
uses your credential helper without prompting. It never forces, updates or deletes a
remote branch: a branch already there at another commit refuses. It records the push in
the journal (a recorded push is not repeated) and, with --body FILE, writes a Markdown
summary of the run's evidence for the pull request's description. It opens a pull
request only with --open-pr: from the pushed branch into --base BRANCH (default: the
repository's default branch), as a draft with --draft, with that summary as its
description, through the hosting service of the push URL's host or --forge NAME
(github, through your gh login); without gh, or signed out, it refuses before anything
is pushed. An open pull request from the branch at the pushed commit is recorded
instead of opening a second; gogol never changes a pull request. Needs git 2.31 or later.
Approving a task whose tree changed since it was judged needs
--accept-changes TASK and --reason.
With --sandbox (or execution.sandbox: true) the processes of agent tasks run
under the operating system's sandbox (Seatbelt on macOS, bubblewrap on Linux):
they can write their working directory, scratch space and execution.sandbox_write
paths, not the state directory, and cannot read common credential files (~/.ssh,
~/.aws, ...; execution.sandbox_deny_read adds paths, sandbox_allow_read takes one off
the list). Other reads, network and shell tasks are not restricted. Without a sandbox
run warns, unless --no-sandbox or execution.sandbox: false says it is meant.
Workflow and runner files are trusted executable configuration: shell tasks run
with your privileges, agent tasks too unless sandboxed.
Every event of a run's journal is chained to the previous one by SHA-256.
run, resume and land end with "Journal: N events, head <hash>": save that head
outside the state directory (a note, a ticket, a commit message), where the
run's processes cannot write. "gogol journal <run-id>" recomputes the chain and
finds any edited, deleted, reordered or inserted event; with --expect-head it
also finds a consistent rewrite of the whole chain or a truncation, and tells how
many events were appended after the saved head. It cannot detect a rewrite when
no head was saved, changes to events after the saved head that keep the chain
consistent, or changes to anything but the journal; "status" shows the stored
head without checking it. Nothing is signed.
"gogol report <run-id>" prints a Markdown summary of a run for a reviewer, to attach
to a pull request by hand: base and final commits, tasks, checks, the latest
verification, the operator's decisions with their reasons, cost, and the journal
head recomputed from the chain. It reads the stored records only, from one snapshot
of the database (no check, no git command), holds no text an agent wrote, and prints
times in UTC.
"gogol telemetry export <run-id>" prints a run's stored records as an OpenTelemetry
trace in OTLP/JSON, from one snapshot of the database and without text the run
generated (no prompt, reply, reason, error message, check output or path). With
--endpoint URL, the collector's base OTLP/HTTP endpoint (gogol appends /v1/traces), it
sends the trace in one request instead; --endpoint is the only way it contacts a
collector. A run that is not succeeded, failed or cancelled is sent only with
--allow-incomplete. Headers come from OTEL_EXPORTER_OTLP_TRACES_HEADERS or
OTEL_EXPORTER_OTLP_HEADERS and are never printed. Ids are derived from the run, but
sending a run again may leave the earlier copy of its spans in the backend.
"gogol verify <run-id>" trusts neither the state directory nor the run's worktree:
it takes the checks, protected_files and writes from --workflow FILE (default: the
run's workflow file as committed in its base commit), checks the journal (and
--expect-head), cross-checks the records, re-hashes the run's commits from git,
re-checks the write boundary from git and re-runs every check in a temporary
checkout of the commit that holds the judged tree, under the OS sandbox where
there is one; never in your checkout or the run's worktree. Outcomes and exit
codes are compared, not output. --at COMMIT verifies another commit (required for
a run without a worktree), --task T one task. --no-sandbox runs the re-run checks
unconfined with your privileges, as the run ran them (for checks that cannot work
under the sandbox); it is recorded and shown, and it is not an override: no
result is judged differently. A succeeded run whose final tree is
still uncommitted in its worktree is verified before land at a dangling snapshot
commit of the worktree (no ref, index or worktree file is changed; the worktree is
accepted only if it hashes to the recorded final anchor). It appends one
run.verified event.
"gogol cassette export <run-id> DIR" writes a cassette of a finished worktree run:
its frozen workflow, base commit, and for every agent attempt and review its prompt,
stdout and stderr and, for attempts, the tree delta it made, rebuilt from what the
run stored; an attempt whose tree cannot be rebuilt makes export refuse, unless
--allow-incomplete writes it as not replayable. Paths and the run id are replaced by
placeholders; --scrub TEXT (repeatable, at least 4 bytes) also replaces TEXT by
@@GOGOL_SCRUBBED@@ in prompts, stdout and stderr, and names any other file of the
cassette that still holds it; nothing else is scrubbed. The cassette also holds each
check's command and the end of its output (checks/), with the same replacements:
review the cassette before you commit it.
"gogol run --replay DIR [<workflow.yaml>]" replays it in a new worktree made from the
cassette's base commit, with its frozen workflow or the file given: a replay starts
no agent; every agent attempt and review is served from its recording, whose tree
delta is applied, while shell tasks, checks, reviews' diffs, rollbacks and run commits
run for real, and retry and rate-limit waits are not slept. A prompt that differs from
the recorded one fails the attempt ("cassette stale") unless --allow-prompt-drift. The
cassette is trusted executable configuration. The run is compared with the recording.
A replayed run is labeled in status, list, logs, verify and its journal, and is never
landed or resumed.
"gogol cassette inject SRC DST" writes a new cassette DST with one injected agent
failure at attempt N of TASK, leaving SRC unchanged: --insert puts it before the
recorded attempt N (which becomes N+1, with the task's later attempts), --replace in
its place. KIND is rate-limit (with --resets-in DUR after the attempt's end),
rate-limit-no-reset, overloaded (a 529), stall, cut (the stream ends without its result
line; --exit N, default 1), bad-line (one line of the recorded stream unparsable) or
no-verdict (the verdict line removed); the last two only with --replace. The fault is
read with the task's frozen runner mapping first, and an injection a replay could not
follow is refused (a fault that ends the task needs --replace, one the task retries
needs --insert, and every recorded attempt must still fit max_attempts and
max_agent_runs). The replay compares the injected attempt on its outcome, class,
verdict and wait, accepts the changed prompts of later attempts of the task, and does
not compare what a fault that ends its task leaves unreached.
"gogol cassette rehash DIR" recomputes the file hashes of a cassette edited by hand
and marks it as edited; nothing else changes, and its replay says the recorded facts
were not updated by gogol.
"gogol prune" frees the disk space of finished runs: without --apply it
only reports, per run, what would be freed or why the run is skipped, and deletes
nothing. It removes only the guard copies (runs/<run>/guard/<task>.<n>/files) of
runs that cannot run again; manifests, review and rollback evidence, logs,
outputs, the journal, worktrees and branches stay ("gogol worktree remove" removes
worktrees). Succeeded runs are eligible; failed ones only with --include-failed,
which needs a run id or --older-than DUR (a Go duration or whole days, e.g. 14d,
measured from the run's finish). Each prune is recorded first as a run.pruned
event in the run's journal, shown by status; a pruned run cannot be resumed.
Running it again finishes an interrupted prune; a run already pruned frees nothing.
"gogol plan <provider> <spec-dir> --out DIR" writes a workflow and its prompts from a
specification, without running an agent: one agent task per group of the specification's
tasks.md that still has an unticked checkbox, in the file's order, into DIR/workflow.yaml
and DIR/prompts/. The built-in providers are openspec (an OpenSpec change directory, groups
"## N. Title") and speckit (a Spec Kit feature directory, phases "## Phase N: Title"). Another
format of the same shape is a provider file NAME.yaml in .gogol/providers/ of the current
directory or in the providers/ directory of the user's gogol config directory; a file there
shadows a built-in of its name. A provider file of version v3 may name a program that
reads the specification instead; plan runs it only with --allow-provider-exec, and
nothing else runs it. "gogol providers" lists the specification providers that
"gogol plan" can use and where each comes from. A profile (--profile FILE, default
.gogol/plan.yaml) states the runner, tools,
budget and checks of the generated tasks. The same inputs give the same files. Read them,
then run them with "gogol run". --force replaces a plan generated in DIR earlier.
` + groupNotes + `
Exit codes: 0 success, 1 run failed/cancelled/interrupted/needs_human or operation failed,
2 usage error, invalid workflow, or a resume decision that does not fit the run
(also: a worktree that cannot be made, resumed in, or removed as asked, a rollback
task without a worktree, a sandbox that cannot be set up, or a land refused before anything changed). For land: 0 landed
or already landed, 2 refused (also conflicts, a gate that did not pass, a base that moved
during the gate, git older than 2.38 for --squash/--merge), 1 an operation failed after
the checks (the message says what is left). For push: 0 pushed or already pushed, 2
refused before anything was sent (also a run that did not verify, or --open-pr without a
usable gh), 1 the transfer, the recording, the summary or the pull request failed (the
message says what is left).
For journal: 0 the chain verifies (and the saved head is in it), 1 the chain is broken
or the saved head is not found, 2 it cannot be checked (usage, no state, unknown run,
unreadable database, no chained event).
For report: 0 printed, 1 printed but the journal chain is broken (no head is given)
or stdout could not be written, 2 nothing printed (usage, unknown format, no state, unknown run, unreadable records).
For telemetry export: 0 printed or sent, 1 printed or sent but the journal chain is broken,
or stdout could not be written, or sending failed, 2 refused (usage, endpoint refused, an
incomplete run without --allow-incomplete, unknown run, unreadable records, invalid headers).
For verify: 0 verified, 1 mismatch found (a record, tree, boundary or re-run check
disagrees, or the journal is broken), 2 cannot verify (usage, unknown or running run,
no trusted workflow, a check that could not run or was flaky, a judged tree not
committed, a final tree never committed whose worktree is gone, a worktree that
changed while verify read it).
For run --replay: 0 the replayed run matches the recording in every compared fact (also
a failed run that fails as recorded), 1 a fact differs or an attempt failed because of the
cassette ("replay: ..."), 2 refused before a run was created (cassette invalid or changed,
unknown format, base commit missing, usage).
For cassette export: 0 written, 2 refused (usage, no state, unknown or running run, no
worktree, incomplete attempts without --allow-incomplete, DIR not empty), 1 writing failed
(nothing is left at DIR).
For cassette inject and cassette rehash: 0 written, 2 refused (usage, a cassette that does
not verify or cannot be re-hashed, an injection a replay could not follow, DST not empty),
1 writing failed (nothing is left at DST; rehash leaves the manifest as it was).
For prune: 0 the report or removal finished (also when runs were skipped), 1 a removal
failed (the message names it; run it again), 2 usage, an unknown run, or a named run
that is not eligible or is owned by another gogol process.
For plan: 0 the plan was written or nothing is left to plan, 2 refused before anything
was written (usage, an unknown provider, a specification or profile it cannot use, an
invalid generated workflow, a DIR it will not overwrite), 1 writing failed (DIR is as it was).
For doctor: 0 ready (warnings may be shown), 1 a check failed (the run would be
refused or fail), 2 usage or an invalid workflow (nothing else is checked).
For providers: 0 listed, 1 a provider file does not load or a provider directory cannot be
listed, 2 usage.
`

type env struct {
	stdout, stderr io.Writer
	// engines builds the engine of a command that runs one.
	engines engineMaker
}

// Run executes the CLI and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	// Before anything is started: a descriptor inherited from a group must
	// not reach a task.
	e := &env{stdout: stdout, stderr: stderr, engines: engineMaker{stderr: stderr, opLock: group.InheritedLock()}}
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return ExitUsage
	}
	cmd, rest := args[0], args[1:]
	if c, ok := findCommand(commands, cmd); ok {
		return c.run(e, ctx, rest)
	}
	fmt.Fprintf(stderr, "gogol: unknown command %q\n\n%s", cmd, usageText)
	return ExitUsage
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// parse parses flags that may appear before or after positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// defaultStateDir is $GOGOL_STATE_DIR, or a directory of the current
// one's own under $XDG_STATE_HOME (~/.local/state): outside the working
// directory, which agents may write (a task's state must not be editable by
// the agents it runs).
func defaultStateDir() string {
	if d := os.Getenv("GOGOL_STATE_DIR"); d != "" {
		return d
	}
	wd, err := os.Getwd()
	if err != nil {
		return ".gogol"
	}
	return stateDirFor(wd)
}

// stateDirFor is the state directory of the working directory wd when
// GOGOL_STATE_DIR does not name another: where a run started there keeps
// its state.
func stateDirFor(wd string) string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" || !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ".gogol"
		}
		base = filepath.Join(home, ".local", "state")
	}
	// The same directory reached through a symlink (/tmp is /private/tmp
	// on macOS) must find the same state.
	if real, err := filepath.EvalSymlinks(wd); err == nil {
		wd = real
	}
	sum := sha256.Sum256([]byte(wd))
	return filepath.Join(base, "gogol", filepath.Base(wd)+"-"+hex.EncodeToString(sum[:6]))
}

// command sets up a FlagSet with the shared flags.
type command struct {
	fs       *flag.FlagSet
	stateDir *string
	verbose  *bool
}

func (e *env) newCommand(name string, verbose bool) *command {
	fs := flag.NewFlagSet("gogol "+name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	c := &command{fs: fs, stateDir: new(string), verbose: new(bool)}
	if name != "validate" && name != "graph" && name != "runners" && name != "providers" {
		fs.StringVar(c.stateDir, "state-dir", defaultStateDir(), "state directory")
	}
	if verbose {
		fs.BoolVar(c.verbose, "v", false, "log task progress to stderr")
	}
	return c
}

// args parses and checks the number of positional arguments. ok=false means
// the caller must return code.
func (e *env) args(c *command, args []string, want int, usage string) (pos []string, code int, ok bool) {
	pos, err := parse(c.fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil, ExitOK, false
	}
	if err != nil {
		return nil, ExitUsage, false
	}
	if len(pos) != want {
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", usage)
		return nil, ExitUsage, false
	}
	return pos, 0, true
}

func (e *env) fail(format string, a ...any) int {
	fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
	return ExitFailure
}

func (e *env) warn(warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(e.stderr, "gogol: warning: %s\n", w)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// short abbreviates a commit hash.
func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// errNoState is the error of a command that reads state where there is
// none.
var errNoState = errors.New("no gogol runs recorded")

// noStateHint explains where state is kept when the default was used.
func noStateHint(stateDir string) string {
	if stateDir != defaultStateDir() {
		return ""
	}
	wd, _ := os.Getwd()
	return fmt.Sprintf(" (runs are kept per working directory, and this is %s: run gogol where the run started, or name its state with --state-dir)", wd)
}

// count is n and noun, plural unless n is 1.
func count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func nonEmpty(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}
