//go:build unix

package serve

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	maxLogRange     = 1 << 20
	defaultLogRange = 64 << 10
)

// log serves a range of an attempt's stored log. The bytes
// are sent as they are; X-Gogol-Size, X-Gogol-Truncated and
// X-Gogol-Attempt say how large the log is now, whether the cap cut it,
// and whether the attempt still runs.
func (s *server) log(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	task := r.PathValue("task")
	n, err := strconv.Atoi(r.PathValue("n"))
	if !ValidID(task) || err != nil || n < 1 {
		apiError(w, http.StatusBadRequest, "bad_request", "not a task id or attempt number")
		return
	}
	q := r.URL.Query()
	offset, limit := int64(0), int64(defaultLogRange)
	if v := q.Get("offset"); v != "" {
		if offset, err = strconv.ParseInt(v, 10, 64); err != nil || offset < 0 {
			apiError(w, http.StatusBadRequest, "bad_request", "offset must be a non-negative integer")
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.ParseInt(v, 10, 64); err != nil || limit < 1 || limit > maxLogRange {
			apiError(w, http.StatusBadRequest, "bad_request", "limit must be from 1 to 1048576")
			return
		}
	}
	ref, err := s.cfg.Source.Log(r.Context(), id, task, n, r.PathValue("stream"))
	if err != nil {
		s.sourceError(w, err, "log_not_found")
		return
	}
	f, err := openLog(s.cfg.StateDir, id, ref.Rel)
	if err != nil {
		s.cfg.Log.Warn("serve: log refused", "run", id, "task", task, "attempt", n, "path", ref.Rel, "err", err)
		apiError(w, http.StatusInternalServerError, "log_unavailable", "the log cannot be read: "+err.Error())
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		apiError(w, http.StatusInternalServerError, "log_unavailable", err.Error())
		return
	}
	size := fi.Size()
	var body []byte
	if offset < size {
		body = make([]byte, min(limit, size-offset))
		k, err := f.ReadAt(body, offset)
		if err != nil && !errors.Is(err, io.EOF) {
			apiError(w, http.StatusInternalServerError, "log_unavailable", err.Error())
			return
		}
		body = body[:k]
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Gogol-Size", strconv.FormatInt(size, 10))
	h.Set("X-Gogol-Truncated", strconv.FormatBool(ref.Truncated))
	state := "finished"
	if ref.Running {
		state = "running"
	}
	h.Set("X-Gogol-Attempt", state)
	_, _ = w.Write(body)
}

// errEscapes is a stored log path outside the run's directory.
var errEscapes = errors.New("the stored path is not inside the run's directory")

// openLog opens rel (relative to the state directory) for reading, only
// inside <state>/runs/<run>/ and only as a regular file:
//
//   - lexically, the path must have no ".." component and, cleaned, be
//     under the run's directory: gogol writes these paths itself, so anything
//     else is a damaged or altered record;
//   - the run's directory is reached from the state directory, the one
//     trusted root: runs/ and runs/<run>/ must be directories, not links
//     (os.OpenRoot would follow a link at the root it opens), and the root
//     opened inside the state directory must be the directory inspected;
//   - on the file system, an os.Root at the run's directory refuses any
//     open that would leave it, also through a symbolic link in the file or
//     a parent; a link that stays inside is followed;
//   - the open is non-blocking, so a FIFO without a writer does not hang
//     the request, and the type is checked on the open descriptor, which
//     nothing can swap afterwards.
func openLog(stateDir, run, rel string) (*os.File, error) {
	if rel == "" || filepath.IsAbs(rel) || slices.Contains(strings.Split(rel, string(filepath.Separator)), "..") {
		return nil, errEscapes
	}
	inRun, err := filepath.Rel(filepath.Join("runs", run), filepath.Clean(rel))
	if err != nil || filepath.IsAbs(inRun) || slices.Contains(strings.Split(inRun, string(filepath.Separator)), "..") || inRun == "." {
		return nil, errEscapes
	}
	root, err := runRoot(stateDir, run)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(inRun, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("not a regular file")
	}
	return f, nil
}

// errLinkedRun is a run directory, or runs/, that is not a plain directory.
var errLinkedRun = errors.New("the run's directory is not a plain directory inside the state directory")

// runRoot opens <state>/runs/<run> as an os.Root without following a link
// at runs/ or at the run's directory.
func runRoot(stateDir, run string) (*os.Root, error) {
	state, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	var want os.FileInfo
	for _, p := range []string{"runs", filepath.Join("runs", run)} {
		fi, err := state.Lstat(p)
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() { // a link is not a directory to Lstat
			return nil, errLinkedRun
		}
		want = fi
	}
	root, err := state.OpenRoot(filepath.Join("runs", run))
	if err != nil {
		return nil, err
	}
	// Swapped for a link between the check and the open: the open stayed
	// in the state directory, and this tells it from the directory checked.
	got, err := root.Stat(".")
	if err != nil || !os.SameFile(want, got) {
		root.Close()
		return nil, errLinkedRun
	}
	return root, nil
}
