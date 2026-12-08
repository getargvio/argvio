package storage

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestServiceRuns_Live(t *testing.T) {
	ctx, pool := openLiveDB(t)
	w := NewWriter(pool)
	qb := NewQueryBuilder(pool)

	tenant, other := uuid.New(), uuid.New()
	scope, err := NewTenantScope(tenant)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	minute := int64(60000)

	type run struct {
		session, install, kind string
		started                time.Time
		lastBeat               time.Time
		stopped                *time.Time
		reason                 string
		version                string
	}
	tp := func(t time.Time) *time.Time { return &t }
	runs := []run{
		// Up for 3 hours and still beating: running.
		{session: "up", install: "i1", kind: "kubernetes", started: ago(3 * time.Hour), lastBeat: ago(30 * time.Second), version: "1.0.0"},
		// Stopped gracefully after 1 hour.
		{session: "graceful", install: "i2", kind: "systemd", started: ago(5 * time.Hour), lastBeat: ago(4 * time.Hour), stopped: tp(ago(4 * time.Hour)), reason: "shutdown", version: "1.0.0"},
		// Install i3 crash-loops: two errors and one lost run.
		{session: "crash1", install: "i3", kind: "container", started: ago(150 * time.Minute), lastBeat: ago(140 * time.Minute), stopped: tp(ago(140 * time.Minute)), reason: "error", version: "1.1.0"},
		{session: "crash2", install: "i3", kind: "container", started: ago(130 * time.Minute), lastBeat: ago(120 * time.Minute), stopped: tp(ago(120 * time.Minute)), reason: "panic", version: "1.1.0"},
		{session: "crash3", install: "i3", kind: "container", started: ago(110 * time.Minute), lastBeat: ago(100 * time.Minute), version: "1.1.0"},
	}
	var events []ServiceRunEvent
	for _, r := range runs {
		base := ServiceRunEvent{TenantID: tenant, SessionID: r.session, InstallID: strp(r.install),
			ServiceName: strp("mycli"), CommandName: strp("serve"), Version: strp(r.version), OS: strp("linux")}
		st := base
		st.Event, st.At, st.DeploymentKind, st.HeartbeatIntervalMs = EventServiceStarted, r.started, strp(r.kind), &minute
		hb := base
		hb.Event, hb.At = EventServiceHeartbeat, r.lastBeat
		hb.UptimeMs = i64(r.lastBeat.Sub(r.started).Milliseconds())
		hb.RSSBytes = i64(1 << 20)
		events = append(events, st, hb)
		if r.stopped != nil {
			sp := base
			sp.Event, sp.At, sp.StopReason = EventServiceStopped, *r.stopped, strp(r.reason)
			sp.UptimeMs = i64(r.stopped.Sub(r.started).Milliseconds())
			events = append(events, sp)
		}
	}
	// Another tenant's run must never show up.
	events = append(events, ServiceRunEvent{TenantID: other, SessionID: "up", Event: EventServiceStarted, At: ago(time.Hour)})

	// Two batches, the second replaying part of the first: nothing changes.
	if err := w.TrackServiceRuns(ctx, events); err != nil {
		t.Fatalf("TrackServiceRuns: %v", err)
	}
	if err := w.TrackServiceRuns(ctx, events[:4]); err != nil {
		t.Fatalf("TrackServiceRuns replay: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM service_runs WHERE tenant_id = $1`, tenant).Scan(&n); err != nil || n != 5 {
		t.Fatalf("runs = %d (%v), want 5", n, err)
	}
	var reason string
	var uptime int64
	var stopped *time.Time
	if err := pool.QueryRow(ctx, `SELECT stop_reason, uptime_ms, stopped_at FROM service_runs WHERE tenant_id = $1 AND session_id = 'graceful'`, tenant).
		Scan(&reason, &uptime, &stopped); err != nil {
		t.Fatal(err)
	}
	if reason != "shutdown" || uptime != time.Hour.Milliseconds() || stopped == nil {
		t.Errorf("graceful run: reason %q uptime %d stopped %v", reason, uptime, stopped)
	}

	f := Filters{Time: TimeRange{From: ago(24 * time.Hour), To: now.Add(time.Minute)}}
	s, err := qb.RuntimeSummary(ctx, scope, f)
	if err != nil {
		t.Fatalf("RuntimeSummary: %v", err)
	}
	if s.Running != 1 || s.Lost != 1 || s.Starts != 5 {
		t.Errorf("running %d lost %d starts %d, want 1 1 5", s.Running, s.Lost, s.Starts)
	}
	if s.CrashLoopingInstalls != 1 {
		t.Errorf("crash-looping installs = %d, want 1 (i3)", s.CrashLoopingInstalls)
	}
	stops := map[string]int64{}
	for _, r := range s.Stops {
		stops[r.Reason] = r.Runs
	}
	if len(stops) != 3 || stops["shutdown"] != 1 || stops["error"] != 1 || stops["panic"] != 1 {
		t.Errorf("stops = %v", s.Stops)
	}
	if s.Uptime.Runs != 4 || s.Uptime.P50 == nil {
		t.Errorf("uptime = %+v, want 4 ended runs", s.Uptime)
	}
	if len(s.Deployments) != 3 || s.Deployments[0].Kind != "container" || s.Deployments[0].Runs != 3 {
		t.Errorf("deployments = %v, want container (3) first", s.Deployments)
	}

	f.CLIVersions = []string{"1.0.0"}
	if s, err = qb.RuntimeSummary(ctx, scope, f); err != nil || s.Starts != 2 || s.Lost != 0 || s.CrashLoopingInstalls != 0 {
		t.Errorf("version filter: %+v (%v), want 2 starts and nothing failed", s, err)
	}
	f.CLIVersions = nil

	series, err := qb.RuntimeSeries(ctx, scope, f, BucketHour)
	if err != nil {
		t.Fatalf("RuntimeSeries: %v", err)
	}
	if len(series) < 24 || len(series) > 26 {
		t.Fatalf("got %d hourly buckets, want one per hour of the range", len(series))
	}
	var starts, graceful, failed, lost, maxRunning int64
	for _, p := range series {
		starts += p.Starts
		graceful += p.GracefulStops
		failed += p.FailedStops
		lost += p.Lost
		maxRunning = max(maxRunning, p.Running)
	}
	if starts != 5 || graceful != 1 || failed != 2 || lost != 1 {
		t.Errorf("series totals: starts %d graceful %d failed %d lost %d", starts, graceful, failed, lost)
	}
	// The bucket holding now, not the last one: the range ends a minute
	// after now, which can be the next hour.
	current := now.Truncate(time.Hour)
	for _, p := range series {
		if p.Bucket.Equal(current) && p.Running != 1 {
			t.Errorf("current bucket running = %d, want 1", p.Running)
		}
	}
	if maxRunning < 2 {
		t.Errorf("max running = %d, want at least 2 (runs overlapped)", maxRunning)
	}

	daily, err := qb.RuntimeSeries(ctx, scope, f, BucketDay)
	if err != nil || len(daily) < 1 || len(daily) > 2 {
		t.Fatalf("daily series = %d buckets (%v)", len(daily), err)
	}

	// The sweep drops runs not seen within the window.
	if _, err := pool.Exec(ctx, `UPDATE service_runs SET last_seen = now() - interval '100 days' WHERE tenant_id = $1 AND session_id = 'graceful'`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := SweepTenantInstalls(ctx, pool, tenant, 90); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM service_runs WHERE tenant_id = $1`, tenant).Scan(&n); err != nil || n != 4 {
		t.Errorf("runs after sweep = %d (%v), want 4", n, err)
	}
}

// A server started days ago and still sending heartbeats counts as active
// on each day it beats, not only the day it started.
func TestActiveInstallsCountHeartbeats_Live(t *testing.T) {
	ctx, pool := openLiveDB(t)
	w := NewWriter(pool)
	tenant := uuid.New()
	scope, err := NewTenantScope(tenant)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	log := func(event string, at time.Time, install string) LogRow {
		return LogRow{TenantID: tenant, Time: at, EventName: event, ConsentTier: "basic",
			LogAttributes: Attrs{"cli.install_id": install, "cli.session_id": install + "-s"}}
	}
	rows := []LogRow{
		log("cli.session.started", day.Add(-48*time.Hour+time.Hour), "server"),
		log(EventServiceHeartbeat, day.Add(-24*time.Hour+time.Hour), "server"),
		log(EventServiceHeartbeat, day.Add(time.Minute), "server"),
		log("cli.session.started", day.Add(time.Minute), "cli"),
	}
	if _, err := w.InsertLogs(ctx, rows); err != nil {
		t.Fatalf("InsertLogs: %v", err)
	}

	points, err := NewQueryBuilder(pool).ActiveInstalls(ctx, scope, Filters{Time: TimeRange{From: day.Add(-48 * time.Hour), To: day.Add(24 * time.Hour)}}, BucketDay)
	if err != nil {
		t.Fatalf("ActiveInstalls: %v", err)
	}
	got := map[string]int64{}
	for _, p := range points {
		got[p.Bucket.UTC().Format("01-02")] = p.ActiveInstalls
	}
	for d, want := range map[time.Time]int64{day.Add(-48 * time.Hour): 1, day.Add(-24 * time.Hour): 1, day: 2} {
		if got[d.Format("01-02")] != want {
			t.Errorf("active installs on %s = %d, want %d (all: %v)", d.Format("01-02"), got[d.Format("01-02")], want, got)
		}
	}

	cohort, err := NewQueryBuilder(pool).SessionCohort(ctx, scope, Filters{Time: TimeRange{From: day.Add(-48 * time.Hour), To: day.Add(24 * time.Hour)}}, BucketDay)
	if err != nil {
		t.Fatalf("SessionCohort: %v", err)
	}
	var sessions int64
	for _, p := range cohort {
		sessions += p.SessionCount
	}
	if sessions != 2 {
		t.Errorf("sessions = %d, want 2: heartbeats are not sessions", sessions)
	}
}
