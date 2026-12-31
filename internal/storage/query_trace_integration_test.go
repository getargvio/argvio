package storage

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestGetTrace_Live covers the command-run drill-down: spans oldest first with
// their attributes and usage, the log events recorded under the same trace id,
// and tenant isolation (another tenant's trace id is simply not found).
func TestGetTrace_Live(t *testing.T) {
	dsn := os.Getenv("ARGVIO_TEST_DSN")
	if dsn == "" {
		t.Skip("ARGVIO_TEST_DSN not set; skipping live trace detail test")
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

	tenant, other := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{tenant, other} {
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, slug, name) VALUES ($1,$2,$3)`, id, id.String(), "t"); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
	}
	scope, _ := NewTenantScope(tenant)
	otherScope, _ := NewTenantScope(other)

	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	traceID := strings.ReplaceAll(uuid.NewString(), "-", "")
	rootID, childID := "0102030405060708", "1112131415161718"
	span := func(tenantID uuid.UUID, id string, parent *string, start time.Time, name string) TraceRow {
		return TraceRow{
			Time: start, TenantID: tenantID, TraceID: traceID, SpanID: id, ParentSpanID: parent,
			SpanName: name, StartTime: start, EndTime: start.Add(40 * time.Millisecond), DurationMs: 40,
			StatusCode: 2, StatusMessage: strp("boom"), CommandName: strp("deploy"), ExitCode: i32p(1),
			CLIVersion: strp("1.4.2"), OS: strp("linux"), Arch: strp("amd64"), IsCI: boolp(true),
			PeakRSSBytes: i64p(52_000_000), CPUTimeMs: i64p(31), ConsentTier: "full",
			ResourceAttributes: Attrs{"service.name": "acme"},
			SpanAttributes:     Attrs{"cli.ci_provider": "github_actions"},
		}
	}
	// Written child first to prove ordering comes from start_time, not insertion.
	traces := []TraceRow{
		span(tenant, childID, &rootID, at.Add(10*time.Millisecond), "cli.step.build"),
		span(tenant, rootID, nil, at, "cli.command.deploy"),
		span(other, "aaaaaaaaaaaaaaaa", nil, at, "cli.command.leak"),
	}
	w := NewWriter(pool)
	if _, err := w.InsertTraces(ctx, traces); err != nil {
		t.Fatalf("insert traces: %v", err)
	}
	logs := []LogRow{
		{Time: at.Add(30 * time.Millisecond), TenantID: tenant, TraceID: &traceID, SpanID: &rootID,
			EventName: "cli.error.raised", Body: strp("exit status 1"), ConsentTier: "full",
			ErrorFingerprint: strp("fp1"), LogAttributes: Attrs{"cli.error.type": "internal"}},
		{Time: at, TenantID: tenant, TraceID: &traceID, SpanID: &rootID,
			EventName: "cli.command.invoked", ConsentTier: "full"},
		{Time: at, TenantID: other, TraceID: &traceID, EventName: "cli.command.invoked", ConsentTier: "full"},
	}
	if _, err := w.InsertLogs(ctx, logs); err != nil {
		t.Fatalf("insert logs: %v", err)
	}

	qb := NewQueryBuilder(pool)
	got, err := qb.GetTrace(ctx, scope, traceID)
	if err != nil {
		t.Fatalf("GetTrace: %v", err)
	}
	if len(got.Spans) != 2 || got.Spans[0].SpanID != rootID || got.Spans[1].SpanID != childID {
		t.Fatalf("spans = %+v, want root then child", got.Spans)
	}
	root := got.Spans[0]
	if root.ParentSpanID != nil || got.Spans[1].ParentSpanID == nil || *got.Spans[1].ParentSpanID != rootID {
		t.Errorf("parent links wrong: root=%v child=%v", root.ParentSpanID, got.Spans[1].ParentSpanID)
	}
	if root.PeakRSSBytes == nil || *root.PeakRSSBytes != 52_000_000 || root.CPUTimeMs == nil || *root.CPUTimeMs != 31 {
		t.Errorf("usage = %v / %v, want 52000000 / 31", root.PeakRSSBytes, root.CPUTimeMs)
	}
	if !strings.Contains(string(root.Attributes), "github_actions") || !strings.Contains(string(root.Resource), "acme") {
		t.Errorf("attributes = %s / %s", root.Attributes, root.Resource)
	}
	if len(got.Events) != 2 || got.Events[0].EventName != "cli.command.invoked" || got.Events[1].EventName != "cli.error.raised" {
		t.Fatalf("events = %+v, want invoked then error, tenant's own only", got.Events)
	}
	if e := got.Events[1]; e.Body == nil || *e.Body != "exit status 1" || e.ErrorFingerprint == nil || !strings.Contains(string(e.Attributes), "internal") {
		t.Errorf("error event = %+v", e)
	}

	// The other tenant sees only its own span for the same trace id.
	theirs, err := qb.GetTrace(ctx, otherScope, traceID)
	if err != nil {
		t.Fatalf("GetTrace other: %v", err)
	}
	if len(theirs.Spans) != 1 || theirs.Spans[0].SpanName != "cli.command.leak" || len(theirs.Events) != 1 {
		t.Errorf("other tenant got %+v", theirs)
	}

	// The list shows the run once, not once more per step.
	runs, err := qb.ListTraces(ctx, scope, Filters{Time: TimeRange{From: at.Add(-time.Minute), To: at.Add(time.Minute)}, Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if len(runs) != 1 || runs[0].SpanID != rootID {
		t.Errorf("runs = %+v, want the command span only", runs)
	}

	if _, err := qb.GetTrace(ctx, scope, strings.Repeat("0", 32)); !errors.Is(err, ErrTraceNotFound) {
		t.Errorf("unknown trace: err = %v, want ErrTraceNotFound", err)
	}
}
