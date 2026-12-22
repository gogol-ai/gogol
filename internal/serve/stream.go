//go:build unix

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Stream timing and bounds; variables so that tests can
// shorten them.
var (
	pollInterval  = 500 * time.Millisecond
	statusRefresh = 2 * time.Second // status of watched runs rebuilt even without a database change: orchestrator presence is not in the database
	keepAlive     = 15 * time.Second
	writeDeadline = 10 * time.Second
)

const (
	maxStreams = 32
	eventBatch = 256
)

// hub is the one poller of a server. It carries no events: it wakes the
// streams of runs whose database changed and publishes the latest status
// of every watched run with a version. Each stream reads its events from
// the database itself, by its own cursor, so SQLite stays the only source
// of their order.
//
// Every status a stream sends comes from publish, the first one included:
// reads of the status and their publication are serialized (readMu), so a
// newer version is always a later read and no stream is sent a status
// older than one it has.
type hub struct {
	src Source
	log *slog.Logger

	readMu sync.Mutex // held across a status read and its publication

	mu      sync.Mutex
	subs    map[*sub]struct{}
	status  map[string]published
	version uint64
}

type published struct {
	version uint64
	body    []byte
}

type sub struct {
	run  string
	wake chan struct{} // 1 slot: signals coalesce
}

func newHub(src Source, log *slog.Logger) *hub {
	return &hub{src: src, log: log, subs: map[*sub]struct{}{}, status: map[string]published{}}
}

// add registers a stream, or reports false at the limit.
func (h *hub) add(run string) (*sub, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) >= maxStreams {
		return nil, false
	}
	s := &sub{run: run, wake: make(chan struct{}, 1)}
	h.subs[s] = struct{}{}
	return s, true
}

func (h *hub) remove(s *sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, s)
	for o := range h.subs {
		if o.run == s.run {
			return
		}
	}
	delete(h.status, s.run)
}

// latest is the run's last published status, if any.
func (h *hub) latest(run string) (published, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.status[run]
	return p, ok
}

func (h *hub) watched() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for s := range h.subs {
		if !seen[s.run] {
			seen[s.run] = true
			out = append(out, s.run)
		}
	}
	return out
}

// signal wakes the streams of run ("" wakes every stream).
func (h *hub) signal(run string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if run == "" || s.run == run {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}
}

func (h *hub) run(ctx context.Context) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	lastRefresh := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		changed, err := h.src.Changed(ctx)
		if err != nil {
			h.log.Warn("serve: change probe failed", "err", err)
			changed = true
		}
		refresh := time.Since(lastRefresh) >= statusRefresh
		if !changed && !refresh {
			continue
		}
		if refresh {
			lastRefresh = time.Now()
		}
		if changed {
			h.signal("")
		}
		for _, run := range h.watched() {
			_, _ = h.publish(ctx, run)
		}
	}
}

// publish reads a run's status and, when it differs from the one
// published, publishes it with a new version and wakes its streams. It
// returns the run's published status after the read. A run nobody follows
// any more (its last stream left during the read) is not stored.
func (h *hub) publish(ctx context.Context, run string) (published, error) {
	h.readMu.Lock()
	defer h.readMu.Unlock()
	body, err := h.src.Run(ctx, run)
	if err != nil {
		return published{}, err
	}
	h.mu.Lock()
	followed := false
	for s := range h.subs {
		if s.run == run {
			followed = true
			break
		}
	}
	old, ok := h.status[run]
	switch {
	case !followed:
		h.mu.Unlock()
		return published{body: body}, nil
	case ok && bytes.Equal(old.body, body):
		h.mu.Unlock()
		return old, nil
	}
	h.version++
	p := published{version: h.version, body: body}
	h.status[run] = p
	h.mu.Unlock()
	h.signal(run)
	return p, nil
}

// events serves a run's stream: the current status first, then
// every journal event after the cursor, each with its sequence number as
// id, then status messages (without id) whenever the status changes.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	var cursor int64
	after := r.URL.Query().Get("after")
	if after == "" {
		after = r.Header.Get("Last-Event-ID")
	}
	if after != "" {
		var err error
		if cursor, err = strconv.ParseInt(after, 10, 64); err != nil || cursor < 0 {
			apiError(w, http.StatusBadRequest, "bad_request", "after must be a non-negative event sequence number")
			return
		}
	}
	ctx := r.Context()
	// Registered first, so the hub stores what it reads for this run; the
	// first status is a publication like every later one (see hub).
	sb, ok := s.hub.add(id)
	if !ok {
		apiError(w, http.StatusServiceUnavailable, "too_many_streams", fmt.Sprintf("at most %d streams are served at once", maxStreams))
		return
	}
	defer s.hub.remove(sb)
	first, err := s.hub.publish(ctx, id)
	if err != nil {
		s.sourceError(w, err, "run_not_found")
		return
	}
	sentVersion, status := first.version, first.body
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	write := func(msg string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
		if _, err := w.Write([]byte(msg)); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !write("event: status\ndata: " + string(bytes.TrimSpace(status)) + "\n\n") {
		return
	}
	// The first pass reads at once; later ones when woken.
	select {
	case sb.wake <- struct{}{}:
	default:
	}
	alive := time.NewTicker(keepAlive)
	defer alive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-alive.C:
			if !write(": keep-alive\n\n") {
				return
			}
			continue
		case <-sb.wake:
		}
		// Events: read and sent by this goroutine alone, batch after batch,
		// until the database has nothing after the cursor. An event
		// committed meanwhile is read by the next batch, once.
		for {
			evs, err := s.cfg.Source.EventsAfter(ctx, id, cursor, eventBatch)
			if err != nil {
				s.cfg.Log.Warn("serve: read events", "run", id, "err", err)
				return
			}
			for _, ev := range evs {
				b, _ := json.Marshal(ev)
				if !write("id: " + strconv.FormatInt(ev.Seq, 10) + "\nevent: journal\ndata: " + string(b) + "\n\n") {
					return
				}
				cursor = ev.Seq
			}
			if len(evs) < eventBatch {
				break
			}
		}
		if p, ok := s.hub.latest(id); ok && p.version > sentVersion {
			sentVersion = p.version
			if !write("event: status\ndata: " + string(bytes.TrimSpace(p.body)) + "\n\n") {
				return
			}
		}
	}
}
