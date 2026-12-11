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

func TestRuntimeEndpoints_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live runtime API test")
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
	minute := int64(60000)
	run := func(session, service string, started time.Time, stopped *time.Time) []storage.ServiceRunEvent {
		base := storage.ServiceRunEvent{TenantID: tenantID, SessionID: session, ServiceName: strp(service), CommandName: strp("serve")}
		st := base
		st.Event, st.At, st.HeartbeatIntervalMs = storage.EventServiceStarted, started, &minute
		hb := base
		hb.Event, hb.At = storage.EventServiceHeartbeat, now.Add(-30*time.Second)
		if stopped == nil {
			return []storage.ServiceRunEvent{st, hb}
		}
		sp := base
		sp.Event, sp.At, sp.StopReason = storage.EventServiceStopped, *stopped, strp("error")
		return []storage.ServiceRunEvent{st, sp}
	}
	stopped := now.Add(-time.Hour)
	settings := storage.ServiceRunEvent{TenantID: tenantID, SessionID: "a", Event: storage.EventServiceConfig,
		At: now.Add(-2 * time.Hour), Settings: map[string]string{"storage": "postgres"}}
	events := append(run("a", "cli-a", now.Add(-2*time.Hour), nil), run("b", "cli-b", now.Add(-3*time.Hour), &stopped)...)
	events = append(events, settings)
	if err := storage.NewWriter(pool).TrackServiceRuns(ctx, events); err != nil {
		t.Fatalf("TrackServiceRuns: %v", err)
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

	get := func(t *testing.T, path string, query url.Values, out any) int {
		t.Helper()
		query.Set("from", now.Add(-24*time.Hour).Format(time.RFC3339))
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s%s?%s", ts.URL, path, query.Encode()), nil)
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

	t.Run("summary", func(t *testing.T) {
		var body struct{ Data storage.RuntimeSummary }
		if code := get(t, "/v1/metrics/runtime", url.Values{}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if body.Data.Running != 1 || body.Data.Starts != 2 || len(body.Data.Stops) != 1 || body.Data.Stops[0].Reason != "error" {
			t.Errorf("summary = %+v", body.Data)
		}
	})

	t.Run("summary filtered by service", func(t *testing.T) {
		var body struct{ Data storage.RuntimeSummary }
		if code := get(t, "/v1/metrics/runtime", url.Values{"service": {"cli-b"}}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if body.Data.Running != 0 || body.Data.Starts != 1 {
			t.Errorf("service=cli-b summary = %+v, want only the stopped run", body.Data)
		}
	})

	t.Run("series", func(t *testing.T) {
		var body struct{ Data []storage.RuntimePoint }
		if code := get(t, "/v1/metrics/runtime/series", url.Values{"bucket": {"day"}}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		var starts, failed int64
		for _, p := range body.Data {
			starts += p.Starts
			failed += p.FailedStops
		}
		if starts != 2 || failed != 1 {
			t.Errorf("series starts %d failed %d, want 2 and 1", starts, failed)
		}
	})

	t.Run("settings", func(t *testing.T) {
		var body struct{ Data storage.RuntimeSettings }
		if code := get(t, "/v1/metrics/runtime/settings", url.Values{}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if body.Data.Runs != 1 || len(body.Data.Settings) != 1 || body.Data.Settings[0].Values[0].Value != "postgres" {
			t.Errorf("settings = %+v", body.Data)
		}
	})

	t.Run("memory", func(t *testing.T) {
		row := storage.LogRow{TenantID: tenantID, Time: now.Add(-time.Hour), EventName: storage.EventServiceHeartbeat,
			CLIVersion: strp("1.0.0"), ConsentTier: "basic",
			LogAttributes: storage.Attrs{"cli.session_id": "a", "cli.service.uptime_ms": int64(60000), "cli.process.rss_bytes": int64(4096)}}
		if _, err := storage.NewWriter(pool).InsertLogs(ctx, []storage.LogRow{row}); err != nil {
			t.Fatal(err)
		}
		var body struct{ Data []storage.RuntimeMemoryPoint }
		if code := get(t, "/v1/metrics/runtime/memory", url.Values{}, &body); code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		if len(body.Data) != 1 || body.Data[0].Band != "<1h" || *body.Data[0].P50 != 4096 {
			t.Errorf("memory = %+v", body.Data)
		}
	})

	t.Run("series rejects an unknown bucket", func(t *testing.T) {
		if code := get(t, "/v1/metrics/runtime/series", url.Values{"bucket": {"minute"}}, nil); code != http.StatusBadRequest {
			t.Errorf("status %d, want 400", code)
		}
	})
}
