# Telemetry export

`gogol telemetry export <run-id>` writes a run's stored records as one
OpenTelemetry trace in OTLP/JSON, so the run can be looked at in a tracing
backend (Jaeger, Grafana Tempo, Honeycomb, Datadog and others). It changes
nothing in the run and, without `--endpoint`, contacts nothing.

```bash
gogol telemetry export <run-id> > trace.json                         # print
gogol telemetry export <run-id> --endpoint http://localhost:4318     # send
```

```
gogol telemetry export <run-id> [--state-dir DIR] [--endpoint URL [--allow-incomplete]] [--timeout DUR]
```

The trace is built after the fact from what the run stored. It is
observability, not evidence: `gogol journal`, `gogol verify` and
`gogol report` are the evidence (see
[Journal integrity and verification](verification.md)).

## The span tree

```
gogol.run                       the run, from its creation to its latest journal event
├── gogol.task                  one per task, in the workflow's order
│   ├── gogol.attempt           one per finished attempt, by number
│   │   └── gogol.review        its finished review
│   └── gogol.lane.merge        one per finished lane integration, by generation
└── ...
```

- **Times.** An attempt and a review run from their stored start to their
  stored end; a lane integration from the lane's `lane.ready` event to its
  result (`merged`, `conflict` or `unverified`).
- **Parents contain their children.** A task has no times of its own: its span
  covers its attempts and events. A task that waited for a person ends at the
  operator's decision, so its span includes the wait; the attempt spans show
  the work.
- **Unfinished work.** Work without a stored end is left out, never given an end: a running
  attempt, a review recorded by recovery, a lane integration whose merge
  intent has no result. A task with nothing exported has no span and is
  counted on the run span by state (`gogol.tasks.running`,
  `gogol.tasks.blocked`, ...).
- **Rate-limit waits** are not spans. A rate-limited attempt has an event
  `gogol.rate_limit.scheduled` at its end with the planned time
  (`gogol.wait.until`), the planned duration in milliseconds
  (`gogol.wait.scheduled_duration_ms`) and the reset the agent reported
  (`gogol.rate_limit.reset_at`). The next attempt shows when work resumed.
- **Changes without a duration** are events named `gogol.<journal type>`:
  - on a task: approval, rejection, operator retry and fail, rollback, adoption
    by a probe, decided assumptions;
  - on the run: landing, verification, push, pruning, halt, halt cleared;
  - on a lane integration: its merge intent.
- All spans are of kind INTERNAL; their names are fixed strings, and ids are
  attributes.

Status says whether the work could be carried out, not what it concluded:

| Span | Ok | Error (message) | Unset |
|---|---|---|---|
| attempt | succeeded | its failure class; else `failed`, `timeout` or `infra_error` | cancelled, unknown (an interrupted attempt too), waiting for a person |
| review | a verdict was read (also `fail`) | its failure class, else its outcome or verdict value | — |
| lane integration | merged | `merge_conflict`, `merge_unverified` | — |
| task | succeeded | failed (its last attempt's class or outcome, if any) | any other state |
| run | succeeded | failed (no message) | any other status |

An error span with a message also carries it as `error.type`. A failure class the
export does not know gives `error.type` `_OTHER` and no message.

## Attributes

The resource has `service.name` `gogol` and `service.version`; its schema URL
is `https://opentelemetry.io/schemas/1.45.0`.

| Span | Attributes |
|---|---|
| run | `gogol.run.id`, `gogol.run.status`, `gogol.run.complete`, `gogol.workflow.name`, `gogol.workflow.sha256`, `gogol.run.base_commit` (worktree runs), `gogol.run.replay` (replayed runs), `gogol.tasks.<state>`, `gogol.journal.verified`, `gogol.journal.head` (only when verified), `gogol.export.skipped` and `gogol.export.invalid` (see below) |
| task | `gogol.task.id`, `gogol.task.state`, `gogol.task.executor`, `gogol.task.attempts` |
| attempt | `gogol.task.id`, `gogol.attempt.n`, `gogol.iteration`, `gogol.outcome`, `gogol.error_class`, `gogol.verdict`, `gogol.exit_code`, `gogol.checks.passed`, `gogol.checks.total`, `gogol.tree_sha256`, `gogol.commit`; for agent tasks `gogol.continued_session`, `gogol.runner`, `gogol.usage.<kind>`, `gogol.cost_usd`, `gogol.cost_estimate_usd`, `gogol.spend_stop` |
| review | `gogol.runner`, `gogol.verdict`, `gogol.error_class`, `gogol.spend_stop`, usage and cost as for an attempt |
| lane integration | `gogol.task.id`, `gogol.lane.generation`, `gogol.lane.result`, `gogol.error_class` (when it failed), `gogol.commit` (the merged candidate) |

`gogol.usage.<kind>` (`input`, `cache_read`, `cache_write`, `output`,
`reasoning`) are gogol's normalized counts (see [Cost](cost.md)); a kind the
agent did not report is absent, not zero. Agent attempts and reviews also
carry the attributes of the OpenTelemetry GenAI semantic conventions v0.1.0:

| Attribute | Value |
|---|---|
| `gen_ai.request.model` | the configured model, when one is |
| `gen_ai.usage.input_tokens` | input + cache read + cache write, only when all three are known |
| `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_write.input_tokens` | when known |
| `gen_ai.usage.output_tokens`, `gen_ai.usage.reasoning.output_tokens` | when known |

`gogol.usage.input` leaves out cached tokens; `gen_ai.usage.input_tokens`
includes them. A codex attempt that reported 78555 input tokens, of which 64128
were cached, has 14427 in the first and 78555 in the second.
`gen_ai.operation.name` is not set.

A stored value that is not valid for its attribute is left out and counted in
`gogol.export.invalid` on the run span. That happens only when the state
database was damaged or edited by hand.

### What is never exported

No prompt, reply, review text, verdict or review reason, operator reason,
assumption text, error message, log line, check command or output, diff,
file content, session id, environment variable or path. Attributes are
built from typed fields only.

Identifiers the workflow's author chose (the workflow name, task ids, runner
and model names) are exported as written and are not checked for secrets:
do not put a secret in them.

## Ids and sending again

Every export of a run gives the same trace id and the same ids for the same
spans, so you can search a backend by them. The output is byte-identical for
the same records and gogol version.

The ids do not deduplicate: OTLP has no update, so sending a run again may leave
the earlier copy of its spans in the backend next to the new one.

- A run that is not `succeeded`, `failed` or `cancelled` will still change, so it
  is sent only with `--allow-incomplete`. Printing it needs no flag.
- A finished run can still change too: `resume --retry`, `land`, `verify`, `push`
  and `prune` add events.

## Sending to a collector

`--endpoint` is the collector's OTLP/HTTP base endpoint, and the only way the
command contacts one; `OTEL_EXPORTER_OTLP_ENDPOINT` is not read.

- **Endpoint.** An `http` or `https` URL with a host, and without user info, a
  query or a fragment (credentials go in headers). gogol removes a trailing `/`
  and appends `/v1/traces`: `http://localhost:4318/custom` sends to
  `http://localhost:4318/custom/v1/traces`. A URL that already ends in
  `/v1/traces` is refused.
- **Headers, such as an API key,** come from `OTEL_EXPORTER_OTLP_TRACES_HEADERS`,
  or when it is unset from `OTEL_EXPORTER_OTLP_HEADERS`: comma-separated
  `key=value`, values percent-decoded. Each entry is checked before anything
  is sent; a bad one stops the command with its position and what is wrong
  (`malformed`, `invalid name`, `invalid value` or `reserved name`), never
  its name or value. A name given twice is sent with both values.
- **Reserved header names**, in any case: `Content-Type`, `Content-Length`,
  `Content-Encoding`, `Host`, `Transfer-Encoding`, `Connection`,
  `Keep-Alive`, `Proxy-Connection`, `TE`, `Trailer`, `Upgrade`, `Expect` and
  `User-Agent`.
- **Headers sent to an `http` endpoint travel unencrypted**, readable by anyone on
  the path. gogol warns and still sends. Use `https` for any collector off the machine.
- **One request.** The trace goes in one POST with a timeout (`--timeout`, default
  10s). It is never retried and no redirect is followed; run the command again to
  retry.
- **The collector's answer.** A 2xx with an empty body or a JSON object is
  accepted. When it reports rejected spans the send fails; a message
  without rejected spans is a warning. At most 64 KiB of the response is
  read; a longer one fails the send.
- **Messages** name the endpoint by scheme, host and port only
  (`https://collector.example:443`), never its path, which can hold a token.
  No response body, collector message, header value or network error text
  is printed.

Proxy variables (`HTTPS_PROXY`, `NO_PROXY`) apply.

### A local collector

The OpenTelemetry Collector with an OTLP/HTTP receiver and a debug exporter
prints what it receives:

<!-- not validated: a file of the OpenTelemetry Collector -->
```yaml
# collector.yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 0.0.0.0:4318
exporters:
  debug:
    verbosity: detailed
service:
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [debug]
```

```bash
docker run --rm -p 127.0.0.1:4318:4318 \
  -v "$PWD/collector.yaml:/etc/otelcol-contrib/config.yaml:ro" \
  otel/opentelemetry-collector-contrib
gogol telemetry export <run-id> --endpoint http://localhost:4318
```

gogol prints `gogol: sent N spans to http://localhost:4318` on stderr. To look at the tree,
add an exporter to a backend such as Jaeger (`jaegertracing/jaeger`,
OTLP on port 4317, UI on port 16686) to the pipeline.

## A journal that does not verify

When the run's journal chain does not verify, a record may have been
changed, its times included. The trace is still printed or sent, with
`gogol.journal.verified` false and no head, and the command exits 1.

Times are exported as stored; none is moved or invented. A parent still
contains its children, but a stored end may lie after every event. Some times
cannot be exported:

- A journal event whose time cannot be read, and a span whose end is before its
  start, are left out and counted in `gogol.export.skipped` on the run span. So
  is a time not after 1970-01-01 or after 2262-04-11.
- A run with no time that can be exported gives nothing (exit 2).
- A run or attempt record whose time cannot be read makes the state unreadable
  (exit 2), as for `gogol report`.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | printed or sent |
| 1 | printed or sent, but the journal chain is broken; or stdout could not be written; or sending failed |
| 2 | nothing done: a usage error, a refused endpoint, invalid headers, an incomplete run sent without `--allow-incomplete`, an unknown run, unreadable records |
