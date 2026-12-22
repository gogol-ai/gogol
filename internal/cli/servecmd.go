//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gogol-ai/gogol/internal/group"
	"github.com/gogol-ai/gogol/internal/journal"
	"github.com/gogol-ai/gogol/internal/localfs"
	"github.com/gogol-ai/gogol/internal/proc"
	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/serve"
	"github.com/gogol-ai/gogol/internal/workflow"
)

// serveCmd is gogol serve: the local console and API over the state
// directory.
func (e *env) serveCmd(ctx context.Context, args []string) int {
	c := e.newCommand("serve", false)
	addr := c.fs.String("addr", "", "listen on this loopback address, host:port (default 127.0.0.1 on a free port)")
	readOnly := c.fs.Bool("read-only", false, "offer no operation that changes a run: decisions are shown as commands to run in a terminal")
	open := c.fs.Bool("open", false, "open the console in the default browser")
	if _, code, ok := e.args(c, args, 0, "serve [--addr HOST:PORT] [--read-only] [--open]"); !ok {
		return code
	}
	if _, err := serve.ParseAddr(*addr); err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	stateDir, err := filepath.Abs(*c.stateDir)
	if err != nil {
		return e.fail("%v", err)
	}
	if err := localfs.Check(stateDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	}
	src := &serveSource{stateDir: stateDir, open: openServeStore}
	// A database of another schema stops the server before it serves: it
	// never migrates.
	if _, err := src.store(ctx); err != nil {
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		if isSchemaMismatch(err) {
			return ExitUsage
		}
		return ExitFailure
	}
	defer src.close()
	log := slog.New(slog.NewTextHandler(e.stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	err = serve.Run(ctx, serve.Config{
		StateDir: stateDir, Addr: *addr, ReadOnly: *readOnly, Version: Version, Source: src, Log: log,
		Ready: func(url string) {
			fmt.Fprintf(e.stdout, "Serving %s\nOpen %s\n(the token in the URL is required; it is also in %s, readable by you only. Ctrl-C stops the server.)\n",
				stateDir, url, filepath.Join(stateDir, "serve.json"))
			if *open {
				openBrowser(url, e.stderr)
			}
		},
	})
	var ue *serve.UsageError
	switch {
	case errors.As(err, &ue):
		fmt.Fprintf(e.stderr, "gogol: %v\n", err)
		return ExitUsage
	case err != nil:
		return e.fail("%v", err)
	}
	fmt.Fprintln(e.stdout, "Stopped serving")
	return ExitOK
}

// openBrowser starts the platform's opener with url, without a shell.
func openBrowser(url string, stderr interface{ Write([]byte) (int, error) }) {
	if err := proc.OpenURL(url); err != nil {
		fmt.Fprintf(stderr, "gogol: cannot open a browser (%v); open the URL above yourself\n", err)
	}
}

// The server reads through this and nothing else: no method of it writes.
var _ serve.Source = (*serveSource)(nil)

// serveSource is the server's Source over a read-only store: the records
// the CLI reads, rendered by the functions its commands print with.
type serveSource struct {
	stateDir string
	// open opens the database read-only (openServeStore).
	open func(ctx context.Context, path string) (serveStore, error)

	mu    sync.Mutex
	s     serveStore
	probe changeProbe
}

// store opens the database read-only on first use; nil, nil while there is
// none (no run was made yet).
func (src *serveSource) store(ctx context.Context) (serveStore, error) {
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.s != nil {
		return src.s, nil
	}
	s, err := src.open(ctx, filepath.Join(src.stateDir, "state.db"))
	if errors.Is(err, errNoDatabase) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	src.s = s
	return s, nil
}

func (src *serveSource) close() {
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.probe != nil {
		src.probe.Close()
	}
	if src.s != nil {
		src.s.Close()
	}
}

// notFound turns the store's "no such run" into the server's.
func notFound(err error, id string) error {
	if errors.Is(err, runmodel.ErrNotFound) {
		return fmt.Errorf("%w: run %q is not recorded", serve.ErrNotFound, id)
	}
	return err
}

// encode is what json.Encoder writes: the bytes gogol prints, newline
// included.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (src *serveSource) Runs(ctx context.Context, status string) ([]byte, error) {
	if status != "" && !slices.Contains(listStatuses, status) {
		return nil, fmt.Errorf("%w: unknown status %q; allowed: %s", serve.ErrBadRequest, status, strings.Join(listStatuses, ", "))
	}
	s, err := src.store(ctx)
	if err != nil {
		return nil, err
	}
	list := runList{SchemaVersion: 1, Runs: []runSummary{}}
	if s != nil {
		if list, err = buildRunList(ctx, s, src.stateDir, status); err != nil {
			return nil, err
		}
	}
	return encode(list)
}

// run opens the store or reports that no run exists.
func (src *serveSource) run(ctx context.Context, id string) (serveStore, error) {
	s, err := src.store(ctx)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("%w: run %q is not recorded", serve.ErrNotFound, id)
	}
	return s, nil
}

func (src *serveSource) Run(ctx context.Context, id string) ([]byte, error) {
	s, err := src.run(ctx, id)
	if err != nil {
		return nil, err
	}
	report, err := buildStatus(ctx, s, src.stateDir, id)
	if err != nil {
		return nil, notFound(err, id)
	}
	return encode(report)
}

func (src *serveSource) Report(ctx context.Context, id string) (string, error) {
	s, err := src.run(ctx, id)
	if err != nil {
		return "", err
	}
	var r *runReport
	err = s.InSnapshot(ctx, func(v runReader) error {
		var err error
		r, err = gatherReport(ctx, v, id)
		return err
	})
	if err != nil {
		return "", notFound(err, id)
	}
	var b strings.Builder
	r.markdown(&b)
	return b.String(), nil
}

func (src *serveSource) Groups(ctx context.Context) ([]byte, error) {
	s, err := src.store(ctx)
	if err != nil {
		return nil, err
	}
	var gs []group.Summary
	if s != nil {
		if gs, err = s.ListGroups(ctx); err != nil {
			return nil, err
		}
	}
	return encode(buildGroupList(gs))
}

// Group is gogol group status as JSON. The members' runs are read from
// their own state directories, read-only: the server writes no state, a
// member's included.
func (src *serveSource) Group(ctx context.Context, id string) ([]byte, error) {
	s, err := src.store(ctx)
	if err != nil {
		return nil, err
	}
	missing := fmt.Errorf("%w: group %q is not recorded", serve.ErrNotFound, id)
	if s == nil {
		return nil, missing
	}
	// The group's rows and its journal come from one snapshot, so a group
	// resume or land committing meanwhile is seen whole or not at all. The
	// members' runs are in their own databases, read after it.
	var g *group.Group
	var chain fixedChain
	err = s.InServeSnapshot(ctx, func(s serveStore) error {
		var err error
		if g, err = s.GetGroup(ctx, id); err != nil {
			return err
		}
		chain, err = s.GroupChainEntries(ctx, id)
		return err
	})
	if errors.Is(err, runmodel.ErrNotFound) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	v, err := buildGroupStatus(ctx, chain, g, readMemberReadOnly)
	if err != nil {
		return nil, err
	}
	return encode(v)
}

// fixedChain is a group journal already read.
type fixedChain []journal.Entry

func (c fixedChain) GroupChainEntries(context.Context, string) ([]journal.Entry, error) {
	return c, nil
}

// runGraph is a run's task graph from its stored workflow snapshot, in the
// order gogol graph prints the workflow: each task after its dependencies.
type runGraph struct {
	SchemaVersion int         `json:"schema_version"`
	RunID         string      `json:"run_id"`
	Workflow      string      `json:"workflow"`
	MaxParallel   int         `json:"max_parallel"`
	Tasks         []graphTask `json:"tasks"`
}

type graphTask struct {
	ID        string   `json:"id"`
	DependsOn []string `json:"depends_on"`
	// Trigger is the effective trigger rule; AlwaysRun as gogol graph
	// marks it.
	Trigger   string `json:"trigger"`
	AlwaysRun bool   `json:"always_run,omitempty"`
}

func (src *serveSource) Graph(ctx context.Context, id string) ([]byte, error) {
	s, err := src.run(ctx, id)
	if err != nil {
		return nil, err
	}
	run, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, notFound(err, id)
	}
	var wf workflow.Workflow
	if err := json.Unmarshal(run.Snapshot, &wf); err != nil {
		return nil, fmt.Errorf("decode the workflow snapshot of run %s: %w", id, err)
	}
	order, err := graphOrder(&wf)
	if err != nil {
		return nil, err
	}
	g := runGraph{SchemaVersion: 1, RunID: id, Workflow: wf.Name, MaxParallel: wf.MaxParallel, Tasks: make([]graphTask, 0, len(order))}
	for _, t := range order {
		g.Tasks = append(g.Tasks, graphTask{ID: t.ID, DependsOn: append([]string{}, t.DependsOn...), Trigger: t.Rule(), AlwaysRun: t.AlwaysRun})
	}
	return encode(g)
}

// journalSummary is the stored journal of a run as the API returns it; with
// a verification when the chain was recomputed (gogol journal's check).
type journalSummary struct {
	SchemaVersion   int                  `json:"schema_version"`
	RunID           string               `json:"run_id"`
	Events          int                  `json:"events"`
	UnchainedEvents int                  `json:"unchained_events"`
	Head            string               `json:"head"`
	Verification    *journalVerification `json:"verification,omitempty"`
}

// journalVerification is the chain recomputed from the stored events, as
// gogol journal checks it.
type journalVerification struct {
	// Verified: the chain verifies. False with Unchained: none of the
	// events is chained (recorded before journal chaining), so it cannot be
	// checked.
	Verified  bool `json:"verified"`
	Unchained bool `json:"unchained,omitempty"`
	Events    int  `json:"events"`
	// BeforeChaining events predate chaining; SealSeq is the first chained
	// one then.
	BeforeChaining int   `json:"before_chaining"`
	SealSeq        int64 `json:"seal_seq,omitempty"`
	// Head is the recomputed head ("" when nothing is chained or the chain
	// breaks).
	Head  string        `json:"head"`
	Break *journalBreak `json:"break,omitempty"`
}

// journalBreak is the first event that breaks the chain.
type journalBreak struct {
	Seq    int64  `json:"seq"`
	Type   string `json:"type"`
	TaskID string `json:"task_id,omitempty"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	// Text is the line gogol journal prints after "broken at".
	Text string `json:"text"`
}

func (src *serveSource) Journal(ctx context.Context, id string, verify bool) ([]byte, error) {
	s, err := src.run(ctx, id)
	if err != nil {
		return nil, err
	}
	out := journalSummary{SchemaVersion: 1, RunID: id}
	// One snapshot: the summary and the recomputed chain are of one state.
	err = s.InServeSnapshot(ctx, func(v serveStore) error {
		if _, err := v.GetRun(ctx, id); err != nil {
			return notFound(err, id)
		}
		var err error
		if out.Events, out.UnchainedEvents, out.Head, err = v.JournalSummary(ctx, id); err != nil {
			return err
		}
		if !verify {
			return nil
		}
		es, err := v.ChainEntries(ctx, id)
		if err != nil {
			return err
		}
		out.Verification = verification(journal.Verify(es))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return encode(out)
}

// verification is what gogol journal says of a chain, as JSON.
func verification(r journal.Report) *journalVerification {
	v := &journalVerification{Events: r.Total, BeforeChaining: r.Old, Unchained: r.Unchained()}
	if r.Old > 0 && !v.Unchained {
		v.SealSeq = r.SealSeq
	}
	if b := r.Break; b != nil {
		v.Break = &journalBreak{Seq: b.Seq, Type: b.Type, TaskID: b.TaskID, Kind: string(b.Kind), Detail: b.Detail, Text: b.String()}
		return v
	}
	if !v.Unchained {
		v.Verified, v.Head = true, r.Head
	}
	return v
}

func (src *serveSource) Log(ctx context.Context, run, task string, n int, stream string) (serve.LogRef, error) {
	var ref serve.LogRef
	s, err := src.run(ctx, run)
	if err != nil {
		return ref, err
	}
	if _, err := s.GetRun(ctx, run); err != nil {
		return ref, notFound(err, run)
	}
	atts, err := s.Attempts(ctx, run, task)
	if err != nil {
		return ref, err
	}
	i := slices.IndexFunc(atts, func(a runmodel.AttemptRecord) bool { return a.N == n })
	if i < 0 {
		return ref, fmt.Errorf("%w: task %q of run %s has no attempt %d", serve.ErrNotFound, task, run, n)
	}
	a := atts[i]
	ref.Running = a.FinishedAt == nil
	missing := fmt.Errorf("%w: attempt %d of task %q has no log %q", serve.ErrNotFound, n, task, stream)
	pick := func(out, errPath, which string) error {
		switch which {
		case "stdout":
			ref.Rel = out
		case "stderr":
			ref.Rel = errPath
		default:
			return fmt.Errorf("%w: unknown log stream %q", serve.ErrBadRequest, stream)
		}
		if ref.Rel == "" {
			return missing
		}
		return nil
	}
	switch {
	case stream == "stdout" || stream == "stderr":
		ref.Truncated = a.Truncated
		return ref, pick(a.StdoutPath, a.StderrPath, stream)
	case strings.HasPrefix(stream, "review/"):
		if a.Review == nil {
			return ref, missing
		}
		ref.Running = false
		return ref, pick(a.Review.StdoutPath, a.Review.StderrPath, strings.TrimPrefix(stream, "review/"))
	case strings.HasPrefix(stream, "probe/"):
		if a.Probe == nil {
			return ref, missing
		}
		ref.Running = false
		return ref, pick(a.Probe.StdoutPath, a.Probe.StderrPath, strings.TrimPrefix(stream, "probe/"))
	case strings.HasPrefix(stream, "check/"):
		name, which, ok := cutLast(strings.TrimPrefix(stream, "check/"), "/")
		if !ok {
			return ref, fmt.Errorf("%w: a check's log is check/<name>/stdout or check/<name>/stderr", serve.ErrBadRequest)
		}
		checks, err := s.Checks(ctx, a.ID)
		if err != nil {
			return ref, err
		}
		j := slices.IndexFunc(checks, func(c runmodel.CheckRecord) bool { return c.Name == name })
		if j < 0 {
			return ref, missing
		}
		ref.Running = false
		return ref, pick(checks[j].StdoutPath, checks[j].StderrPath, which)
	}
	return ref, fmt.Errorf("%w: unknown log stream %q", serve.ErrBadRequest, stream)
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i <= 0 {
		return "", "", false
	}
	return s[:i], s[i+len(sep):], true
}

func (src *serveSource) EventsAfter(ctx context.Context, run string, after int64, limit int) ([]serve.Event, error) {
	s, err := src.run(ctx, run)
	if err != nil {
		return nil, err
	}
	evs, err := s.EventsAfter(ctx, run, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]serve.Event, 0, len(evs))
	for _, ev := range evs {
		payload := json.RawMessage(ev.Payload)
		if !json.Valid(payload) {
			payload, _ = json.Marshal(ev.Payload)
		}
		out = append(out, serve.Event{Seq: ev.Seq, Type: ev.Type, TaskID: ev.TaskID, At: ev.At, Payload: payload, Hash: ev.Hash})
	}
	return out, nil
}

func (src *serveSource) Changed(ctx context.Context) (bool, error) {
	s, err := src.store(ctx)
	if err != nil || s == nil {
		// Until a run creates the database there is nothing to see; once
		// it exists the next call opens it and reports a change.
		return false, err
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.probe == nil {
		if src.probe, err = s.NewChangeProbe(ctx); err != nil {
			return false, err
		}
	}
	return src.probe.Changed(ctx)
}
