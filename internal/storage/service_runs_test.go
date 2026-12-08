package storage

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func i64(n int64) *int64 { return &n }

func TestServiceRunEventFromLog(t *testing.T) {
	tenant := uuid.New()
	at := time.Now()
	row := LogRow{
		TenantID: tenant, Time: at, EventName: EventServiceHeartbeat,
		CLIVersion: strp("1.0.0"), CommandName: strp("serve"),
		ResourceAttributes: Attrs{"service.name": "mycli"},
		LogAttributes: Attrs{
			"cli.session_id": "s1", "cli.install_id": "i1",
			"cli.service.uptime_ms": int64(60000), "cli.process.rss_bytes": float64(1 << 20),
		},
	}
	e, ok := ServiceRunEventFromLog(row)
	if !ok {
		t.Fatal("heartbeat with a session id not extracted")
	}
	if e.SessionID != "s1" || *e.InstallID != "i1" || *e.ServiceName != "mycli" || *e.CommandName != "serve" ||
		*e.UptimeMs != 60000 || *e.RSSBytes != 1<<20 || e.PeakRSSBytes != nil {
		t.Errorf("event = %+v", e)
	}

	row.LogAttributes = Attrs{"cli.install_id": "i1"}
	if _, ok := ServiceRunEventFromLog(row); ok {
		t.Error("a record without a session id (anonymous tier) must not be tracked")
	}
	row.EventName = "cli.session.started"
	row.LogAttributes = Attrs{"cli.session_id": "s1"}
	if _, ok := ServiceRunEventFromLog(row); ok {
		t.Error("other events must not be tracked")
	}
}

func TestFoldServiceRun(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	ev := func(event string, m int) ServiceRunEvent {
		return ServiceRunEvent{SessionID: "s", Event: event, At: at(m)}
	}

	started := ev(EventServiceStarted, 0)
	started.Version, started.DeploymentKind, started.HeartbeatIntervalMs = strp("1.0.0"), strp("kubernetes"), i64(60000)
	hb1 := ev(EventServiceHeartbeat, 1)
	hb1.UptimeMs, hb1.RSSBytes, hb1.PeakRSSBytes, hb1.CPUTimeMs = i64(60000), i64(300), i64(400), i64(10)
	hb2 := ev(EventServiceHeartbeat, 2)
	hb2.UptimeMs, hb2.RSSBytes, hb2.CPUTimeMs = i64(120000), i64(200), i64(20)
	stopped := ev(EventServiceStopped, 3)
	stopped.UptimeMs, stopped.StopReason, stopped.ExitCode = i64(180000), strp("shutdown"), i32p(0)

	// Out of order on purpose.
	r := foldServiceRun([]ServiceRunEvent{stopped, hb2, started, hb1})
	if !r.FirstSeen.Equal(at(0)) || !r.LastSeen.Equal(at(3)) || r.StartedAt == nil || !r.StartedAt.Equal(at(0)) {
		t.Errorf("times: first %v last %v started %v", r.FirstSeen, r.LastSeen, r.StartedAt)
	}
	if r.StoppedAt == nil || !r.StoppedAt.Equal(at(3)) || *r.StopReason != "shutdown" || *r.ExitCode != 0 {
		t.Errorf("stop: %v %v %v", r.StoppedAt, r.StopReason, r.ExitCode)
	}
	if *r.UptimeMs != 180000 || *r.CPUTimeMs != 20 {
		t.Errorf("uptime %d cpu %d, want the largest reported", *r.UptimeMs, *r.CPUTimeMs)
	}
	if *r.RSSBytes != 200 {
		t.Errorf("rss = %d, want the latest heartbeat's 200", *r.RSSBytes)
	}
	if *r.PeakRSSBytes != 400 {
		t.Errorf("peak rss = %d, want the largest of peak and current, 400", *r.PeakRSSBytes)
	}
	if *r.Version != "1.0.0" || *r.DeploymentKind != "kubernetes" || *r.HeartbeatIntervalMs != 60000 {
		t.Errorf("descriptive fields: %v %v %v", *r.Version, *r.DeploymentKind, *r.HeartbeatIntervalMs)
	}

	// A run whose start never arrived still folds.
	r = foldServiceRun([]ServiceRunEvent{hb1})
	if r.StartedAt != nil || r.StoppedAt != nil || !r.FirstSeen.Equal(at(1)) {
		t.Errorf("heartbeat-only run: %+v", r)
	}
}

func TestFoldServiceRunSettings(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cfg := func(m int, settings map[string]string) ServiceRunEvent {
		return ServiceRunEvent{SessionID: "s", Event: EventServiceConfig, At: base.Add(time.Duration(m) * time.Minute), Settings: settings}
	}
	r := foldServiceRun([]ServiceRunEvent{cfg(5, map[string]string{"storage": "sqlite"}), cfg(1, map[string]string{"storage": "postgres"})})
	if r.Settings["storage"] != "sqlite" || r.SettingsAt == nil || !r.SettingsAt.Equal(base.Add(5*time.Minute)) {
		t.Errorf("settings = %v at %v, want the latest snapshot", r.Settings, r.SettingsAt)
	}

	e, ok := ServiceRunEventFromLog(LogRow{EventName: EventServiceConfig, LogAttributes: Attrs{
		"cli.session_id": "s", "cli.setting.tls": "on", "cli.setting.n": int64(3), "cli.install_id": "i"}})
	if !ok || len(e.Settings) != 1 || e.Settings["tls"] != "on" {
		t.Errorf("settings from log = %v (%v)", e.Settings, ok)
	}
}
