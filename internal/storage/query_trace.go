package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrTraceNotFound is returned by GetTrace when the tenant has no span with
// the given trace id (never ingested, outside retention, or another tenant's).
var ErrTraceNotFound = errors.New("storage: trace not found")

// maxTraceEvents bounds the log events returned for one trace. A command run
// emits a handful; the cap only protects against a client reusing one trace
// id for an unbounded number of records.
const maxTraceEvents = 500

// maxTraceSpans bounds the spans returned for one trace, for the same reason.
const maxTraceSpans = 500

// TraceSpan is one span of a trace with everything the drill-down view shows:
// the promoted columns plus the span and resource attributes.
type TraceSpan struct {
	SpanID        string          `json:"span_id"`
	ParentSpanID  *string         `json:"parent_span_id,omitempty"`
	SpanName      string          `json:"span_name"`
	SpanKind      int16           `json:"span_kind"`
	StartTime     time.Time       `json:"start_time"`
	EndTime       time.Time       `json:"end_time"`
	DurationMs    float64         `json:"duration_ms"`
	StatusCode    int16           `json:"status_code"`
	StatusMessage *string         `json:"status_message,omitempty"`
	CommandName   *string         `json:"command_name,omitempty"`
	ExitCode      *int32          `json:"exit_code,omitempty"`
	Outcome       *string         `json:"outcome,omitempty"` // declared by the CLI; nil = the exit code decides
	CLIVersion    *string         `json:"cli_version,omitempty"`
	OS            *string         `json:"os,omitempty"`
	Arch          *string         `json:"arch,omitempty"`
	IsCI          *bool           `json:"is_ci,omitempty"`
	ConsentTier   string          `json:"consent_tier"`
	PeakRSSBytes  *int64          `json:"peak_rss_bytes,omitempty"`
	CPUTimeMs     *int64          `json:"cpu_time_ms,omitempty"`
	ScopeName     *string         `json:"scope_name,omitempty"`
	ScopeVersion  *string         `json:"scope_version,omitempty"`
	Resource      json.RawMessage `json:"resource_attributes"`
	Attributes    json.RawMessage `json:"span_attributes"`
}

// TraceEvent is one log record emitted during a trace (a command invocation,
// a help view, an error). Body is nil below the `full` consent tier.
type TraceEvent struct {
	Time             time.Time       `json:"time"`
	SpanID           *string         `json:"span_id,omitempty"`
	EventName        string          `json:"event_name"`
	SeverityText     *string         `json:"severity_text,omitempty"`
	Body             *string         `json:"body,omitempty"`
	ErrorFingerprint *string         `json:"error_fingerprint,omitempty"`
	ConsentTier      string          `json:"consent_tier"`
	Attributes       json.RawMessage `json:"log_attributes"`
}

// TraceDetail is one command run: its spans (oldest first, so the root span
// leads) and the log events recorded under the same trace id.
type TraceDetail struct {
	TraceID string       `json:"trace_id"`
	Spans   []TraceSpan  `json:"spans"`
	Events  []TraceEvent `json:"events"`
}

// GetTrace returns every span and log event the tenant recorded under
// traceID, or ErrTraceNotFound when it has no span with that id. The scope
// binds tenant_id in both queries, so another tenant's trace id is simply
// not found.
func (q *QueryBuilder) GetTrace(ctx context.Context, scope TenantScope, traceID string) (*TraceDetail, error) {
	spanRows, err := q.pool.Query(ctx, `
SELECT span_id, parent_span_id, span_name, span_kind, start_time, end_time, duration_ms,
       status_code, status_message, command_name, exit_code, outcome, cli_version, os, arch, is_ci,
       consent_tier, peak_rss_bytes, cpu_time_ms, scope_name, scope_version,
       resource_attributes, span_attributes
FROM traces
WHERE tenant_id = $1 AND trace_id = $2
ORDER BY start_time, span_id
LIMIT $3`, scope.tenantID, traceID, maxTraceSpans)
	if err != nil {
		return nil, fmt.Errorf("storage: get trace spans: %w", err)
	}
	defer spanRows.Close()

	detail := &TraceDetail{TraceID: traceID, Spans: []TraceSpan{}, Events: []TraceEvent{}}
	for spanRows.Next() {
		var s TraceSpan
		if err := spanRows.Scan(&s.SpanID, &s.ParentSpanID, &s.SpanName, &s.SpanKind, &s.StartTime, &s.EndTime,
			&s.DurationMs, &s.StatusCode, &s.StatusMessage, &s.CommandName, &s.ExitCode, &s.Outcome, &s.CLIVersion,
			&s.OS, &s.Arch, &s.IsCI, &s.ConsentTier, &s.PeakRSSBytes, &s.CPUTimeMs, &s.ScopeName,
			&s.ScopeVersion, &s.Resource, &s.Attributes); err != nil {
			return nil, fmt.Errorf("storage: scan trace span: %w", err)
		}
		detail.Spans = append(detail.Spans, s)
	}
	if err := spanRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: get trace spans: %w", err)
	}
	spanRows.Close()
	if len(detail.Spans) == 0 {
		return nil, ErrTraceNotFound
	}

	eventRows, err := q.pool.Query(ctx, `
SELECT time, span_id, event_name, severity_text, body, error_fingerprint, consent_tier, log_attributes
FROM logs
WHERE tenant_id = $1 AND trace_id = $2
ORDER BY time, id
LIMIT $3`, scope.tenantID, traceID, maxTraceEvents)
	if err != nil {
		return nil, fmt.Errorf("storage: get trace events: %w", err)
	}
	defer eventRows.Close()
	for eventRows.Next() {
		var e TraceEvent
		if err := eventRows.Scan(&e.Time, &e.SpanID, &e.EventName, &e.SeverityText, &e.Body,
			&e.ErrorFingerprint, &e.ConsentTier, &e.Attributes); err != nil {
			return nil, fmt.Errorf("storage: scan trace event: %w", err)
		}
		detail.Events = append(detail.Events, e)
	}
	if err := eventRows.Err(); err != nil {
		return nil, fmt.Errorf("storage: get trace events: %w", err)
	}
	return detail, nil
}
