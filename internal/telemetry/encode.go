//go:build unix

package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// SchemaURL is the semantic conventions schema of the resource (D10): core
// v1.45.0, on which GenAI conventions v0.1.0 build.
const SchemaURL = "https://opentelemetry.io/schemas/1.45.0"

// spanKindInternal is OTLP's SPAN_KIND_INTERNAL.
const spanKindInternal = 1

// The OTLP/JSON shapes of an ExportTraceServiceRequest; field order is
// the encoding order.
type (
	request struct {
		ResourceSpans []resourceSpans `json:"resourceSpans"`
	}
	resourceSpans struct {
		Resource   resource     `json:"resource"`
		ScopeSpans []scopeSpans `json:"scopeSpans"`
		SchemaURL  string       `json:"schemaUrl"`
	}
	resource struct {
		Attributes []attr `json:"attributes"`
	}
	scopeSpans struct {
		Scope scope      `json:"scope"`
		Spans []jsonSpan `json:"spans"`
	}
	scope struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	jsonSpan struct {
		TraceID      string      `json:"traceId"`
		SpanID       string      `json:"spanId"`
		ParentSpanID string      `json:"parentSpanId,omitempty"`
		Name         string      `json:"name"`
		Kind         int         `json:"kind"`
		Start        string      `json:"startTimeUnixNano"`
		End          string      `json:"endTimeUnixNano"`
		Attributes   []attr      `json:"attributes,omitempty"`
		Events       []jsonEvent `json:"events,omitempty"`
		Status       *jsonStatus `json:"status,omitempty"`
	}
	jsonEvent struct {
		Time       string `json:"timeUnixNano"`
		Name       string `json:"name"`
		Attributes []attr `json:"attributes,omitempty"`
	}
	jsonStatus struct {
		Message string `json:"message,omitempty"`
		Code    int    `json:"code"`
	}
)

// MarshalJSON encodes an attribute as an OTLP KeyValue: an int64 as a
// decimal string (intValue), a float64 as Go's shortest number
// (doubleValue).
func (a attr) MarshalJSON() ([]byte, error) {
	var v any
	switch x := a.val.(type) {
	case string:
		v = struct {
			S string `json:"stringValue"`
		}{x}
	case int64:
		v = struct {
			I string `json:"intValue"`
		}{strconv.FormatInt(x, 10)}
	case float64:
		v = struct {
			D float64 `json:"doubleValue"`
		}{x}
	case bool:
		v = struct {
			B bool `json:"boolValue"`
		}{x}
	default:
		return nil, fmt.Errorf("attribute %s has an unsupported kind", a.key)
	}
	return json.Marshal(struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	}{a.key, v})
}

// nanos is t in nanoseconds since the Unix epoch, as OTLP/JSON writes it.
func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// errTime is a span or event time outside what OTLP can hold. Build leaves
// such times out, so it means a span was left without any time at all.
var errTime = errors.New("a span has no time that can be exported")

// Encode returns the trace as an OTLP/JSON ExportTraceServiceRequest,
// indented, with a final newline. The same trace gives the same bytes
// (D11). It returns an error, and no document, when a value cannot be
// encoded: a time OTLP cannot hold, or a number JSON cannot.
func Encode(t *Trace) ([]byte, error) {
	trace := TraceID(t.RunID)
	spans := make([]jsonSpan, 0, len(t.Spans))
	for _, s := range t.Spans {
		if !validTime(s.start) || !validTime(s.end) {
			return nil, errTime
		}
		js := jsonSpan{TraceID: trace, SpanID: s.id, ParentSpanID: s.parent, Name: s.name, Kind: spanKindInternal,
			Start: nanos(s.start), End: nanos(s.end), Attributes: s.attrs}
		for _, e := range s.events {
			if !validTime(e.at) {
				return nil, errTime
			}
			js.Events = append(js.Events, jsonEvent{Time: nanos(e.at), Name: e.name, Attributes: e.attrs})
		}
		if s.status != statusUnset {
			js.Status = &jsonStatus{Code: s.status, Message: s.message}
		}
		spans = append(spans, js)
	}
	doc := request{ResourceSpans: []resourceSpans{{
		Resource: resource{Attributes: []attr{{"service.name", "gogol"}, {"service.version", t.Version}}},
		ScopeSpans: []scopeSpans{{
			Scope: scope{Name: "gogol", Version: t.Version},
			Spans: spans,
		}},
		SchemaURL: SchemaURL,
	}}}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode the trace: %w", err)
	}
	return b.Bytes(), nil
}
