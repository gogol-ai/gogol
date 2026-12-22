//go:build unix

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/gogol-ai/gogol/internal/adapters/local"
	"github.com/gogol-ai/gogol/internal/adapters/verifyenv"
	"github.com/gogol-ai/gogol/internal/engine"
	"github.com/gogol-ai/gogol/internal/executor/agent"
	"github.com/gogol-ai/gogol/internal/forge"
	"github.com/gogol-ai/gogol/internal/forge/github"
	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/localfs"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/runner"
	"github.com/gogol-ai/gogol/internal/storage/sqlite"
	"github.com/gogol-ai/gogol/internal/verify"
	"github.com/gogol-ai/gogol/internal/workflow"
	"github.com/gogol-ai/gogol/internal/workflowfile"
	"github.com/gogol-ai/gogol/internal/worktree"
)

// loadWorkflow parses a workflow file and resolves its agent tasks: runners
// come from runners/ next to the file, the user's config directory and the
// built-ins, and prompt files and result schemas are read relative to the file. Every problem
// is reported in one *workflow.ValidationError. warnings name requested
// capabilities that runners cannot express and agent tasks whose success
// rests on the agent's word (workflow.Warnings); they never fail the load.
func loadWorkflow(path string) (w *workflow.Workflow, warnings []string, err error) {
	w, warnings, _, err = loadWorkflowFrom(path)
	return w, warnings, err
}

// loadWorkflowFrom is loadWorkflow that also returns the SHA-256 of the
// bytes it parsed, read once.
func loadWorkflowFrom(path string) (w *workflow.Workflow, warnings []string, sum string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, "", err
	}
	digest := sha256.Sum256(data)
	sum = hex.EncodeToString(digest[:])
	if w, err = workflowfile.Parse(bytes.NewReader(data)); err != nil {
		return nil, nil, sum, err
	}
	warnings, problems := runner.Prepare(w, filepath.Dir(path), runner.ForWorkflow(path))
	// Result schemas are read and frozen into the workflow, like prompts.
	problems = append(problems, workflowfile.LoadSchemas(w, filepath.Dir(path))...)
	warnings = append(warnings, workflow.Warnings(w)...)
	if len(problems) > 0 {
		return nil, warnings, sum, &workflow.ValidationError{Problems: problems}
	}
	return w, warnings, sum, nil
}

// workflowSource is where a run's workflow file is: its path
// relative to the top of the git work tree of its own directory, "" when
// it is in none, and the digest of the bytes parsed.
func workflowSource(ctx context.Context, path, sum string) runmodel.WorkflowSource {
	src := runmodel.WorkflowSource{SHA256: sum}
	abs, err := filepath.Abs(path)
	if err != nil {
		return src
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		abs = r
	}
	top, err := worktree.TopLevel(ctx, filepath.Dir(abs))
	if err != nil {
		return src
	}
	if r, err := filepath.EvalSymlinks(top); err == nil {
		top = r
	}
	if rel, err := filepath.Rel(top, abs); err == nil && filepath.IsLocal(rel) {
		src.File = filepath.ToSlash(rel)
	}
	return src
}

func openStore(ctx context.Context, stateDir string, create bool) (*sqlite.Store, string, error) {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, "", err
	}
	db := filepath.Join(abs, "state.db")
	if create {
		_, statErr := os.Stat(abs)
		_, dbErr := os.Stat(db)
		if err := os.MkdirAll(abs, 0o700); err != nil {
			return nil, "", fmt.Errorf("create state directory: %w", err)
		}
		// State an earlier version left is made private too (its logs stay
		// as they were, out of reach in the directory); any other existing
		// directory the user named is left as it is.
		if statErr == nil && dbErr == nil {
			if err := os.Chmod(abs, 0o700); err != nil {
				return nil, "", fmt.Errorf("state directory: %w", err)
			}
		}
	} else if _, err := os.Stat(db); err != nil {
		return nil, "", fmt.Errorf("%w in %s%s", errNoState, abs, noStateHint(stateDir))
	}
	if err := localfs.Check(abs); err != nil {
		return nil, "", err
	}
	s, err := sqlite.Open(ctx, db)
	return s, abs, err
}

// engineMaker builds the engines of one command: it holds what an engine
// is given besides the store, and nothing else of the command.
type engineMaker struct {
	// stderr is where the engine's log goes.
	stderr io.Writer
	// opLock is the operation lock this command was started with by a
	// group, nil otherwise; the receipt of the command is written to it.
	opLock *os.File
}

func (m engineMaker) newEngine(s engine.Store, stateDir string, verbose bool) *engine.Engine {
	return m.newEngineWith(s, stateDir, verbose, nil)
}

// newEngineWith is newEngine whose agent executor, if rp is set, serves
// every attempt from a cassette.
func (m engineMaker) newEngineWith(s engine.Store, stateDir string, verbose bool, rp agent.Replayer) *engine.Engine {
	level := slog.LevelWarn
	if verbose {
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if !verbose {
		// Warnings only: without the timestamp, which -v's progress needs.
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		}
	}
	log := slog.New(slog.NewTextHandler(m.stderr, opts))
	execs := buildExecutors(implementations, executorSettings{replay: rp})
	c := localCollaborators()
	if m.opLock != nil {
		// Started by a group: leave the receipt of what this command did to
		// the run in the operation's lock file.
		c.Ownership = func(runID, head string, end bool) { group.WriteReceipt(m.opLock, runID, head, end) }
	}
	return engine.New(s, engine.Executors{ByType: execs.byType, Checks: execs.checks, Reviewer: execs.reviewer}, stateDir, log, c)
}

// localCollaborators are what an engine of this command reaches outside
// it through: git and the file system, the hosting services gogol knows,
// this machine's processes, the setup's command and the runners frozen
// into a run's workflow. The engine chooses none of them.
func localCollaborators() engine.Collaborators { return local.Collaborators(hostingServices()) }

// hostingServices are the services gogol push can open a pull request on:
// the one place that lists them.
func hostingServices() *forge.Registry { return forge.NewRegistry(github.GitHub{}) }

// verifyDeps are the collaborators of gogol verify and of the gates of
// land and push on this machine: git, the file system's trees, the setup's
// command and the operating system's sandbox (package verifyenv).
func verifyDeps(s verify.Store, stateDir string) verify.Deps {
	return verify.Deps{
		Store: s, StateDir: stateDir, Shell: checksExecutor(), Version: Version,
		Repo: verifyenv.Repo(), Trees: verifyenv.Trees(), Setup: verifyenv.Setup(), Sandbox: verifyenv.Sandbox(),
		Now: time.Now,
	}
}
