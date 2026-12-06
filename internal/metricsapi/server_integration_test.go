package metricsapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getargvio/argvio/internal/config"
	"github.com/getargvio/argvio/internal/errfp"
	"github.com/getargvio/argvio/internal/oidc/oidctest"
	"github.com/getargvio/argvio/internal/storage"
	"github.com/getargvio/argvio/internal/tenant"
)

func strp(s string) *string { return &s }

// testTiers is the ranking schema/allowlist/v1.yaml defines.
var testTiers = storage.TierRanks{"anonymous": 0, "basic": 1, "full": 2, "optin_plus": 3}

func signTestJWT(t *testing.T, secret string, tenantID uuid.UUID) string {
	t.Helper()
	claims := jwt.MapClaims{
		"tenant_id": tenantID.String(),
		"exp":       time.Now().Add(time.Hour).Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return s
}

// knownTraceID is an OTLP-shaped (32 lowercase hex) id for the first seeded
// span, so the trace detail endpoint, which rejects anything else, can fetch it.
const knownTraceID = "0af7651916cd43dd8448eb211c80319c"

func TestMetricsAPI_EndToEnd_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live metrics API test")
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
	otherTenantID := uuid.New()
	for _, id := range []uuid.UUID{tenantID, otherTenantID} {
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1,$2,$3)`, id, id.String(), "t"); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO tenant_config (tenant_id, tier_ceiling, tier_enforcement_mode) VALUES ($1, 'basic', 'strip')`, id); err != nil {
			t.Fatalf("seed tenant_config: %v", err)
		}
	}

	w := storage.NewWriter(pool)
	now := time.Now()
	var rows []storage.TraceRow
	for i := 0; i < 20; i++ {
		exitCode := int32(0)
		if i%4 == 0 {
			exitCode = 1
		}
		// Half the runs report resource usage; the rest are from a platform
		// that cannot measure it.
		var rss, cpu *int64
		if i < 10 {
			r, c := int64(i+1)*1_000_000, int64(i+1)
			rss, cpu = &r, &c
		}
		traceID := uuid.NewString()
		if i == 0 {
			traceID = knownTraceID
		}
		rows = append(rows, storage.TraceRow{
			PeakRSSBytes: rss, CPUTimeMs: cpu,
			Time: now.Add(-time.Duration(i) * time.Minute), TenantID: tenantID,
			TraceID: traceID, SpanID: uuid.NewString(), SpanName: "cli.command.deploy",
			StartTime: now, EndTime: now.Add(100 * time.Millisecond), DurationMs: 100,
			StatusCode: 1, CommandName: strp("deploy"), ExitCode: &exitCode, ConsentTier: "anonymous",
		})
	}
	if _, err := w.InsertTraces(ctx, rows); err != nil {
		t.Fatalf("insert traces: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('cagg_command_stats_hourly', NULL, NULL)`); err != nil {
		t.Fatalf("refresh hourly cagg: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('cagg_command_stats_daily', NULL, NULL)`); err != nil {
		t.Fatalf("refresh daily cagg: %v", err)
	}
	for _, cagg := range []string{"cagg_command_resources_hourly", "cagg_command_resources_daily"} {
		if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
			t.Fatalf("refresh %s: %v", cagg, err)
		}
	}

	// Sessions for the version footprint: 1.10.0 reports size and startup,
	// 1.9.0 only startup, and one anonymous-tier session reports nothing.
	var sessions []storage.LogRow
	addSession := func(i int, version string, size, startup *int64) {
		sessions = append(sessions, storage.LogRow{
			Time: now.Add(-time.Duration(i) * time.Minute), TenantID: tenantID, EventName: "cli.session.started",
			CLIVersion: strp(version), OS: strp("linux"), Arch: strp("amd64"), ConsentTier: "basic",
			BinarySizeBytes: size, StartupMs: startup, LogAttributes: storage.Attrs{"cli.install_id": fmt.Sprintf("inst-%d", i)},
		})
	}
	i64 := func(n int64) *int64 { return &n }
	addSession(1, "1.10.0", i64(20_000_000), i64(30))
	addSession(2, "1.10.0", i64(22_000_000), i64(50))
	addSession(3, "1.9.0", nil, i64(80))
	addSession(4, "1.9.0", nil, i64(90))
	sessions = append(sessions, storage.LogRow{
		Time: now, TenantID: tenantID, EventName: "cli.session.started",
		CLIVersion: strp("1.10.0"), OS: strp("linux"), Arch: strp("amd64"), ConsentTier: "anonymous",
	})
	if _, err := w.InsertLogs(ctx, sessions); err != nil {
		t.Fatalf("insert logs: %v", err)
	}
	if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate('cagg_session_footprint_daily', NULL, NULL)`); err != nil {
		t.Fatalf("refresh footprint cagg: %v", err)
	}

	secret := "test-signing-secret"
	resolver := tenant.NewCache(tenant.NewStore(pool), time.Minute)
	srv := NewServer(config.MetricsConfig{
		MaxResultPageSize:     1000,
		DefaultResultPageSize: 100,
		MaxTimeRangeSpan:      90 * 24 * time.Hour,
		QueryTimeout:          5 * time.Second,
	}, config.AuthConfig{
		Methods:       []config.AuthMethod{config.AuthMethodJWT},
		JWTSigningKey: secret,
	}, storage.NewQueryBuilder(pool), resolver, testTiers, "", slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	token := signTestJWT(t, secret, tenantID)
	fromParam := now.Add(-24 * time.Hour).Format(time.RFC3339)

	t.Run("no token is rejected", func(t *testing.T) {
		resp, err := http.Get(fmt.Sprintf("%s/v1/traces?from=%s", ts.URL, url.QueryEscape(fromParam)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", resp.StatusCode)
		}
	})

	t.Run("valid token returns only this tenant's traces", func(t *testing.T) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/traces?from=%s&limit=100", ts.URL, url.QueryEscape(fromParam)), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data []storage.TraceSummary `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(body.Data) != 20 {
			t.Fatalf("got %d traces, want 20", len(body.Data))
		}
	})

	t.Run("trace detail returns the run's spans, and only to its tenant", func(t *testing.T) {
		get := func(tok, id string) *http.Response {
			req, _ := http.NewRequest("GET", ts.URL+"/v1/traces/"+id, nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { resp.Body.Close() })
			return resp
		}
		resp := get(token, knownTraceID)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data storage.TraceDetail `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Data.TraceID != knownTraceID || len(body.Data.Spans) != 1 || body.Data.Events == nil {
			t.Errorf("detail = %+v, want one span and a non-null events list", body.Data)
		}
		if r := get(signTestJWT(t, secret, otherTenantID), knownTraceID); r.StatusCode != http.StatusNotFound {
			t.Errorf("other tenant: status = %d, want 404", r.StatusCode)
		}
		if r := get(token, "not-a-trace-id"); r.StatusCode != http.StatusBadRequest {
			t.Errorf("malformed id: status = %d, want 400", r.StatusCode)
		}
		if r := get(token, strings.Repeat("0", 32)); r.StatusCode != http.StatusNotFound {
			t.Errorf("unknown id: status = %d, want 404", r.StatusCode)
		}
	})

	t.Run("other tenant's token cannot see this tenant's data", func(t *testing.T) {
		otherToken := signTestJWT(t, secret, otherTenantID)
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/traces?from=%s", ts.URL, url.QueryEscape(fromParam)), nil)
		req.Header.Set("Authorization", "Bearer "+otherToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body struct {
			Data []storage.TraceSummary `json:"data"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		if len(body.Data) != 0 {
			t.Fatalf("other tenant's token saw %d rows, want 0", len(body.Data))
		}
	})

	t.Run("error rate reflects known 25%% error rate", func(t *testing.T) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/metrics/error-rate?from=%s&bucket=day", ts.URL, url.QueryEscape(fromParam)), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data []storage.ErrorRatePoint `json:"data"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		var totalInv, totalErr int64
		for _, p := range body.Data {
			totalInv += p.InvocationCount
			totalErr += p.ErrorCount
		}
		if totalInv != 20 || totalErr != 5 {
			t.Fatalf("invocations=%d errors=%d, want 20/5", totalInv, totalErr)
		}
	})

	get := func(t *testing.T, path string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	t.Run("resource usage reports percentiles and the reporting sample size", func(t *testing.T) {
		resp := get(t, "/v1/metrics/resource-usage?bucket=day&from="+url.QueryEscape(fromParam))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data []storage.ResourceUsagePoint `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var invocations, rssReported, cpuReported int64
		for _, p := range body.Data {
			if p.CommandName != "deploy" {
				t.Errorf("unexpected command %q", p.CommandName)
			}
			invocations += p.InvocationCount
			rssReported += p.PeakRSSBytes.ReportedCount
			cpuReported += p.CPUTimeMs.ReportedCount
			if p.PeakRSSBytes.ReportedCount > 0 && (p.PeakRSSBytes.P50 == nil || p.CPUTimeMs.P99 == nil) {
				t.Errorf("point with reported runs is missing percentiles: %+v", p)
			}
		}
		if invocations != 20 || rssReported != 10 || cpuReported != 10 {
			t.Fatalf("invocations=%d rss reported=%d cpu reported=%d, want 20/10/10", invocations, rssReported, cpuReported)
		}
	})

	t.Run("version footprint is ordered by version and says how many reported", func(t *testing.T) {
		resp := get(t, "/v1/metrics/version-footprint?from="+url.QueryEscape(now.Add(-72*time.Hour).Format(time.RFC3339)))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data []storage.VersionFootprintPoint `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(body.Data) != 2 {
			t.Fatalf("got %d versions, want 2: %+v", len(body.Data), body.Data)
		}
		old, cur := body.Data[0], body.Data[1]
		if *old.CLIVersion != "1.9.0" || *cur.CLIVersion != "1.10.0" {
			t.Fatalf("versions = %s, %s; want 1.9.0 then 1.10.0 (semver, not lexical)", *old.CLIVersion, *cur.CLIVersion)
		}
		if old.SessionCount != 2 || old.BinarySize.ReportedSessions != 0 || old.BinarySize.Median != nil || old.Startup.ReportedSessions != 2 {
			t.Errorf("1.9.0 = %+v, want 2 sessions, no size, startup from both", old)
		}
		if cur.SessionCount != 3 || cur.BinarySize.ReportedSessions != 2 || cur.BinarySize.ReportedInstalls != 2 || cur.Startup.ReportedSessions != 2 {
			t.Errorf("1.10.0 = %+v, want 3 sessions, 2 reporting size and startup from 2 installs", cur)
		}
		if cur.BinarySize.Min == nil || *cur.BinarySize.Min != 20_000_000 || cur.BinarySize.Max == nil || *cur.BinarySize.Max != 22_000_000 {
			t.Errorf("1.10.0 size min/max = %v/%v, want 20000000/22000000", cur.BinarySize.Min, cur.BinarySize.Max)
		}
	})

	t.Run("version footprint omits figures nobody reported", func(t *testing.T) {
		resp := get(t, "/v1/metrics/version-footprint?cli_version=1.9.0&from="+url.QueryEscape(now.Add(-72*time.Hour).Format(time.RFC3339)))
		defer resp.Body.Close()
		var raw struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(raw.Data) != 1 {
			t.Fatalf("got %d versions, want 1", len(raw.Data))
		}
		size, _ := raw.Data[0]["binary_size_bytes"].(map[string]any)
		if size["reported_sessions"] != float64(0) {
			t.Errorf("reported_sessions = %v, want 0", size["reported_sessions"])
		}
		for _, k := range []string{"median", "min", "max"} {
			if _, present := size[k]; present {
				t.Errorf("binary_size_bytes.%s should be absent when nothing reported", k)
			}
		}
	})

	t.Run("resource usage rejects an unsupported bucket", func(t *testing.T) {
		resp := get(t, "/v1/metrics/resource-usage?bucket=minute&from="+url.QueryEscape(fromParam))
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", resp.StatusCode)
		}
	})

	t.Run("multi-value command filter ORs values", func(t *testing.T) {
		resp := get(t, fmt.Sprintf("/v1/traces?from=%s&command=deploy,nonexistent&command=other", url.QueryEscape(fromParam)))
		defer resp.Body.Close()
		var body struct {
			Data []storage.TraceSummary `json:"data"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		if len(body.Data) != 20 {
			t.Fatalf("got %d traces, want 20", len(body.Data))
		}
	})

	t.Run("bucket values are validated per endpoint", func(t *testing.T) {
		cases := []struct {
			path   string
			status int
		}{
			{"/v1/metrics/command-frequency?bucket=week", http.StatusOK},
			{"/v1/metrics/exit-codes?bucket=month", http.StatusOK},
			{"/v1/metrics/ci-split?bucket=hour", http.StatusOK},
			{"/v1/metrics/cohorts?bucket=week", http.StatusOK},
			{"/v1/metrics/active-installs?bucket=month", http.StatusOK},
			{"/v1/metrics/retention?bucket=day", http.StatusOK},
			{"/v1/metrics/error-types?bucket=hour", http.StatusOK},
			{"/v1/metrics/friction?bucket=month", http.StatusOK},
			{"/v1/metrics/friction?bucket=year", http.StatusBadRequest},
			{"/v1/metrics/install-funnel?bucket=month", http.StatusOK},
			{"/v1/metrics/install-activation?bucket=week", http.StatusOK},
			{"/v1/metrics/version-changes?bucket=day", http.StatusOK},
			{"/v1/metrics/install-coverage?bucket=week", http.StatusOK},
			{"/v1/metrics/install-methods?bucket=week", http.StatusOK},
			{"/v1/metrics/new-vs-returning?bucket=month", http.StatusOK},
			{"/v1/metrics/session-length?x=1", http.StatusOK},
			{"/v1/metrics/session-sequences?min_length=2", http.StatusOK},
			{"/v1/metrics/session-sequences?min_length=0", http.StatusBadRequest},
			{"/v1/metrics/session-sequences?min_length=6", http.StatusBadRequest},
			{"/v1/metrics/session-sequences?min_length=two", http.StatusBadRequest},
			{"/v1/metrics/latency-cold-warm?bucket=week", http.StatusOK},
			{"/v1/metrics/latency-cold-warm?bucket=year", http.StatusBadRequest},
			{"/v1/metrics/retries?window_seconds=120", http.StatusOK},
			{"/v1/metrics/retries?window_seconds=0", http.StatusBadRequest},
			{"/v1/metrics/retries?window_seconds=3601", http.StatusBadRequest},
			{"/v1/metrics/retries?window_seconds=ten", http.StatusBadRequest},
			{"/v1/metrics/session-environment?dimension=shell", http.StatusOK},
			{"/v1/metrics/session-environment?dimension=runtime_version&limit=3", http.StatusOK},
			{"/v1/metrics/session-environment?limit=5", http.StatusBadRequest},
			{"/v1/metrics/session-environment?dimension=hostname", http.StatusBadRequest},
			{"/v1/metrics/unknown-commands?bucket=day", http.StatusOK},
			{"/v1/metrics/unknown-commands?bucket=week&limit=3", http.StatusOK},
			{"/v1/metrics/unknown-commands?bucket=year", http.StatusBadRequest},
			{"/v1/metrics/unknown-commands?attr.cli.command.suggestion=deploy", http.StatusBadRequest},
			{"/v1/metrics/feature-discovery?kind=feature", http.StatusOK},
			{"/v1/metrics/feature-discovery?kind=flag", http.StatusOK},
			{"/v1/metrics/feature-discovery?kind=command", http.StatusBadRequest},
			{"/v1/metrics/install-methods?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/new-vs-returning?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/install-funnel?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/install-coverage?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/cohorts?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/retention?bucket=hour", http.StatusBadRequest},
			{"/v1/metrics/latency?bucket=year", http.StatusBadRequest},
			// Aggregates carry no attribute columns, so attribute filters
			// are rejected instead of silently returning unfiltered data.
			{"/v1/metrics/latency?attr.cli.ci_provider=github_actions", http.StatusBadRequest},
			{"/v1/metrics/error-rate?attr_contains.cli.ci_provider=github", http.StatusBadRequest},
			{"/v1/metrics/version-footprint?attr_in.cli.ci_provider=github_actions", http.StatusBadRequest},
			{"/v1/metrics/session-environment?dimension=shell&attr.cli.ci_provider=x", http.StatusBadRequest},
			{"/v1/metrics/latency?attr_regex.cli.ci_provider=^github", http.StatusBadRequest},
			{"/v1/traces?attr.cli.ci_provider=github_actions", http.StatusOK},
			{"/v1/traces?attr_regex.cli.ci_provider=^git(hub|lab)_&attr_contains.cli.ci_provider=git", http.StatusOK},
			{"/v1/traces?attr_regex.cli.ci_provider=(unclosed", http.StatusBadRequest},
			{"/v1/traces?attr_regex.cli.ci_provider=" + strings.Repeat("a", 129), http.StatusBadRequest},
			{"/v1/traces?attr_regex.a=x&attr_regex.b=x&attr_regex.c=x&attr_regex.d=x", http.StatusBadRequest},
		}
		for _, c := range cases {
			resp := get(t, c.path+"&from="+url.QueryEscape(fromParam))
			resp.Body.Close()
			if resp.StatusCode != c.status {
				t.Errorf("%s: status = %d, want %d", c.path, resp.StatusCode, c.status)
			}
		}
	})

	t.Run("dimensions endpoint needs no time range", func(t *testing.T) {
		resp := get(t, "/v1/meta/dimensions")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var body struct {
			Data storage.Dimensions `json:"data"`
		}
		json.NewDecoder(resp.Body).Decode(&body)
		if !slices.Equal(body.Data.CommandNames, []string{"deploy"}) {
			t.Fatalf("command_name = %v, want [deploy]", body.Data.CommandNames)
		}
	})

	t.Run("tampered JWT signature is rejected", func(t *testing.T) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/traces?from=%s", ts.URL, url.QueryEscape(fromParam)), nil)
		req.Header.Set("Authorization", "Bearer "+token+"tampered")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401 for tampered token", resp.StatusCode)
		}
	})

	t.Run("time range wider than MaxTimeRangeSpan is rejected", func(t *testing.T) {
		tooOld := now.Add(-365 * 24 * time.Hour).Format(time.RFC3339)
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/v1/traces?from=%s", ts.URL, url.QueryEscape(tooOld)), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want 400 for oversized time range", resp.StatusCode)
		}
	})

	t.Run("error fingerprints are tenant scoped and honor the current tier ceiling", func(t *testing.T) {
		setCeiling := func(id uuid.UUID, tier string) {
			t.Helper()
			if _, err := pool.Exec(ctx, `UPDATE tenant_config SET tier_ceiling = $2 WHERE tenant_id = $1`, id, tier); err != nil {
				t.Fatalf("set ceiling: %v", err)
			}
		}
		setCeiling(tenantID, "full")
		setCeiling(otherTenantID, "full")
		defer setCeiling(tenantID, "basic")
		defer setCeiling(otherTenantID, "basic")

		msg := "open /home/alice/.toolrc: permission denied"
		fp, _ := errfp.Compute(msg, "")
		var errs []storage.LogRow
		for i, id := range []uuid.UUID{tenantID, tenantID, otherTenantID} {
			errs = append(errs, storage.LogRow{
				Time: now.Add(-time.Duration(i) * time.Minute), TenantID: id, EventName: errfp.EventName,
				CommandName: strp("deploy"), CLIVersion: strp("1.10.0"), ConsentTier: "full", ErrorFingerprint: &fp.Fingerprint,
				LogAttributes: storage.Attrs{"cli.install_id": fmt.Sprintf("inst-%d", i), errfp.AttrMessage: msg},
			})
		}
		if _, err := w.InsertLogs(ctx, errs); err != nil {
			t.Fatalf("insert error logs: %v", err)
		}

		fetch := func(t *testing.T) []storage.ErrorFingerprint {
			t.Helper()
			resp := get(t, "/v1/metrics/error-fingerprints?from="+url.QueryEscape(fromParam))
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			var body struct {
				Data []storage.ErrorFingerprint `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			return body.Data
		}

		got := fetch(t)
		if len(got) != 1 || got[0].Fingerprint != fp.Fingerprint || got[0].EventCount != 2 || got[0].AffectedInstalls != 2 {
			t.Fatalf("got %+v, want this tenant's 2 events under %s", got, fp.Fingerprint)
		}
		if got[0].Message == nil || *got[0].Message != "open <path>: permission denied" {
			t.Errorf("message = %v, want the normalized sample", got[0].Message)
		}

		// Lowering the ceiling takes effect at once: it's read per query, not
		// from the API-key cache.
		setCeiling(tenantID, "basic")
		if got := fetch(t); len(got) != 0 {
			t.Errorf("after lowering the ceiling to basic: got %+v, want none", got)
		}
	})

	t.Run("error types group by reason on request, tenant scoped", func(t *testing.T) {
		var errs []storage.LogRow
		add := func(id uuid.UUID, reason string, n int) {
			for range n {
				errs = append(errs, storage.LogRow{
					Time: now.Add(-time.Minute), TenantID: id, EventName: "cli.error.raised", CommandName: strp("login"),
					ConsentTier: "basic", LogAttributes: storage.Attrs{"cli.error.type": "auth", "cli.error.reason": reason},
				})
			}
		}
		add(tenantID, "no-token", 2)
		add(tenantID, "expired-token", 1)
		add(otherTenantID, "no-token", 7)
		if _, err := w.InsertLogs(ctx, errs); err != nil {
			t.Fatalf("insert error logs: %v", err)
		}
		query := "/v1/metrics/error-types?bucket=day&command=login&from=" + url.QueryEscape(fromParam)

		resp := get(t, query+"&group_by=reason")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var byReason struct {
			Data []storage.ErrorReasonPoint `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&byReason); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got := map[string]int64{}
		for _, p := range byReason.Data {
			got[*p.ErrorType+"/"+*p.ErrorReason] += p.ErrorCount
		}
		if len(got) != 2 || got["auth/no-token"] != 2 || got["auth/expired-token"] != 1 {
			t.Errorf("group_by=reason: %v, want this tenant's no-token=2, expired-token=1", got)
		}

		// The default shape is unchanged: no error_reason key at all.
		resp = get(t, query)
		defer resp.Body.Close()
		var byType struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&byType); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(byType.Data) != 1 || byType.Data[0]["error_count"] != float64(3) {
			t.Errorf("default grouping: %v, want one auth row with 3 errors", byType.Data)
		}
		if _, ok := byType.Data[0]["error_reason"]; ok {
			t.Error("default grouping should not carry error_reason")
		}

		resp = get(t, query+"&group_by=message")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("group_by=message: status = %d, want 400", resp.StatusCode)
		}
	})

	t.Run("counters list and series, tenant scoped", func(t *testing.T) {
		at := now.Add(-2 * time.Hour)
		var points []storage.MetricRow
		add := func(id uuid.UUID, name, label string, v float64) {
			attrs := storage.Attrs{"cli.counter.name": name}
			if label != "" {
				attrs["cli.counter.label"] = label
			}
			points = append(points, storage.MetricRow{
				Time: at, TenantID: id, MetricName: "cli.counter", MetricType: "sum", Value: &v,
				CommandName: strp("scan"), ConsentTier: "anonymous", DatapointAttributes: attrs,
			})
		}
		add(tenantID, "schemes.seen", "bearer", 3)
		add(tenantID, "schemes.seen", "apikey", 1)
		add(tenantID, "crackers.found", "", 2)
		add(otherTenantID, "schemes.seen", "bearer", 50)
		add(otherTenantID, "leaked", "", 9)
		if _, err := w.InsertMetrics(ctx, points); err != nil {
			t.Fatalf("insert counters: %v", err)
		}
		for _, cagg := range []string{"cagg_counters_hourly", "cagg_counters_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatalf("refresh %s: %v", cagg, err)
			}
		}
		query := "/v1/metrics/counters?from=" + url.QueryEscape(fromParam)

		resp := get(t, query)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: status = %d, want 200", resp.StatusCode)
		}
		var list struct {
			Data storage.CounterList `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(list.Data.Counters) != 2 || list.Data.Counters[0].Name != "schemes.seen" || list.Data.Counters[0].Total != 4 || list.Data.Counters[1].Total != 2 {
			t.Errorf("list = %+v, want this tenant's schemes.seen 4 then crackers.found 2", list.Data.Counters)
		}

		resp = get(t, query+"&name=schemes.seen&bucket=day")
		defer resp.Body.Close()
		var detail struct {
			Data storage.CounterDetail `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var total float64
		for _, p := range detail.Data.Series {
			total += p.Total
		}
		if total != 4 || len(detail.Data.Labels) != 2 || *detail.Data.Labels[0].Label != "bearer" {
			t.Errorf("series = %+v, want 4 in total, bearer then apikey", detail.Data)
		}

		resp = get(t, query+"&name=leaked")
		defer resp.Body.Close()
		detail.Data = storage.CounterDetail{}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(detail.Data.Series) != 0 || len(detail.Data.Labels) != 0 {
			t.Errorf("another tenant's counter leaked: %+v", detail.Data)
		}

		for _, bad := range []string{"&label=bearer", "&name=schemes.seen&bucket=minute"} {
			resp = get(t, query+bad)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", bad, resp.StatusCode)
			}
		}
	})

	t.Run("counters filter by service, and services lists the CLIs", func(t *testing.T) {
		at := now.Add(-2 * time.Hour)
		var points []storage.MetricRow
		add := func(id uuid.UUID, service string, v float64) {
			points = append(points, storage.MetricRow{
				Time: at, TenantID: id, MetricName: "cli.counter", MetricType: "sum", Value: &v,
				CommandName: strp("scan"), ConsentTier: "anonymous",
				ResourceAttributes:  storage.Attrs{"service.name": service},
				DatapointAttributes: storage.Attrs{"cli.counter.name": "per.cli"},
			})
		}
		add(tenantID, "cli-a", 5)
		add(tenantID, "cli-b", 7)
		add(otherTenantID, "cli-hidden", 9)
		if _, err := w.InsertMetrics(ctx, points); err != nil {
			t.Fatalf("insert counters: %v", err)
		}
		for _, cagg := range []string{"cagg_counters_hourly", "cagg_counters_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatalf("refresh %s: %v", cagg, err)
			}
		}
		from := "?from=" + url.QueryEscape(fromParam)
		total := func(t *testing.T, query string) float64 {
			t.Helper()
			resp := get(t, "/v1/metrics/counters"+from+query)
			defer resp.Body.Close()
			var list struct {
				Data storage.CounterList `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
				t.Fatalf("decode: %v", err)
			}
			for _, c := range list.Data.Counters {
				if c.Name == "per.cli" {
					return c.Total
				}
			}
			return 0
		}
		if got := total(t, ""); got != 12 {
			t.Errorf("all CLIs: per.cli = %v, want 12", got)
		}
		if got := total(t, "&service=cli-b"); got != 7 {
			t.Errorf("service=cli-b: per.cli = %v, want 7", got)
		}
		if got := total(t, "&service=cli-a,cli-b"); got != 12 {
			t.Errorf("service=cli-a,cli-b: per.cli = %v, want 12", got)
		}

		resp := get(t, "/v1/metrics/services"+from)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("services: status = %d, want 200", resp.StatusCode)
		}
		var services struct {
			Data []storage.VendorService `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&services); err != nil {
			t.Fatalf("decode: %v", err)
		}
		names := map[string]bool{}
		for _, s := range services.Data {
			if s.Name != nil {
				names[*s.Name] = true
			}
		}
		if !names["cli-a"] || !names["cli-b"] || names["cli-hidden"] {
			t.Errorf("services = %+v, want cli-a and cli-b, never another tenant's", services.Data)
		}
	})

	t.Run("counter detail groups and filters by dimension", func(t *testing.T) {
		at := now.Add(-2 * time.Hour)
		var points []storage.MetricRow
		add := func(label string, v float64) {
			points = append(points, storage.MetricRow{
				Time: at, TenantID: tenantID, MetricName: "cli.counter", MetricType: "sum", Value: &v,
				CommandName: strp("scan"), ConsentTier: "anonymous",
				DatapointAttributes: storage.Attrs{"cli.counter.name": "vulns.found", "cli.counter.label": label},
			})
		}
		add("check=bola;severity=high", 5)
		add("check=jwt;severity=high", 2)
		add("check=jwt;severity=low", 3)
		if _, err := w.InsertMetrics(ctx, points); err != nil {
			t.Fatalf("insert counters: %v", err)
		}
		for _, cagg := range []string{"cagg_counters_hourly", "cagg_counters_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatalf("refresh %s: %v", cagg, err)
			}
		}
		query := "/v1/metrics/counters?from=" + url.QueryEscape(fromParam) + "&name=vulns.found&bucket=day"

		resp := get(t, query+"&group_by=severity&where=check:jwt,check:bola")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var detail struct {
			Data storage.CounterDetail `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		g := detail.Data.Groups
		if len(g) != 2 || g[0].Dims["severity"] == nil || *g[0].Dims["severity"] != "high" || g[0].Total != 7 || g[1].Total != 3 {
			t.Errorf("groups = %+v, want high 7 then low 3", g)
		}

		resp = get(t, query+"&where=severity:low")
		defer resp.Body.Close()
		detail.Data = storage.CounterDetail{}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(detail.Data.Series) != 1 || detail.Data.Series[0].Total != 3 || detail.Data.Groups != nil {
			t.Errorf("where=severity:low = %+v, want 3 and no groups", detail.Data)
		}

		base := "/v1/metrics/counters?from=" + url.QueryEscape(fromParam)
		for _, bad := range []string{
			base + "&group_by=severity",
			query + "&where=severity",
			query + "&group_by=a,b,c",
			query + "&group_by=Severity",
			query + "&where=check:a%3Db",
		} {
			resp = get(t, bad)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", bad, resp.StatusCode)
			}
		}
	})

	t.Run("metric definitions are the tenant's catalog, read-only", func(t *testing.T) {
		spec := json.RawMessage(`{"name":"vulns.found","kind":"counter","title":"Vulnerabilities found"}`)
		for _, id := range []uuid.UUID{tenantID, otherTenantID} {
			if _, err := w.ApplyMetricDefinitions(ctx, id, "vulnapi-"+id.String()[:4], []storage.MetricDefinitionInput{{Name: "vulns.found", Kind: "counter", Spec: spec}}, "test", now); err != nil {
				t.Fatal(err)
			}
		}
		resp := get(t, "/v1/metric-definitions")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 without a time range", resp.StatusCode)
		}
		var out struct {
			Data []storage.MetricDefinition `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		var declared []storage.MetricDefinition
		for _, d := range out.Data {
			if d.Declared {
				declared = append(declared, d)
			}
		}
		if len(declared) != 1 || declared[0].Service != "vulnapi-"+tenantID.String()[:4] || !strings.Contains(string(declared[0].Definition), "Vulnerabilities found") {
			t.Errorf("declared = %+v, want only this tenant's vulns.found", declared)
		}

		resp = get(t, "/v1/metric-definitions?service=nope")
		defer resp.Body.Close()
		out.Data = nil
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Data) != 0 {
			t.Errorf("unknown service: %+v err=%v, want none", out.Data, err)
		}
	})

	t.Run("values list and detail with hit rate", func(t *testing.T) {
		counts := make([]int64, storage.ValueBucketCount)
		counts[0], counts[3] = 1, 3
		n := int64(4)
		row := storage.MetricRow{
			Time: now.Add(-2 * time.Hour), TenantID: tenantID, MetricName: "cli.value", MetricType: "histogram",
			HistogramCount: &n, HistogramSum: f64ptr(12), HistogramMin: f64ptr(0), HistogramMax: f64ptr(5),
			HistogramBucketBounds: storage.ValueBounds, HistogramBucketCounts: counts, ConsentTier: "anonymous",
			DatapointAttributes: storage.Attrs{"cli.value.name": "scan.findings", "cli.value.unit": "1"},
		}
		if _, err := w.InsertMetrics(ctx, []storage.MetricRow{row}); err != nil {
			t.Fatal(err)
		}
		for _, cagg := range []string{"cagg_values_hourly", "cagg_values_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatal(err)
			}
		}
		resp := get(t, "/v1/metrics/values?from="+url.QueryEscape(fromParam)+"&name=scan.findings&bucket=day")
		defer resp.Body.Close()
		var detail struct {
			Data storage.ValueDetail `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatal(err)
		}
		if detail.Data.Stats.Count != 4 || detail.Data.Stats.HitRate == nil || *detail.Data.Stats.HitRate != 0.75 || detail.Data.Unit != "1" {
			t.Errorf("detail = %+v, want 4 runs, hit rate 0.75", detail.Data)
		}
	})

	t.Run("ratios come from the catalog", func(t *testing.T) {
		defs := []storage.MetricDefinitionInput{
			{Name: "hits", Kind: "counter", Spec: json.RawMessage(`{"name":"hits","kind":"counter","title":"Hits"}`)},
			{Name: "hits.per_session", Kind: "ratio", Spec: json.RawMessage(`{"name":"hits.per_session","kind":"ratio","title":"Hits per session","numerator":{"metric":"hits"},"denominator":{"builtin":"sessions"},"scale":1}`)},
			{Name: "hits.per_hit", Kind: "ratio", Spec: json.RawMessage(`{"name":"hits.per_hit","kind":"ratio","title":"1","numerator":{"metric":"hits"},"denominator":{"metric":"hits"},"scale":100}`)},
			{Name: "broken", Kind: "ratio", Spec: json.RawMessage(`{"name":"broken","kind":"ratio","title":"B","numerator":{"metric":"gone"},"denominator":{"metric":"hits"},"scale":1}`)},
		}
		if _, err := w.ApplyMetricDefinitions(ctx, tenantID, "ratio-cli", defs, "test", now); err != nil {
			t.Fatal(err)
		}
		v := 4.0
		if _, err := w.InsertMetrics(ctx, []storage.MetricRow{{Time: now.Add(-2 * time.Hour), TenantID: tenantID, MetricName: "cli.counter", MetricType: "sum",
			Value: &v, ConsentTier: "anonymous", ResourceAttributes: storage.Attrs{"service.name": "ratio-cli"}, DatapointAttributes: storage.Attrs{"cli.counter.name": "hits"}}}); err != nil {
			t.Fatal(err)
		}
		for _, cagg := range []string{"cagg_counters_hourly", "cagg_counters_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatal(err)
			}
		}
		base := "/v1/metrics/ratios?from=" + url.QueryEscape(fromParam) + "&service=ratio-cli&name="
		resp := get(t, base+"hits.per_hit")
		defer resp.Body.Close()
		var out struct {
			Data struct {
				Name  string             `json:"name"`
				Total storage.RatioPoint `json:"total"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Data.Total.Value == nil || *out.Data.Total.Value != 100 || out.Data.Total.Numerator != 4 {
			t.Errorf("hits.per_hit = %+v, want 4 / 4 × 100", out.Data.Total)
		}
		for path, want := range map[string]int{
			base + "hits.per_session":             http.StatusOK,
			base + "hits.per_session&bucket=hour": http.StatusBadRequest,
			base + "hits":                         http.StatusNotFound,
			base + "nope":                         http.StatusNotFound,
			base + "broken":                       http.StatusNotFound,
			"/v1/metrics/ratios?from=" + url.QueryEscape(fromParam) + "&name=hits.per_hit": http.StatusBadRequest,
		} {
			resp := get(t, path)
			resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("%s: status = %d, want %d", path, resp.StatusCode, want)
			}
		}
	})

	t.Run("measures list and series, tenant scoped", func(t *testing.T) {
		at := now.Add(-2 * time.Hour)
		var points []storage.MetricRow
		add := func(id uuid.UUID, name, label string, bucket int, runs int64, ms float64) {
			attrs := storage.Attrs{"cli.measure.name": name}
			if label != "" {
				attrs["cli.measure.label"] = label
			}
			counts := make([]int64, storage.MeasureBucketCount)
			counts[bucket] = runs
			points = append(points, storage.MetricRow{
				Time: at, TenantID: id, MetricName: "cli.measure", MetricType: "histogram", Unit: strp("ms"),
				HistogramCount: &runs, HistogramSum: &ms, HistogramBucketBounds: storage.MeasureBounds, HistogramBucketCounts: counts,
				CommandName: strp("crack"), ConsentTier: "anonymous", DatapointAttributes: attrs,
			})
		}
		add(tenantID, "john.run", "hmac", 5, 8, 2400) // (100, 500]
		add(tenantID, "john.run", "md5", 8, 2, 14000) // (5000, 10000]
		add(tenantID, "scan.duration", "", 3, 4, 120) // (10, 50]
		add(otherTenantID, "john.run", "hmac", 5, 50, 15000)
		add(otherTenantID, "leaked", "", 0, 9, 4)
		if _, err := w.InsertMetrics(ctx, points); err != nil {
			t.Fatalf("insert measures: %v", err)
		}
		for _, cagg := range []string{"cagg_measures_hourly", "cagg_measures_daily"} {
			if _, err := pool.Exec(ctx, `CALL refresh_continuous_aggregate($1, NULL, NULL)`, cagg); err != nil {
				t.Fatalf("refresh %s: %v", cagg, err)
			}
		}
		query := "/v1/metrics/measures?from=" + url.QueryEscape(fromParam)

		resp := get(t, query)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list: status = %d, want 200", resp.StatusCode)
		}
		var list struct {
			Data storage.MeasureList `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ms := list.Data.Measures
		if len(ms) != 2 || ms[0].Name != "john.run" || ms[0].Count != 10 || ms[0].LabelCount != 2 || ms[1].Name != "scan.duration" || ms[1].Count != 4 {
			t.Fatalf("list = %+v, want this tenant's john.run (10 runs, 2 labels) then scan.duration (4)", ms)
		}
		if ms[0].P50 == nil || *ms[0].P50 < 100 || *ms[0].P50 > 500 || ms[0].P99 == nil || *ms[0].P99 < 5000 {
			t.Errorf("john.run p50/p99 = %v/%v, want p50 in (100,500] and p99 above 5000", ms[0].P50, ms[0].P99)
		}

		resp = get(t, query+"&name=john.run&bucket=day")
		defer resp.Body.Close()
		var detail struct {
			Data storage.MeasureDetail `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var runs int64
		for _, p := range detail.Data.Series {
			runs += p.Count
		}
		if runs != 10 || len(detail.Data.Labels) != 2 || *detail.Data.Labels[0].Label != "hmac" || detail.Data.Labels[0].Count != 8 {
			t.Errorf("series = %+v, want 10 runs in total, hmac (8) then md5", detail.Data)
		}

		resp = get(t, query+"&name=leaked")
		defer resp.Body.Close()
		detail.Data = storage.MeasureDetail{}
		if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(detail.Data.Series) != 0 || len(detail.Data.Labels) != 0 {
			t.Errorf("another tenant's measure leaked: %+v", detail.Data)
		}

		for _, bad := range []string{"&label=hmac", "&name=john.run&bucket=minute"} {
			resp = get(t, query+bad)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", bad, resp.StatusCode)
			}
		}
	})
}

// TestMetricsAPI_OIDC_Live runs the whole path against a real Postgres: a
// verified OIDC identity, resolved through tenant_members, scopes every query
// to a tenant it owns.
func TestMetricsAPI_OIDC_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live metrics API OIDC test")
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
	store := tenant.NewStore(pool)

	suffix := uuid.NewString()[:8]
	acme, err := store.CreateTenant(ctx, "oidc-acme-"+suffix, "Acme")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateTenant(ctx, "oidc-beta-"+suffix, "Beta")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.CreateTenant(ctx, "oidc-foreign-"+suffix, "Foreign")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	var rows []storage.TraceRow
	for i := 0; i < 7; i++ {
		rows = append(rows, storage.TraceRow{
			Time: now.Add(-time.Duration(i) * time.Minute), TenantID: acme.ID,
			TraceID: uuid.NewString(), SpanID: uuid.NewString(), SpanName: "cli.command.deploy",
			StartTime: now, EndTime: now.Add(time.Millisecond), DurationMs: 1,
			StatusCode: 1, CommandName: strp("deploy"), ConsentTier: "anonymous",
		})
	}
	if _, err := storage.NewWriter(pool).InsertTraces(ctx, rows); err != nil {
		t.Fatalf("insert traces: %v", err)
	}

	idp := oidctest.New(t)
	for _, m := range []struct {
		sub string
		t   uuid.UUID
	}{{"solo", acme.ID}, {"both", acme.ID}, {"both", beta.ID}} {
		if _, _, err := store.AddMember(ctx, m.t, idp.Issuer(), m.sub, ""); err != nil {
			t.Fatalf("AddMember: %v", err)
		}
	}
	idp.AddOpaque("opaque-both", "both", nil)
	if _, _, err := store.AddMember(ctx, acme.ID, idp.Issuer(), "owner", "admin"); err != nil {
		t.Fatalf("AddMember admin: %v", err)
	}

	srv := NewServer(config.MetricsConfig{
		MaxResultPageSize: 1000, DefaultResultPageSize: 100,
		MaxTimeRangeSpan: 90 * 24 * time.Hour, QueryTimeout: 5 * time.Second,
	}, config.AuthConfig{
		Methods: []config.AuthMethod{config.AuthMethodOIDC},
		OIDC: config.OIDCConfig{
			IssuerURL: idp.Issuer(), Audience: oidctest.Audience, JWKSCacheTTL: time.Hour,
			RequiredScopes: []string{"metrics:read"},
			Introspection: config.OIDCIntrospectionConfig{
				Enabled: true, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret,
				CacheTTL: time.Minute, NegativeCacheTTL: time.Second,
			},
		},
	}, storage.NewQueryBuilder(pool), tenant.NewCache(store, time.Minute), testTiers, "",
		slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	srv.Catalog = storage.NewWriter(pool)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	from := url.QueryEscape(now.Add(-24 * time.Hour).Format(time.RFC3339))
	call := func(t *testing.T, path, token, tenantHeader string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if tenantHeader != "" {
			req.Header.Set(TenantHeader, tenantHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	traceCount := func(t *testing.T, token, tenantHeader string) int {
		t.Helper()
		status, body := call(t, "/v1/traces?from="+from, token, tenantHeader)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body %s", status, body)
		}
		var out struct {
			Data []storage.TraceSummary `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return len(out.Data)
	}

	solo := idp.Sign(t, idp.Claims("solo"))
	both := idp.Sign(t, idp.Claims("both"))

	t.Run("the dashboard layout: default from the catalog, saved by an admin", func(t *testing.T) {
		owner := idp.Sign(t, idp.Claims("owner"))
		send := func(method, path, token, body string) (int, string) {
			req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}
		catalogFile := "version: 1\nservice: layout-cli\nmetrics:\n  - {name: vulns.found, kind: counter, title: V}\n  - {name: scan.findings, kind: value, title: F}\n"
		if code, body := send("PUT", "/v1/metric-definitions/layout-cli", owner, catalogFile); code != http.StatusOK {
			t.Fatalf("catalog = %d %s", code, body)
		}
		type layout struct {
			Data struct {
				Saved bool `json:"saved"`
				Cards []struct {
					Metric, CardType, Kind, Status string
				} `json:"cards"`
			} `json:"data"`
		}
		read := func() layout {
			code, body := send("GET", "/v1/dashboard/cards?service=layout-cli", solo, "")
			if code != http.StatusOK {
				t.Fatalf("GET = %d %s", code, body)
			}
			var l layout
			_ = json.Unmarshal([]byte(strings.ReplaceAll(body, "card_type", "CardType")), &l)
			return l
		}
		if l := read(); l.Data.Saved || len(l.Data.Cards) != 4 || l.Data.Cards[0].Metric != "scan.findings" || l.Data.Cards[1].CardType != "distribution" {
			t.Errorf("default layout = %+v, want kpi+distribution for the value, kpi+trend for the counter", l.Data)
		}
		valid := `{"cards":[{"metric":"vulns.found","card_type":"breakdown","options":{"dim":"severity"}},{"metric":"scan.findings","card_type":"kpi"}]}`
		if code, _ := send("PUT", "/v1/dashboard/cards/layout-cli", solo, valid); code != http.StatusForbidden {
			t.Errorf("viewer PUT = %d, want 403", code)
		}
		for _, bad := range []string{
			`{"cards":[{"metric":"nope","card_type":"kpi"}]}`,
			`{"cards":[{"metric":"vulns.found","card_type":"distribution"}]}`,
			`{"cards":[{"metric":"vulns.found","card_type":"kpi","options":[1]}]}`,
			`{}`,
		} {
			if code, _ := send("PUT", "/v1/dashboard/cards/layout-cli", owner, bad); code != http.StatusBadRequest {
				t.Errorf("%s = %d, want 400", bad, code)
			}
		}
		if code, body := send("PUT", "/v1/dashboard/cards/layout-cli", owner, valid); code != http.StatusNoContent {
			t.Fatalf("admin PUT = %d %s", code, body)
		}
		if l := read(); !l.Data.Saved || len(l.Data.Cards) != 2 || l.Data.Cards[0].CardType != "breakdown" || l.Data.Cards[0].Status != "ok" {
			t.Errorf("saved layout = %+v", l.Data)
		}
		// The value leaves the catalog: its card stays, flagged.
		if code, _ := send("PUT", "/v1/metric-definitions/layout-cli", owner, "version: 1\nservice: layout-cli\nmetrics:\n  - {name: vulns.found, kind: counter, title: V}\n"); code != http.StatusOK {
			t.Fatal("catalog update failed")
		}
		if l := read(); len(l.Data.Cards) != 2 || l.Data.Cards[1].Status != "deprecated" {
			t.Errorf("after removal = %+v, want scan.findings flagged deprecated", l.Data)
		}
		if code, _ := send("PUT", "/v1/dashboard/cards/layout-cli", owner, `{"cards":[]}`); code != http.StatusNoContent {
			t.Error("clearing the layout failed")
		}
		if l := read(); l.Data.Saved {
			t.Error("an empty layout goes back to the default")
		}
	})

	t.Run("only an admin member may replace a metric catalog", func(t *testing.T) {
		put := func(token string) int {
			req, _ := http.NewRequest("PUT", ts.URL+"/v1/metric-definitions/vulnapi",
				strings.NewReader("version: 1\nservice: vulnapi\nmetrics:\n  - {name: vulns.found, kind: counter, title: V}\n"))
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		if code := put(idp.Sign(t, idp.Claims("owner"))); code != http.StatusOK {
			t.Errorf("admin member = %d, want 200", code)
		}
		if code := put(solo); code != http.StatusForbidden {
			t.Errorf("viewer member = %d, want 403", code)
		}
	})

	t.Run("one membership: JWT needs no header and sees only that tenant", func(t *testing.T) {
		if n := traceCount(t, solo, ""); n != 7 {
			t.Fatalf("traces = %d, want 7", n)
		}
	})
	t.Run("several memberships: the header chooses, and the other tenant's data stays out", func(t *testing.T) {
		if status, body := call(t, "/v1/traces?from="+from, both, ""); status != http.StatusBadRequest || !strings.Contains(string(body), "tenant_required") {
			t.Fatalf("no header: status=%d body=%s", status, body)
		}
		if n := traceCount(t, both, acme.ID.String()); n != 7 {
			t.Errorf("acme traces = %d, want 7", n)
		}
		if n := traceCount(t, both, beta.ID.String()); n != 0 {
			t.Errorf("beta traces = %d, want 0", n)
		}
	})
	t.Run("a tenant the user does not belong to is 403", func(t *testing.T) {
		status, body := call(t, "/v1/traces?from="+from, both, foreign.ID.String())
		if status != http.StatusForbidden || !strings.Contains(string(body), "no_tenant_access") {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})
	t.Run("opaque token goes through introspection to the same result", func(t *testing.T) {
		if n := traceCount(t, "opaque-both", acme.ID.String()); n != 7 {
			t.Fatalf("traces = %d, want 7", n)
		}
	})
	t.Run("GET /v1/tenants lists both memberships", func(t *testing.T) {
		status, body := call(t, "/v1/tenants", both, "")
		var got []struct{ ID, Name, Role string }
		if status != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got) != 2 {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})
}

func f64ptr(v float64) *float64 { return &v }
