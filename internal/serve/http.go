//go:build unix

package serve

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/gogol-ai/gogol/web"
)

// csp allows scripts, styles and requests of the server's own origin only:
// no inline script, no frames, no forms.
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

const maxBody = 64 << 10

type server struct {
	cfg   Config
	token []byte
	hosts map[string]bool // Host values accepted
	hub   *hub
	ops   *ops
}

func newHandler(cfg Config, token string, addr *net.TCPAddr, h *hub, o *ops) http.Handler {
	port := strconv.Itoa(addr.Port)
	s := &server{
		cfg: cfg, token: []byte(token), hub: h, ops: o,
		hosts: map[string]bool{addr.String(): true, "localhost:" + port: true},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/server", s.info)
	mux.HandleFunc("GET /api/v1/runs", s.runs)
	mux.HandleFunc("GET /api/v1/runs/{run}", s.run)
	mux.HandleFunc("GET /api/v1/runs/{run}/report", s.report)
	mux.HandleFunc("GET /api/v1/runs/{run}/journal", s.journal)
	mux.HandleFunc("GET /api/v1/runs/{run}/graph", s.graph)
	mux.HandleFunc("GET /api/v1/runs/{run}/events", s.events)
	mux.HandleFunc("GET /api/v1/runs/{run}/tasks/{task}/attempts/{n}/logs/{stream...}", s.log)
	mux.HandleFunc("POST /api/v1/runs/{run}/resume", s.resume)
	mux.HandleFunc("GET /api/v1/groups", s.groups)
	mux.HandleFunc("GET /api/v1/groups/{group}", s.group)
	mux.HandleFunc("GET /api/v1/operations/{op}", s.operation)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, http.StatusNotFound, "not_found", "no such endpoint")
	})
	files := http.FileServerFS(web.FS)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Checked again on every load: a newer gogol serves newer files.
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	return s.guard(mux)
}

// guard applies the access rules to every request: headers, Host, and for
// the API the token and the Origin.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// DNS rebinding: a page of another name that resolves to this
		// address must not reach it, with or without a token.
		if !s.hosts[r.Host] {
			apiError(w, http.StatusForbidden, "forbidden_host", "the Host header does not name this server")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// Same origin as the request, whose Host names this server:
			// a console opened as localhost posts as localhost.
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
				apiError(w, http.StatusForbidden, "forbidden_origin", "requests from another origin are refused")
				return
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
			if !s.authorized(r) {
				apiError(w, http.StatusUnauthorized, "unauthorized", "send the token gogol serve printed as Authorization: Bearer TOKEN")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), s.token) == 1
}

// apiError writes the JSON error shape: a stable code and a message.
func apiError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		SchemaVersion int    `json:"schema_version"`
		Error         string `json:"error"`
		Message       string `json:"message"`
	}{1, code, msg})
}

// sourceError maps a Source error to an answer; notFound is the code of a
// missing object.
func (s *server) sourceError(w http.ResponseWriter, err error, notFound string) {
	switch {
	case errors.Is(err, ErrNotFound):
		apiError(w, http.StatusNotFound, notFound, strings.TrimPrefix(err.Error(), ErrNotFound.Error()+": "))
	case errors.Is(err, ErrBadRequest):
		apiError(w, http.StatusBadRequest, "bad_request", strings.TrimPrefix(err.Error(), ErrBadRequest.Error()+": "))
	default:
		s.cfg.Log.Warn("serve: read failed", "err", err)
		apiError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// runID reads and checks the {run} path value.
func runID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("run")
	if !ValidID(id) {
		apiError(w, http.StatusBadRequest, "bad_request", "not a run id")
		return "", false
	}
	return id, true
}

// info describes the server: what the console needs to show commands a
// person can paste (the state directory) and whether it may offer changes.
func (s *server) info(w http.ResponseWriter, r *http.Request) {
	b, _ := json.Marshal(struct {
		SchemaVersion int    `json:"schema_version"`
		StateDir      string `json:"state_dir"`
		ReadOnly      bool   `json:"read_only"`
		Version       string `json:"version"`
	}{1, s.cfg.StateDir, s.cfg.ReadOnly, s.cfg.Version})
	writeJSON(w, append(b, '\n'))
}

func (s *server) runs(w http.ResponseWriter, r *http.Request) {
	b, err := s.cfg.Source.Runs(r.Context(), r.URL.Query().Get("status"))
	if err != nil {
		s.sourceError(w, err, "not_found")
		return
	}
	writeJSON(w, b)
}

func (s *server) run(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	b, err := s.cfg.Source.Run(r.Context(), id)
	if err != nil {
		s.sourceError(w, err, "run_not_found")
		return
	}
	writeJSON(w, b)
}

func (s *server) report(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	md, err := s.cfg.Source.Report(r.Context(), id)
	if err != nil {
		s.sourceError(w, err, "run_not_found")
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = w.Write([]byte(md))
}

func (s *server) groups(w http.ResponseWriter, r *http.Request) {
	b, err := s.cfg.Source.Groups(r.Context())
	if err != nil {
		s.sourceError(w, err, "not_found")
		return
	}
	writeJSON(w, b)
}

// group is one group's status. Groups are read only: no endpoint changes
// one.
func (s *server) group(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("group")
	if !ValidID(id) {
		apiError(w, http.StatusBadRequest, "bad_request", "not a group id")
		return
	}
	b, err := s.cfg.Source.Group(r.Context(), id)
	if err != nil {
		s.sourceError(w, err, "group_not_found")
		return
	}
	writeJSON(w, b)
}

func (s *server) graph(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	b, err := s.cfg.Source.Graph(r.Context(), id)
	if err != nil {
		s.sourceError(w, err, "run_not_found")
		return
	}
	writeJSON(w, b)
}

func (s *server) journal(w http.ResponseWriter, r *http.Request) {
	id, ok := runID(w, r)
	if !ok {
		return
	}
	var verify bool
	switch r.URL.Query().Get("verify") {
	case "", "0":
	case "1":
		verify = true
	default:
		apiError(w, http.StatusBadRequest, "bad_request", "verify is 1 (recompute the chain) or 0")
		return
	}
	b, err := s.cfg.Source.Journal(r.Context(), id, verify)
	if err != nil {
		s.sourceError(w, err, "run_not_found")
		return
	}
	writeJSON(w, b)
}

// resume hands the decisions to gogol resume, at most once per idempotency
// key, and answers from its acknowledgement.
func (s *server) resume(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ReadOnly {
		apiError(w, http.StatusForbidden, "read_only", "this server was started with --read-only: decide in a terminal with gogol resume")
		return
	}
	id, ok := runID(w, r)
	if !ok {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !validKey(key) {
		apiError(w, http.StatusBadRequest, "idempotency_key_required", "send an Idempotency-Key header of 1 to 128 printable ASCII characters, a new one for each decision")
		return
	}
	req, err := DecodeResumeRequest(r.Body)
	if err != nil {
		var re *requestError
		if errors.As(err, &re) {
			apiError(w, http.StatusBadRequest, re.code, re.msg)
			return
		}
		apiError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	op, err := s.ops.launch(id, key, req)
	if errors.Is(err, errIdempotencyConflict) {
		v, verr := s.ops.view(op)
		if verr != nil {
			apiError(w, http.StatusConflict, "idempotency_conflict", "this Idempotency-Key was used for another request")
			return
		}
		v.Error, v.Message = "idempotency_conflict", "this Idempotency-Key was used for another request; send a new key for a new decision"
		writeOperation(w, http.StatusConflict, v)
		return
	}
	if err != nil {
		s.cfg.Log.Warn("serve: launch gogol resume", "run", id, "err", err)
		apiError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	v, err := s.ops.wait(r.Context(), op)
	if err != nil {
		// Launched, or launched before under this key: its outcome cannot be
		// read now, which is never "nothing changed". The operation is
		// named so the client can ask about it again.
		s.cfg.Log.Warn("serve: read an operation", "operation", op, "err", err)
		writeOperation(w, http.StatusInternalServerError, Operation{
			SchemaVersion: 1, Error: "resume_outcome_unknown",
			Message:   "the outcome of gogol resume cannot be read now (" + err.Error() + "); some decisions may have been applied: ask about the operation again, or look at the run",
			Operation: op, RunID: id, DecisionState: DecisionUnknown, ProcessState: ProcessUnknown,
		})
		return
	}
	status := http.StatusAccepted
	switch v.DecisionState {
	case DecisionRefused:
		v.Message = v.ackMessage
		switch v.RefusalReason {
		case RefusalStaleState:
			status, v.Error = http.StatusConflict, "stale_state"
		case RefusalRunOwned:
			status, v.Error = http.StatusConflict, "run_owned"
		case RefusalBadDecision, RefusalPruned:
			status, v.Error = http.StatusConflict, "resume_refused"
		case RefusalNotFound:
			status, v.Error = http.StatusNotFound, "run_not_found"
		default:
			status, v.Error = http.StatusInternalServerError, "resume_failed"
		}
	case DecisionUnknown:
		status, v.Error = http.StatusInternalServerError, "resume_outcome_unknown"
		v.Message = "gogol resume ended without saying whether it took the decisions; some may have been applied: look at the run again"
	}
	writeOperation(w, status, v)
}

// operation reports one operation: its decision and its process.
func (s *server) operation(w http.ResponseWriter, r *http.Request) {
	op := r.PathValue("op")
	if !opIDPattern.MatchString(op) {
		apiError(w, http.StatusBadRequest, "bad_request", "not an operation id")
		return
	}
	v, err := s.ops.view(op)
	if errors.Is(err, fs.ErrNotExist) {
		apiError(w, http.StatusNotFound, "operation_not_found", "no such operation (operations are kept 7 days after they ended)")
		return
	}
	if err != nil {
		apiError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if v.DecisionState == DecisionRefused {
		v.Message = v.ackMessage
	}
	writeOperation(w, http.StatusOK, v)
}

func writeOperation(w http.ResponseWriter, status int, v Operation) {
	if v.Args == nil {
		v.Args = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
