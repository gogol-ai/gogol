//go:build unix

// Package serve is gogol serve: a local web console and its HTTP API over
// one state directory. The server only reads: it opens no run's
// lock, writes nothing to the state database, and gets every record through
// a Source that the CLI provides, so that the API serves exactly the
// representations the CLI prints. It listens on loopback only, requires a
// per-start token on every API request, and holds a lock of its own on the
// state directory so that one server serves it.
package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Config is what Run needs.
type Config struct {
	// StateDir is the absolute state directory served.
	StateDir string
	// Addr is host:port; "" is 127.0.0.1 on a free port. The host must be a
	// loopback IP or localhost.
	Addr string
	// ReadOnly removes every endpoint that could change a run (the resume
	// endpoint); the console then shows decisions as commands only.
	ReadOnly bool
	// Executable is the gogol binary that runs the resumes the API starts;
	// "" is this process's own.
	Executable string
	// Version is gogol's version, shown by the console.
	Version string
	Source  Source
	// Ready, if set, is called with the URL (token included) once the
	// server listens and its server file is written.
	Ready func(url string)
	Log   *slog.Logger
}

// UsageError is a refusal before anything was served: a bad address, an
// address in use, or another server on the state directory. The CLI exits
// 2 for it.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

// Info is the server file <state>/serve.json: how a script of the same user
// finds the server.
type Info struct {
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	URL       string    `json:"url"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"started_at"`
}

const (
	infoName = "serve.json"
	lockName = "serve.lock"
)

// ParseAddr checks a listening address: a loopback IP or localhost, and a
// port. "" is 127.0.0.1:0.
func ParseAddr(addr string) (string, error) {
	if addr == "" {
		return "127.0.0.1:0", nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", &UsageError{fmt.Sprintf("--addr %q: %v", addr, err)}
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", &UsageError{fmt.Sprintf("--addr %q: port %q is not a number from 0 to 65535", addr, port)}
	}
	loopback := host == "localhost"
	if ip := net.ParseIP(host); ip != nil {
		loopback = ip.IsLoopback()
	}
	if !loopback {
		return "", &UsageError{fmt.Sprintf("--addr %q: gogol serve listens on a loopback address only (127.0.0.1, ::1 or localhost); "+
			"to reach it from another machine, forward the port over SSH: ssh -L 8765:127.0.0.1:8765 HOST, with gogol serve --addr 127.0.0.1:8765 there", addr)}
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// Run serves until ctx is cancelled, then stops accepting, closes the
// streams, removes the server file and releases the lock.
func Run(ctx context.Context, cfg Config) error {
	addr, err := ParseAddr(cfg.Addr)
	if err != nil {
		return err
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// The directory holds the lock and the server file; it is made private
	// as every command makes it, but no database is created.
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	unlock, err := lockState(cfg.StateDir)
	if err != nil {
		return err
	}
	defer unlock()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return &UsageError{fmt.Sprintf("cannot listen on %s: %v", addr, err)}
	}
	defer ln.Close()
	token, err := newToken()
	if err != nil {
		return err
	}
	bound := ln.Addr().(*net.TCPAddr)
	base := "http://" + bound.String()
	info := Info{PID: os.Getpid(), Addr: bound.String(), URL: base + "/#token=" + token, Token: token, StartedAt: time.Now().UTC()}
	if err := writeInfo(cfg.StateDir, info); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(cfg.StateDir, infoName))

	exe := cfg.Executable
	if exe == "" {
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	o := newOps(cfg.StateDir, exe, cfg.Log)
	o.prune(time.Now())

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	h := newHub(cfg.Source, cfg.Log)
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		h.run(sctx)
	}()
	defer func() { stop(); <-polled }()
	srv := &http.Server{
		Handler:           newHandler(cfg, token, bound, h, o),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Every request, the streams included, ends when the server stops.
		BaseContext: func(net.Listener) context.Context { return sctx },
		ErrorLog:    slog.NewLogLogger(cfg.Log.Handler(), slog.LevelWarn),
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	if cfg.Ready != nil {
		cfg.Ready(info.URL)
	}
	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	stop()
	shut, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shut); err != nil {
		srv.Close()
	}
	return nil
}

// lockState takes the server's own lock on the state directory: an
// exclusive flock on serve.lock, unrelated to any run's lock. A second
// server is refused with the first one's address.
func lockState(stateDir string) (func(), error) {
	path := filepath.Join(stateDir, lockName)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("server lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			msg := "another gogol serve serves " + stateDir
			if info, err := ReadInfo(stateDir); err == nil {
				msg += " at http://" + info.Addr + "/ (its URL with the token is in " + filepath.Join(stateDir, infoName) + ")"
			}
			return nil, &UsageError{msg}
		}
		return nil, fmt.Errorf("server lock: %w", err)
	}
	return func() { f.Close() }, nil
}

// ReadInfo reads the server file of a state directory.
func ReadInfo(stateDir string) (Info, error) {
	var info Info
	b, err := os.ReadFile(filepath.Join(stateDir, infoName))
	if err != nil {
		return info, err
	}
	err = json.Unmarshal(b, &info)
	return info, err
}

// writeInfo replaces the server file atomically, readable by its owner only.
// Only the holder of the lock writes it, so a file found is either this
// server's or a stale one of a server that died.
func writeInfo(stateDir string, info Info) error {
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(stateDir, ".serve-*.json")
	if err != nil {
		return fmt.Errorf("server file: %w", err)
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(stateDir, infoName))
}

// newToken is 256 random bits, hex-encoded.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
