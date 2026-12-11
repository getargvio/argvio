package storage

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRuntimeSettingsAndMemory_Live(t *testing.T) {
	ctx, pool := openLiveDB(t)
	w := NewWriter(pool)
	qb := NewQueryBuilder(pool)
	tenant := uuid.New()
	scope, err := NewTenantScope(tenant)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	run := func(session, install string, settings ...map[string]string) []ServiceRunEvent {
		evs := []ServiceRunEvent{{TenantID: tenant, SessionID: session, InstallID: strp(install), Event: EventServiceStarted, At: now.Add(-2 * time.Hour)}}
		for i, s := range settings {
			evs = append(evs, ServiceRunEvent{TenantID: tenant, SessionID: session, Event: EventServiceConfig,
				At: now.Add(-2*time.Hour + time.Duration(i+1)*time.Minute), Settings: s})
		}
		return evs
	}
	var events []ServiceRunEvent
	events = append(events, run("a", "i1", map[string]string{"storage": "sqlite"}, map[string]string{"storage": "postgres", "tls": "on"})...)
	events = append(events, run("b", "i2", map[string]string{"storage": "postgres", "tls": "off"})...)
	events = append(events, run("c", "i2", map[string]string{"storage": "sqlite"})...)
	events = append(events, run("d", "i3")...) // never reported its settings
	if err := w.TrackServiceRuns(ctx, events); err != nil {
		t.Fatalf("TrackServiceRuns: %v", err)
	}

	f := Filters{Time: TimeRange{From: now.Add(-24 * time.Hour), To: now.Add(time.Minute)}}
	got, err := qb.RuntimeSettingsAdoption(ctx, scope, f)
	if err != nil {
		t.Fatalf("RuntimeSettingsAdoption: %v", err)
	}
	if got.Runs != 3 || len(got.Settings) != 2 {
		t.Fatalf("settings = %+v, want 3 runs and 2 keys", got)
	}
	storage := got.Settings[0]
	if storage.Key != "storage" || storage.Runs != 3 || len(storage.Values) != 2 ||
		storage.Values[0] != (RuntimeSettingValue{Value: "postgres", Runs: 2, Installs: 2}) ||
		storage.Values[1] != (RuntimeSettingValue{Value: "sqlite", Runs: 1, Installs: 1}) {
		t.Errorf("storage = %+v, want postgres (2 runs, 2 installs) then sqlite: run a's latest snapshot wins", storage)
	}
	if tls := got.Settings[1]; tls.Key != "tls" || tls.Runs != 2 || len(tls.Values) != 2 {
		t.Errorf("tls = %+v", tls)
	}

	// Memory: 1.0.0 grows with uptime, 1.1.0 stays flat.
	hb := func(version, session string, uptime time.Duration, rss int64) LogRow {
		return LogRow{TenantID: tenant, Time: now.Add(-time.Hour), EventName: EventServiceHeartbeat, CLIVersion: strp(version), ConsentTier: "basic",
			ResourceAttributes: Attrs{"service.name": "srv"},
			LogAttributes:      Attrs{"cli.session_id": session, "cli.service.uptime_ms": uptime.Milliseconds(), "cli.process.rss_bytes": rss}}
	}
	rows := []LogRow{
		hb("1.0.0", "a", 30*time.Minute, 100), hb("1.0.0", "a", 2*time.Hour, 200), hb("1.0.0", "b", 2*time.Hour, 300),
		hb("1.0.0", "a", 50*time.Hour, 900),
		hb("1.1.0", "c", 30*time.Minute, 100), hb("1.1.0", "c", 50*time.Hour, 110),
		hb("1.1.0", "d", time.Hour, 0)} // implausible values never reach storage; this one has no RSS
	delete(rows[len(rows)-1].LogAttributes, "cli.process.rss_bytes")
	if _, err := w.InsertLogs(ctx, rows); err != nil {
		t.Fatalf("InsertLogs: %v", err)
	}
	mem, err := qb.RuntimeMemory(ctx, scope, f)
	if err != nil {
		t.Fatalf("RuntimeMemory: %v", err)
	}
	type key struct{ v, band string }
	byKey := map[key]RuntimeMemoryPoint{}
	var order []key
	for _, p := range mem {
		k := key{*p.CLIVersion, p.Band}
		byKey[k] = p
		order = append(order, k)
	}
	want := []key{{"1.0.0", "<1h"}, {"1.0.0", "1-6h"}, {"1.0.0", "1-3d"}, {"1.1.0", "<1h"}, {"1.1.0", "1-3d"}}
	if len(order) != len(want) {
		t.Fatalf("memory points = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("point %d = %v, want %v", i, order[i], want[i])
		}
	}
	if p := byKey[key{"1.0.0", "1-6h"}]; p.Samples != 2 || p.Runs != 2 || *p.P50 != 250 {
		t.Errorf("1.0.0 1-6h = %+v, want 2 samples from 2 runs, p50 250", p)
	}
	f.Services = []string{"other-srv"}
	if mem, err = qb.RuntimeMemory(ctx, scope, f); err != nil || len(mem) != 0 {
		t.Errorf("service filter: %v (%v), want nothing", mem, err)
	}
}
