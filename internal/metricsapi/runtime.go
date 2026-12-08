package metricsapi

import (
	"net/http"

	"github.com/getargvio/argvio/internal/storage"
)

// parseRuntimeFilters is parseFilters plus the service filter, which the
// runtime endpoints accept since a tenant may ship several CLIs.
func (s *Server) parseRuntimeFilters(r *http.Request) (storage.Filters, error) {
	f, err := s.parseFilters(r)
	if err != nil {
		return f, err
	}
	f.Services = multiParam(r.URL.Query(), "service")
	return f, nil
}

// handleRuntime serves /v1/metrics/runtime: running, lost, starts, stops by
// reason, uptime, crash loops and deployment kinds of long-running runs.
func (s *Server) handleRuntime(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseRuntimeFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	summary, err := s.QB.RuntimeSummary(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: runtime summary failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: summary})
}

// handleRuntimeSeries serves /v1/metrics/runtime/series: starts, stops,
// lost and running runs per bucket.
func (s *Server) handleRuntimeSeries(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseRuntimeFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	bucket, err := parseBucket(r, storage.BucketHour, anyBucket...)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	points, err := s.QB.RuntimeSeries(ctx, scope, f, bucket)
	if err != nil {
		s.Log.Error("metricsapi: runtime series failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: points})
}

// handleRuntimeSettings serves /v1/metrics/runtime/settings: per setting and
// value, the runs and installs using it.
func (s *Server) handleRuntimeSettings(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseRuntimeFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	settings, err := s.QB.RuntimeSettingsAdoption(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: runtime settings failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: settings})
}

// handleRuntimeMemory serves /v1/metrics/runtime/memory: RSS percentiles per
// version and uptime band.
func (s *Server) handleRuntimeMemory(w http.ResponseWriter, r *http.Request) {
	scope, ok := scopeFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing tenant scope")
		return
	}
	f, err := s.parseRuntimeFilters(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()
	points, err := s.QB.RuntimeMemory(ctx, scope, f)
	if err != nil {
		s.Log.Error("metricsapi: runtime memory failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: points})
}
