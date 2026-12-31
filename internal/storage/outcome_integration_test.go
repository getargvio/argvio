package storage

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSucceeded(t *testing.T) {
	for _, c := range []struct {
		outcome *string
		exit    *int32
		want    bool
	}{
		{nil, i32p(0), true},
		{nil, i32p(1), false},
		{nil, nil, false},
		{strp(OutcomeSuccess), i32p(1), true},
		{strp(OutcomeSuccess), nil, true},
		{strp(OutcomeFailure), i32p(0), false},
	} {
		if got := succeeded(c.outcome, c.exit); got != c.want {
			t.Errorf("succeeded(%v, %v) = %v, want %v", c.outcome, c.exit, got, c.want)
		}
	}
}

// A declared outcome wins over the exit code wherever failures are counted,
// before and after the rollups are materialized; the exit code itself is
// reported as sent.
func TestDeclaredOutcome_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live outcome test")
	}
	ctx := context.Background()
	if err := MigrateUp(dsn); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	tenant := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1,$2,$3)`, tenant, tenant.String(), "t"); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	scope, _ := NewTenantScope(tenant)
	at := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -2).Add(10 * time.Hour)

	// Of 6 runs, 3 failed: the undeclared exit 1, the declared failure that
	// exited 1 and the one that exited 0.
	runs := []struct {
		outcome *string
		exit    int32
	}{
		{nil, 0}, {nil, 1},
		{strp(OutcomeSuccess), 1}, {strp(OutcomeSuccess), 0},
		{strp(OutcomeFailure), 1}, {strp(OutcomeFailure), 0},
	}
	var traces []TraceRow
	var logs []LogRow
	for i, r := range runs {
		start := at.Add(time.Duration(i) * 20 * time.Minute / 6)
		traces = append(traces, TraceRow{
			Time: start, TenantID: tenant, TraceID: uuid.NewString(), SpanID: uuid.NewString(), SpanName: "cli.command.scan",
			StartTime: start, EndTime: start.Add(time.Second), DurationMs: 1000, ConsentTier: "basic",
			CommandName: strp("scan"), ExitCode: i32p(r.exit), Outcome: r.outcome,
		})
		logs = append(logs, LogRow{
			Time: start, TenantID: tenant, EventName: "cli.command.completed", ConsentTier: "basic",
			CommandName: strp("scan"), ExitCode: i32p(r.exit), Outcome: r.outcome,
			// One install per run, so that every failure stands alone.
			LogAttributes: Attrs{"cli.install_id": uuid.NewString()},
		})
	}
	w := NewWriter(pool)
	if _, err := w.InsertTraces(ctx, traces); err != nil {
		t.Fatalf("insert traces: %v", err)
	}
	if _, err := w.InsertLogs(ctx, logs); err != nil {
		t.Fatalf("insert logs: %v", err)
	}

	qb := NewQueryBuilder(pool)
	f := Filters{Time: TimeRange{From: at.AddDate(0, 0, -1), To: at.AddDate(0, 0, 1)}, Limit: 100}
	for _, cagg := range []string{"cagg_command_stats_hourly", "cagg_command_stats_daily", "cagg_exit_codes_hourly",
		"cagg_command_outcomes_hourly", "cagg_command_outcomes_daily"} {
		if _, err := pool.Exec(ctx, "CALL refresh_continuous_aggregate('"+cagg+"', NULL, NULL)"); err != nil {
			t.Fatalf("refresh %s: %v", cagg, err)
		}
	}
	for _, bucket := range []Bucket{BucketHour, BucketDay} {
		points, err := qb.ErrorRateSeries(ctx, scope, f, bucket)
		if err != nil {
			t.Fatalf("ErrorRateSeries: %v", err)
		}
		if len(points) != 1 || points[0].InvocationCount != 6 || points[0].ErrorCount != 3 || points[0].ErrorRate != 0.5 {
			t.Errorf("bucket %s: %+v, want 3 errors of 6 runs", bucket, points)
		}
		latency, err := qb.LatencyPercentiles(ctx, scope, f, bucket)
		if err != nil || len(latency) != 1 || latency[0].P50 == nil {
			t.Errorf("bucket %s: latency = %+v, %v", bucket, latency, err)
		}
	}
	codes, err := qb.ExitCodeDistribution(ctx, scope, f, BucketDay)
	if err != nil || len(codes) != 2 || codes[0].InvocationCount != 3 || codes[1].InvocationCount != 3 {
		t.Errorf("exit codes = %+v, %v, want them as sent", codes, err)
	}
	retries, err := qb.Retries(ctx, scope, f, RetryWindow)
	if err != nil || len(retries) != 1 || retries[0].FailedCount != 3 {
		t.Errorf("retries = %+v, %v, want 3 failures", retries, err)
	}

	list, err := qb.ListTraces(ctx, scope, f)
	if err != nil || len(list) != 6 {
		t.Fatalf("ListTraces = %+v, %v", list, err)
	}
	if list[5].Outcome != nil || list[3].Outcome == nil || *list[3].Outcome != OutcomeSuccess || *list[3].ExitCode != 1 {
		t.Errorf("listed outcomes are wrong: %+v", list)
	}
	detail, err := qb.GetTrace(ctx, scope, list[3].TraceID)
	if err != nil || detail.Spans[0].Outcome == nil || *detail.Spans[0].Outcome != OutcomeSuccess {
		t.Errorf("GetTrace = %+v, %v", detail, err)
	}

	if _, err := BackfillInstalls(ctx, pool, at.Add(-time.Hour)); err != nil {
		t.Fatalf("BackfillInstalls: %v", err)
	}
	var installs, succeeded int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(first_success_at) FROM installs WHERE tenant_id = $1`, tenant).Scan(&installs, &succeeded); err != nil {
		t.Fatal(err)
	}
	if installs != 6 || succeeded != 3 {
		t.Errorf("installs with a success = %d of %d, want 3 of 6", succeeded, installs)
	}
}
