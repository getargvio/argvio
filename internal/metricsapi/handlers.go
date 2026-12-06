package metricsapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/getargvio/argvio/internal/storage"
	"github.com/go-chi/chi/v5"
)

// responseDataKey is the JSON envelope key every handler wraps its result
// in: {"data": ...}.
const responseDataKey = "data"

func (s *Server) withQuery(ctx context.Context) (context.Context, context.CancelFunc) {
	// A dedicated per-query timeout (MetricsConfig.QueryTimeout) so one slow
	// analytical query can't hang a connection indefinitely — separate from
	// any client-side HTTP timeout.
	return context.WithTimeout(ctx, s.QueryTimeout)
}

func (s *Server) handleListTraces(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFiltersWithAttrs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	rows, err := s.QB.ListTraces(ctx, scope, f)
	if errors.Is(err, storage.ErrInvalidRegex) {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err != nil {
		s.Log.Error("metricsapi: list traces failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: rows})
}

func (s *Server) handleGetTrace(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	traceID := chi.URLParam(r, "trace_id")
	if !validTraceID(traceID) {
		writeError(w, http.StatusBadRequest, "invalid_request", "trace_id must be 32 hex characters")
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	detail, err := s.QB.GetTrace(ctx, scope, traceID)
	if errors.Is(err, storage.ErrTraceNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such trace")
		return
	}
	if err != nil {
		s.Log.Error("metricsapi: get trace failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: detail})
}

// validTraceID reports whether s is an OTLP trace id as stored: 32 lowercase
// hex characters. Checking it up front keeps arbitrary input out of the query.
func validTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Bucket granularities each rollup can serve: command stats and exit codes
// have an hourly rollup underneath; session activity is daily at its
// finest; retention cohorts are day/week/month.
var (
	anyBucket   = []storage.Bucket{storage.BucketHour, storage.BucketDay, storage.BucketWeek, storage.BucketMonth}
	dailyBucket = []storage.Bucket{storage.BucketDay, storage.BucketWeek, storage.BucketMonth}
)

// bucketedQuery is the shape every time-bucketed aggregate in
// internal/storage shares.
type bucketedQuery[T any] func(context.Context, storage.TenantScope, storage.Filters, storage.Bucket) ([]T, error)

// serveBucketed builds the handler for one time-bucketed aggregate
// endpoint: tenant scope, filters, and bucket (defaulting to def,
// restricted to allowed) are resolved the same way for all of them before
// query runs under the per-query timeout. A free function rather than a
// Server method because Go methods can't take type parameters.
func serveBucketed[T any](s *Server, name string, def storage.Bucket, allowed []storage.Bucket, query bucketedQuery[T]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
			return
		}
		f, err := s.parseFilters(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		bucket, err := parseBucket(r, def, allowed...)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		ctx, cancel := s.withQuery(r.Context())
		defer cancel()
		points, err := query(ctx, scope, f, bucket)
		if err != nil {
			s.Log.Error("metricsapi: "+name+" failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{responseDataKey: points})
	}
}

// handleErrorTypes serves /v1/metrics/error-types: per error category by
// default, or per category and vendor-assigned reason with group_by=reason.
// The two shapes differ, so each is its own serveBucketed handler.
func (s *Server) handleErrorTypes() http.HandlerFunc {
	byType := serveBucketed(s, "error types", storage.BucketHour, anyBucket, s.QB.ErrorTypes)
	byReason := serveBucketed(s, "error reasons", storage.BucketHour, anyBucket, s.QB.ErrorReasons)
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("group_by") {
		case "", "type":
			byType(w, r)
		case "reason":
			byReason(w, r)
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", "group_by must be type or reason")
		}
	}
}

// errorFingerprints adapts QB.ErrorFingerprints to serveBucketed by
// supplying the server's tier ranking for the read-time ceiling check.
func (s *Server) errorFingerprints(ctx context.Context, scope storage.TenantScope, f storage.Filters, bucket storage.Bucket) ([]storage.ErrorFingerprint, error) {
	return s.QB.ErrorFingerprints(ctx, scope, f, bucket, s.Tiers)
}

// handleFeatureDiscovery serves /v1/metrics/feature-discovery. It isn't
// time-bucketed (discovery is measured as time since install, not on the
// calendar), so it can't use serveBucketed; the optional `kind` param narrows
// it to features or flags.
func (s *Server) handleFeatureDiscovery(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind != "" && kind != storage.DiscoveryFeature && kind != storage.DiscoveryFlag {
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be feature or flag")
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	points, err := s.QB.FeatureDiscovery(ctx, scope, f, kind)
	if err != nil {
		s.Log.Error("metricsapi: feature discovery failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: points})
}

// serveVendorInstrument serves /v1/metrics/counters and /v1/metrics/measures:
// the tenant's vendor instruments with their statistics, or, with name=, one
// instrument's time series (bucketed like the other endpoints, optionally
// narrowed by label=) and its labels. service= (repeatable) narrows either to
// some of the tenant's CLIs. With name=, where=key:value (repeatable) narrows
// by dimension values and group_by=key (up to two) adds a breakdown. Two response shapes, so it can't use
// serveBucketed.
func serveVendorInstrument[L, D any](
	s *Server,
	name string,
	list func(ctx context.Context, scope storage.TenantScope, f storage.Filters) (L, error),
	series func(ctx context.Context, scope storage.TenantScope, f storage.Filters, name string, label *string, dq storage.DimQuery, bucket storage.Bucket) (D, error),
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := scopeFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
			return
		}
		f, err := s.parseFilters(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		q := r.URL.Query()
		f.Services = multiParam(q, "service")
		instrument := q.Get("name")
		var label *string
		if q.Has("label") {
			if instrument == "" {
				writeError(w, http.StatusBadRequest, "invalid_request", "label requires name")
				return
			}
			l := q.Get("label")
			label = &l
		}
		dq, err := parseDimQuery(q)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if instrument == "" && (len(dq.GroupBy) > 0 || len(dq.Where) > 0 || dq.Reach) {
			writeError(w, http.StatusBadRequest, "invalid_request", "group_by, where and reach require name")
			return
		}
		ctx, cancel := s.withQuery(r.Context())
		defer cancel()

		if instrument == "" {
			out, err := list(ctx, scope, f)
			if err != nil {
				s.Log.Error("metricsapi: "+name+" failed", "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{responseDataKey: out})
			return
		}
		bucket, err := parseBucket(r, storage.BucketHour, anyBucket...)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		out, err := series(ctx, scope, f, instrument, label, dq, bucket)
		if err != nil {
			s.Log.Error("metricsapi: "+name+" series failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{responseDataKey: out})
	}
}

// handleVendorServices serves /v1/metrics/services: the CLIs (OTel
// service.name) the tenant sent vendor counters or measures for. Not
// time-bucketed, so it can't use serveBucketed.
func (s *Server) handleVendorServices(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	out, err := s.QB.VendorServices(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: vendor services failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: out})
}

// handleSessionLengths serves /v1/metrics/session-length. Sessions are built
// from raw logs over the whole window, not per time bucket, so it can't use
// serveBucketed.
func (s *Server) handleSessionLengths(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	dist, err := s.QB.SessionLengthDistribution(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: session lengths failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: dist})
}

// handleSessionSequences serves /v1/metrics/session-sequences. The optional
// `min_length` param sets aside sequences shorter than that many commands.
func (s *Server) handleSessionSequences(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	minLength := 1
	if v := r.URL.Query().Get("min_length"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > storage.MaxSequenceLength {
			writeError(w, http.StatusBadRequest, "invalid_request",
				fmt.Sprintf("min_length must be an integer from 1 to %d", storage.MaxSequenceLength))
			return
		}
		minLength = n
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	seqs, err := s.QB.SessionSequences(ctx, scope, f, minLength)
	if err != nil {
		s.Log.Error("metricsapi: session sequences failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: seqs})
}

// handleRetries serves /v1/metrics/retries. The optional `window_seconds`
// param sets how soon after a failure a rerun counts as a retry.
func (s *Server) handleRetries(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	window := storage.RetryWindow
	if v := r.URL.Query().Get("window_seconds"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || time.Duration(n)*time.Second > storage.MaxRetryWindow {
			writeError(w, http.StatusBadRequest, "invalid_request",
				fmt.Sprintf("window_seconds must be an integer from 1 to %d", int(storage.MaxRetryWindow.Seconds())))
			return
		}
		window = time.Duration(n) * time.Second
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	points, err := s.QB.Retries(ctx, scope, f, window)
	if err != nil {
		s.Log.Error("metricsapi: retries failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: map[string]any{
		"window_seconds":         window.Seconds(),
		"repeated_failure_count": storage.RepeatedFailureCount,
		"commands":               points,
	}})
}

// handleSessionEnvironment serves /v1/metrics/session-environment. The
// required `dimension` param picks the session fact to take the distribution
// of. It isn't time-bucketed (one distribution over the whole window), so it
// can't use serveBucketed.
func (s *Server) handleSessionEnvironment(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	dim, ok := storage.ParseEnvironmentDimension(r.URL.Query().Get("dimension"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"dimension must be one of "+storage.EnvironmentDimensionNames())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	dist, err := s.QB.SessionEnvironment(ctx, scope, f, dim)
	if err != nil {
		s.Log.Error("metricsapi: session environment failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: dist})
}

// handleUnknownCommands serves /v1/metrics/unknown-commands: the attempt rate
// per bucket and the top suggestions. The two halves have different shapes, so
// it can't use serveBucketed.
func (s *Server) handleUnknownCommands(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	bucket, err := parseBucket(r, storage.BucketDay, anyBucket...)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	res, err := s.QB.UnknownCommands(ctx, scope, f, bucket)
	if err != nil {
		s.Log.Error("metricsapi: unknown commands failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: res})
}

// handleVersionFootprint serves /v1/metrics/version-footprint. It isn't
// time-bucketed (one row per CLI version over the whole window, ordered by
// version rather than by time), so it can't use serveBucketed.
func (s *Server) handleVersionFootprint(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	points, err := s.QB.VersionFootprint(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: version footprint failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: points})
}

// handleDimensions lists the distinct filter values a tenant has data for.
// Deliberately takes no time range (and so skips parseFilters): option
// lists should cover everything the tenant has, not one query window.
func (s *Server) handleDimensions(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	dims, err := s.QB.ListDimensions(ctx, scope, s.MaxResultPageSize)
	if err != nil {
		s.Log.Error("metricsapi: list dimensions failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: dims})
}

// parseDimQuery reads group_by (multi-value) and where=key:value
// (multi-value; values of one key are ORed, keys ANDed) for the vendor
// instrument series.
func parseDimQuery(q url.Values) (storage.DimQuery, error) {
	dq := storage.DimQuery{GroupBy: multiParam(q, "group_by"), Where: map[string][]string{}, Reach: boolParam(q, "reach") != nil && *boolParam(q, "reach")}
	for _, kv := range multiParam(q, "where") {
		k, v, ok := strings.Cut(kv, ":")
		if !ok {
			return dq, fmt.Errorf("where must be key:value, got %q", kv)
		}
		dq.Where[k] = append(dq.Where[k], v)
	}
	return dq, dq.Validate()
}

// handleMetricDefinitions serves /v1/metric-definitions: the tenant's metric
// catalog (from argvio.metrics.yaml files, read-only here) merged with the
// metrics its CLIs sent undeclared over the last 30 days. service=
// (repeatable) narrows it to some CLIs. Not time-bucketed and needs no time
// range.
func (s *Server) handleMetricDefinitions(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	out, err := s.QB.MetricDefinitions(ctx, scope, multiParam(r.URL.Query(), "service"), time.Now())
	if err != nil {
		s.Log.Error("metricsapi: metric definitions failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: out})
}
