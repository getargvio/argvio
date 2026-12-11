package metricsapi

import (
	"net/http"
	"slices"

	"github.com/getargvio/argvio/internal/storage"
)

// operationKinds are the cli.operation.kind values the kind filter accepts.
var operationKinds = []string{"http", "grpc", "rpc", "job", "event", "other"}

// handleOperations serves /v1/metrics/operations: every operation with its
// calls, error rates, latency and installs, or with name, one operation and
// its per-bucket series. Two response shapes, so it can't use serveBucketed.
func (s *Server) handleOperations(w http.ResponseWriter, r *http.Request) {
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
	q := r.URL.Query()
	kinds := multiParam(q, "kind")
	for _, k := range kinds {
		if !slices.Contains(operationKinds, k) {
			writeError(w, http.StatusBadRequest, "invalid_request", "kind must be one of http, grpc, rpc, job, event, other")
			return
		}
	}
	name := q.Get("name")
	if name == "" && q.Has("bucket") {
		writeError(w, http.StatusBadRequest, "invalid_request", "bucket requires name")
		return
	}
	ctx, cancel := s.withQuery(r.Context())
	defer cancel()

	if name == "" {
		list, err := s.QB.Operations(ctx, scope, f, kinds)
		if err != nil {
			s.Log.Error("metricsapi: operations failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{responseDataKey: list})
		return
	}
	bucket, err := parseBucket(r, storage.BucketDay, anyBucket...)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	detail, err := s.QB.OperationSeries(ctx, scope, f, kinds, name, bucket)
	if err != nil {
		s.Log.Error("metricsapi: operation series failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{responseDataKey: detail})
}
