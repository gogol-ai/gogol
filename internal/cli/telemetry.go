//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/gogol-ai/gogol/internal/runmodel"
	"github.com/gogol-ai/gogol/internal/telemetry"
)

const telemetryUsage = "telemetry export <run-id> [--endpoint URL [--allow-incomplete]] [--timeout DUR] [--state-dir DIR]"

// lookupEnv is os.LookupEnv; a test seam for the header variables.
var lookupEnv = os.LookupEnv

// telemetryCmd is "telemetry export <run-id>": a run's stored records as
// an OpenTelemetry trace in OTLP/JSON, printed to stdout or, with
// --endpoint, sent to that collector in one request. It records nothing.
// 0 printed or sent, 1 printed or sent but the journal chain is broken, or
// stdout or the send failed, 2 nothing done.
func (e *env) telemetryCmd(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] != "export" {
		fmt.Fprintf(e.stderr, "usage: gogol %s\n", telemetryUsage)
		return ExitUsage
	}
	c := e.newCommand("telemetry export", false)
	endpoint := c.fs.String("endpoint", "", "send the trace to this OTLP/HTTP base endpoint instead of printing it")
	allow := c.fs.Bool("allow-incomplete", false, "with --endpoint: send a run that is not succeeded, failed or cancelled")
	timeout := c.fs.Duration("timeout", 10*time.Second, "with --endpoint: how long to wait for the collector")
	pos, code, ok := e.args(c, args[1:], 1, telemetryUsage)
	if !ok {
		return code
	}
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(e.stderr, "gogol: "+format+"\n", a...)
		return ExitUsage
	}
	if *timeout <= 0 {
		return refuse("--timeout must be positive")
	}
	if *allow && *endpoint == "" {
		return refuse("--allow-incomplete applies only with --endpoint")
	}
	var ep telemetry.Endpoint
	if *endpoint != "" {
		var err error
		if ep, err = telemetry.ParseEndpoint(*endpoint); err != nil {
			return refuse("%v", err)
		}
	}
	s, _, err := openStore(ctx, *c.stateDir, false)
	if err != nil {
		return refuse("%v", err)
	}
	defer s.Close()
	id := pos[0]
	var r *telemetry.Run
	err = sqliteReader{s}.InSnapshot(ctx, func(v runReader) error {
		var err error
		r, err = telemetry.Gather(ctx, v, id)
		return err
	})
	if errors.Is(err, runmodel.ErrNotFound) {
		return refuse("run %q is not recorded", id)
	} else if err != nil {
		return refuse("export run %s: %v", id, err)
	}
	// Built whole before anything is written or sent.
	trace := telemetry.Build(r, Version)
	doc, err := telemetry.Encode(trace)
	if err != nil {
		return refuse("export run %s: %v", id, err)
	}
	result := ExitOK
	if *endpoint == "" {
		if _, err := e.stdout.Write(doc); err != nil {
			fmt.Fprintf(e.stderr, "gogol: the trace of run %s could not be written: %v\n", id, err)
			return ExitFailure
		}
	} else {
		if !trace.Complete && !*allow {
			return refuse("run %s is %s and not complete; its trace will change: give --allow-incomplete to send it anyway", id, r.Record.Status)
		}
		headers, err := telemetry.Headers(lookupEnv)
		if err != nil {
			return refuse("%v", err)
		}
		if len(headers) > 0 && ep.Plain {
			fmt.Fprintf(e.stderr, "gogol: warning: the collector headers are sent unencrypted to %s\n", ep.Shown)
		}
		line, err := telemetry.Send(ctx, ep, headers, doc, trace.SpanCount(), *timeout, Version)
		if err != nil {
			fmt.Fprintf(e.stderr, "gogol: %v\n", err)
			result = ExitFailure
		} else {
			fmt.Fprintf(e.stderr, "gogol: %s\n", line)
		}
	}
	if trace.Broken {
		fmt.Fprintf(e.stderr, "gogol: journal of run %s is broken at %s; the trace has no journal head; check with gogol journal %s\n", id, r.Chain.Break, id)
		return ExitFailure
	}
	return result
}
