package metricsapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getargvio/argvio/internal/config"
	"github.com/getargvio/argvio/internal/storage"
	"github.com/getargvio/argvio/internal/tenant"
)

func TestOperationsEndpoint_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live operations API test")
	}
	ctx := context.Background()
	if err := storage.MigrateUp(dsn); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	tenantID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1,$2,$3)`, tenantID, tenantID.String(), "t"); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tenant_config (tenant_id, tier_ceiling, tier_enforcement_mode) VALUES ($1, 'basic', 'strip')`, tenantID); err != nil {
		t.Fatalf("seed tenant_config: %v", err)
	}
	now := time.Now().UTC()
	op := func(name, kind, outcome, service string, calls int64) storage.MetricRow {
		counts := make([]int64, storage.MeasureBucketCount)
		counts[3] = calls // (10, 50]
		sum, lo, hi := float64(calls)*20, 20.0, 20.0
		return storage.MetricRow{
			Time: now.Add(-time.Hour), TenantID: tenantID, MetricName: "cli.operation.duration", MetricType: "histogram",
			HistogramCount: &calls, HistogramSum: &sum, HistogramMin: &lo, HistogramMax: &hi,
			HistogramBucketBounds: storage.MeasureBounds, HistogramBucketCounts: counts, ConsentTier: "anonymous",
			ResourceAttributes:  storage.Attrs{"service.name": service},
			DatapointAttributes: storage.Attrs{"cli.operation.name": name, "cli.operation.kind": kind, "cli.operation.outcome": outcome},
		}
	}
	rows := []storage.MetricRow{
		op("/pkg.Svc/Get", "grpc", "ok", "srv-a", 30),
		op("/pkg.Svc/Get", "grpc", "server_error", "srv-a", 10),
		op("GET /health", "http", "ok", "srv-b", 5),
	}
	if _, err := storage.NewWriter(pool).InsertMetrics(ctx, rows); err != nil {
		t.Fatalf("InsertMetrics: %v", err)
	}
	for _, cagg := range []string{"cagg_operations_hourly", "cagg_operations_daily"} {
		if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
			t.Fatalf("refresh %s: %v", cagg, err)
		}
	}

	secret := "test-signing-secret"
	srv := NewServer(config.MetricsConfig{
		MaxResultPageSize: 1000, DefaultResultPageSize: 100,
		MaxTimeRangeSpan: 90 * 24 * time.Hour, QueryTimeout: 5 * time.Second,
	}, config.AuthConfig{Methods: []config.AuthMethod{config.AuthMethodJWT}, JWTSigningKey: secret},
		storage.NewQueryBuilder(pool), tenant.NewCache(tenant.NewStore(pool), time.Minute), testTiers, "",
		slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := signTestJWT(t, secret, tenantID)

	get := func(t *testing.T, query url.Values, out any) int {
		t.Helper()
		query.Set("from", now.Add(-24*time.Hour).Format(time.RFC3339))
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/metrics/operations?%s", ts.URL, query.Encode()), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil && resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return resp.StatusCode
	}

	t.Run("list", func(t *testing.T) {
		var body struct{ Data storage.OperationList }
		if code := get(t, url.Values{}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		ops := body.Data.Operations
		if len(ops) != 2 || ops[0].Name != "/pkg.Svc/Get" || ops[0].Calls != 40 || *ops[0].ErrorRate != 0.25 || ops[0].Installs != nil {
			t.Errorf("operations = %+v", ops)
		}
	})

	t.Run("list filtered by service and kind", func(t *testing.T) {
		var body struct{ Data storage.OperationList }
		if code := get(t, url.Values{"service": {"srv-b"}, "kind": {"http"}}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if len(body.Data.Operations) != 1 || body.Data.Operations[0].Name != "GET /health" {
			t.Errorf("operations = %+v", body.Data.Operations)
		}
	})

	t.Run("detail", func(t *testing.T) {
		var body struct{ Data storage.OperationDetail }
		if code := get(t, url.Values{"name": {"/pkg.Svc/Get"}, "bucket": {"hour"}}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if body.Data.Kind != "grpc" || body.Data.Stats.Calls != 40 || len(body.Data.Series) != 1 {
			t.Errorf("detail = %+v", body.Data)
		}
	})

	t.Run("bad requests", func(t *testing.T) {
		for _, q := range []url.Values{{"kind": {"soap"}}, {"bucket": {"day"}}} {
			if code := get(t, q, nil); code != http.StatusBadRequest {
				t.Errorf("%v: status %d, want 400", q, code)
			}
		}
	})
}
