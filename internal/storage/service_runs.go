package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Lifecycle events of a long-running command, folded into service_runs.
const (
	EventServiceStarted   = "cli.service.started"
	EventServiceHeartbeat = "cli.service.heartbeat"
	EventServiceStopped   = "cli.service.stopped"
	EventServiceConfig    = "cli.service.config"

	// SettingPrefix starts every setting attribute (cli.setting.<key>).
	SettingPrefix = "cli.setting."

	attrSessionID         = "cli.session_id"
	attrServiceName       = "service.name"
	attrDeploymentKind    = "cli.deployment.kind"
	attrHeartbeatInterval = "cli.service.heartbeat_interval_ms"
	attrUptime            = "cli.service.uptime_ms"
	attrStopReason        = "cli.service.stop_reason"
	attrRSS               = "cli.process.rss_bytes"
	attrPeakRSS           = "cli.process.peak_rss_bytes"
	attrCPUTime           = "cli.process.cpu_time_ms"
)

// IsServiceEvent reports whether name is one of the lifecycle events.
func IsServiceEvent(name string) bool {
	return name == EventServiceStarted || name == EventServiceHeartbeat || name == EventServiceStopped ||
		name == EventServiceConfig
}

// ServiceRunEvent is the part of one lifecycle log record service run
// tracking cares about. Pointers are nil when the record didn't carry the
// value (or ingest dropped it as implausible).
type ServiceRunEvent struct {
	TenantID  uuid.UUID
	SessionID string
	Event     string
	At        time.Time

	InstallID      *string
	ServiceName    *string
	CommandName    *string
	Version        *string
	OS             *string
	Arch           *string
	IsCI           *bool
	DeploymentKind *string
	StopReason     *string
	ExitCode       *int32

	HeartbeatIntervalMs *int64
	UptimeMs            *int64
	RSSBytes            *int64
	PeakRSSBytes        *int64
	CPUTimeMs           *int64

	// Settings is the snapshot a cli.service.config event carried, keyed
	// without the cli.setting. prefix; nil on other events.
	Settings map[string]string
}

// ServiceRunEventFromLog extracts a ServiceRunEvent from a log row,
// reporting false for other events and for records without a session id
// (anonymous tier), which can't be tied to a run.
func ServiceRunEventFromLog(r LogRow) (ServiceRunEvent, bool) {
	if !IsServiceEvent(r.EventName) {
		return ServiceRunEvent{}, false
	}
	sid, _ := r.LogAttributes[attrSessionID].(string)
	if sid == "" {
		return ServiceRunEvent{}, false
	}
	return ServiceRunEvent{
		TenantID: r.TenantID, SessionID: sid, Event: r.EventName, At: r.Time,
		InstallID:           attrString(r.LogAttributes, attrInstallID),
		ServiceName:         attrString(r.ResourceAttributes, attrServiceName),
		CommandName:         r.CommandName,
		Version:             r.CLIVersion,
		OS:                  r.OS,
		Arch:                r.Arch,
		IsCI:                r.IsCI,
		DeploymentKind:      attrString(r.LogAttributes, attrDeploymentKind),
		StopReason:          attrString(r.LogAttributes, attrStopReason),
		ExitCode:            r.ExitCode,
		HeartbeatIntervalMs: attrInt(r.LogAttributes, attrHeartbeatInterval),
		UptimeMs:            attrInt(r.LogAttributes, attrUptime),
		RSSBytes:            attrInt(r.LogAttributes, attrRSS),
		PeakRSSBytes:        attrInt(r.LogAttributes, attrPeakRSS),
		CPUTimeMs:           attrInt(r.LogAttributes, attrCPUTime),
		Settings:            settingsOf(r),
	}, true
}

// settingsOf reads a cli.service.config record's settings. An event with
// none (every value dropped) is still a snapshot: an empty one.
func settingsOf(r LogRow) map[string]string {
	if r.EventName != EventServiceConfig {
		return nil
	}
	out := map[string]string{}
	for k, v := range r.LogAttributes {
		if key, ok := strings.CutPrefix(k, SettingPrefix); ok {
			if s, isStr := v.(string); isStr {
				out[key] = s
			}
		}
	}
	return out
}

func attrString(a Attrs, k string) *string {
	if s, ok := a[k].(string); ok && s != "" {
		return &s
	}
	return nil
}

// attrInt reads an integer attribute as ingest stores it (int64), or as it
// comes back from JSONB (float64).
func attrInt(a Attrs, k string) *int64 {
	switch v := a[k].(type) {
	case int64:
		return &v
	case float64:
		n := int64(v)
		return &n
	}
	return nil
}

// serviceRun mirrors one row of service_runs, as folded from a batch.
type serviceRun struct {
	InstallID, ServiceName, CommandName *string
	Version, OS, Arch                   *string
	IsCI                                *bool
	DeploymentKind                      *string
	HeartbeatIntervalMs                 *int64

	StartedAt           *time.Time
	FirstSeen, LastSeen time.Time
	StoppedAt           *time.Time
	StopReason          *string
	ExitCode            *int32

	UptimeMs, RSSBytes, PeakRSSBytes, CPUTimeMs *int64

	Settings   map[string]string
	SettingsAt *time.Time
}

func maxInt(cur, v *int64) *int64 {
	if v == nil || (cur != nil && *cur >= *v) {
		return cur
	}
	return v
}

func orStr(cur, v *string) *string {
	if v != nil {
		return v
	}
	return cur
}

// foldServiceRun merges one run's events (any order) into a row. It is
// pure, so the rules can be tested without a database; the upsert applies
// the same rules against what is already stored.
func foldServiceRun(events []ServiceRunEvent) serviceRun {
	sorted := append([]ServiceRunEvent(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At.Before(sorted[j].At) })

	run := serviceRun{FirstSeen: sorted[0].At, LastSeen: sorted[0].At}
	for _, e := range sorted {
		// Oldest first: later events overwrite the descriptive fields.
		run.InstallID = orStr(run.InstallID, e.InstallID)
		run.ServiceName = orStr(run.ServiceName, e.ServiceName)
		run.CommandName = orStr(run.CommandName, e.CommandName)
		run.Version = orStr(run.Version, e.Version)
		run.OS = orStr(run.OS, e.OS)
		run.Arch = orStr(run.Arch, e.Arch)
		if e.IsCI != nil {
			run.IsCI = e.IsCI
		}
		run.DeploymentKind = orStr(run.DeploymentKind, e.DeploymentKind)
		if e.HeartbeatIntervalMs != nil {
			run.HeartbeatIntervalMs = e.HeartbeatIntervalMs
		}
		run.LastSeen = e.At

		switch e.Event {
		case EventServiceStarted:
			if run.StartedAt == nil {
				at := e.At
				run.StartedAt = &at
			}
		case EventServiceHeartbeat:
			if e.RSSBytes != nil {
				run.RSSBytes = e.RSSBytes
			}
		case EventServiceStopped:
			at := e.At
			run.StoppedAt = &at
			run.StopReason = e.StopReason
			run.ExitCode = e.ExitCode
		case EventServiceConfig:
			at := e.At
			run.Settings, run.SettingsAt = e.Settings, &at
		}
		run.UptimeMs = maxInt(run.UptimeMs, e.UptimeMs)
		run.PeakRSSBytes = maxInt(run.PeakRSSBytes, maxInt(e.PeakRSSBytes, e.RSSBytes))
		run.CPUTimeMs = maxInt(run.CPUTimeMs, e.CPUTimeMs)
	}
	return run
}

// The merge mirrors foldServiceRun against the stored row, so batches may
// arrive in any order and replays change nothing: times only move in their
// natural direction (LEAST/GREATEST ignore NULLs), maxima only grow, and
// the latest-value fields only change for a batch at least as new as what
// is stored. A run stops once; a later stop event (a replay) keeps the
// latest one.
const upsertServiceRun = `
INSERT INTO service_runs (tenant_id, session_id, install_id, service_name, command_name, cli_version,
                          os, arch, is_ci, deployment_kind, heartbeat_interval_ms, started_at,
                          first_seen, last_seen, stopped_at, stop_reason, exit_code, uptime_ms,
                          rss_bytes, peak_rss_bytes, cpu_time_ms, settings, settings_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23)
ON CONFLICT (tenant_id, session_id) DO UPDATE SET
    install_id            = COALESCE(EXCLUDED.install_id, service_runs.install_id),
    service_name          = COALESCE(EXCLUDED.service_name, service_runs.service_name),
    command_name          = COALESCE(EXCLUDED.command_name, service_runs.command_name),
    deployment_kind       = COALESCE(EXCLUDED.deployment_kind, service_runs.deployment_kind),
    cli_version           = CASE WHEN EXCLUDED.last_seen >= service_runs.last_seen
                                 THEN COALESCE(EXCLUDED.cli_version, service_runs.cli_version)
                                 ELSE COALESCE(service_runs.cli_version, EXCLUDED.cli_version) END,
    os                    = COALESCE(EXCLUDED.os, service_runs.os),
    arch                  = COALESCE(EXCLUDED.arch, service_runs.arch),
    is_ci                 = COALESCE(EXCLUDED.is_ci, service_runs.is_ci),
    heartbeat_interval_ms = CASE WHEN EXCLUDED.last_seen >= service_runs.last_seen
                                 THEN COALESCE(EXCLUDED.heartbeat_interval_ms, service_runs.heartbeat_interval_ms)
                                 ELSE COALESCE(service_runs.heartbeat_interval_ms, EXCLUDED.heartbeat_interval_ms) END,
    rss_bytes             = CASE WHEN EXCLUDED.last_seen >= service_runs.last_seen
                                 THEN COALESCE(EXCLUDED.rss_bytes, service_runs.rss_bytes)
                                 ELSE COALESCE(service_runs.rss_bytes, EXCLUDED.rss_bytes) END,
    stop_reason           = CASE WHEN EXCLUDED.stopped_at IS NOT NULL
                                  AND (service_runs.stopped_at IS NULL OR EXCLUDED.stopped_at >= service_runs.stopped_at)
                                 THEN EXCLUDED.stop_reason ELSE service_runs.stop_reason END,
    exit_code             = CASE WHEN EXCLUDED.stopped_at IS NOT NULL
                                  AND (service_runs.stopped_at IS NULL OR EXCLUDED.stopped_at >= service_runs.stopped_at)
                                 THEN EXCLUDED.exit_code ELSE service_runs.exit_code END,
    stopped_at            = GREATEST(service_runs.stopped_at, EXCLUDED.stopped_at),
    started_at            = LEAST(service_runs.started_at, EXCLUDED.started_at),
    first_seen            = LEAST(service_runs.first_seen, EXCLUDED.first_seen),
    last_seen             = GREATEST(service_runs.last_seen, EXCLUDED.last_seen),
    uptime_ms             = GREATEST(service_runs.uptime_ms, EXCLUDED.uptime_ms),
    peak_rss_bytes        = GREATEST(service_runs.peak_rss_bytes, EXCLUDED.peak_rss_bytes),
    cpu_time_ms           = GREATEST(service_runs.cpu_time_ms, EXCLUDED.cpu_time_ms),
    settings              = CASE WHEN EXCLUDED.settings_at IS NOT NULL
                                  AND (service_runs.settings_at IS NULL OR EXCLUDED.settings_at >= service_runs.settings_at)
                                 THEN EXCLUDED.settings ELSE service_runs.settings END,
    settings_at           = GREATEST(service_runs.settings_at, EXCLUDED.settings_at)`

type serviceRunKey struct {
	tenant  uuid.UUID
	session string
}

// TrackServiceRuns folds lifecycle events into service_runs in one
// transaction. Runs are written in a stable order so concurrent batches
// can't deadlock.
func (w *Writer) TrackServiceRuns(ctx context.Context, events []ServiceRunEvent) error {
	if len(events) == 0 {
		return nil
	}
	byRun := map[serviceRunKey][]ServiceRunEvent{}
	for _, e := range events {
		k := serviceRunKey{e.TenantID, e.SessionID}
		byRun[k] = append(byRun[k], e)
	}
	keys := make([]serviceRunKey, 0, len(byRun))
	for k := range byRun {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c := compareUUID(keys[i].tenant, keys[j].tenant); c != 0 {
			return c < 0
		}
		return keys[i].session < keys[j].session
	})

	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: track service runs: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, k := range keys {
		r := foldServiceRun(byRun[k])
		if _, err := tx.Exec(ctx, upsertServiceRun, k.tenant, k.session, r.InstallID, r.ServiceName,
			r.CommandName, r.Version, r.OS, r.Arch, r.IsCI, r.DeploymentKind, r.HeartbeatIntervalMs,
			r.StartedAt, r.FirstSeen, r.LastSeen, r.StoppedAt, r.StopReason, r.ExitCode, r.UptimeMs,
			r.RSSBytes, r.PeakRSSBytes, r.CPUTimeMs, settingsJSON(r.Settings), r.SettingsAt); err != nil {
			return fmt.Errorf("storage: track service runs: upsert: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: track service runs: commit: %w", err)
	}
	return nil
}

// BackfillServiceRuns rebuilds service_runs from raw logs at or after since,
// through the same code as live ingest. Rerunning is safe. It returns how
// many events it replayed.
func BackfillServiceRuns(ctx context.Context, pool *pgxpool.Pool, since time.Time) (int64, error) {
	rows, err := pool.Query(ctx, `
SELECT tenant_id, time, event_name, cli_version, os, arch, command_name, exit_code, is_ci,
       resource_attributes, log_attributes
FROM logs
WHERE time >= $1
  AND event_name IN ('cli.service.started', 'cli.service.heartbeat', 'cli.service.stopped', 'cli.service.config')
  AND log_attributes ? 'cli.session_id'
ORDER BY time ASC`, since)
	if err != nil {
		return 0, fmt.Errorf("storage: backfill service runs: %w", err)
	}
	defer rows.Close()

	w := NewWriter(pool)
	var total int64
	chunk := make([]ServiceRunEvent, 0, backfillChunk)
	flush := func() error {
		if err := w.TrackServiceRuns(ctx, chunk); err != nil {
			return err
		}
		total += int64(len(chunk))
		chunk = chunk[:0]
		return nil
	}
	for rows.Next() {
		var r LogRow
		if err := rows.Scan(&r.TenantID, &r.Time, &r.EventName, &r.CLIVersion, &r.OS, &r.Arch,
			&r.CommandName, &r.ExitCode, &r.IsCI, &r.ResourceAttributes, &r.LogAttributes); err != nil {
			return total, fmt.Errorf("storage: backfill service runs: scan: %w", err)
		}
		e, ok := ServiceRunEventFromLog(r)
		if !ok {
			continue
		}
		chunk = append(chunk, e)
		if len(chunk) == backfillChunk {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return total, fmt.Errorf("storage: backfill service runs: %w", err)
	}
	if err := flush(); err != nil {
		return total, err
	}
	return total, nil
}

// settingsJSON encodes a snapshot for the settings column, nil when the
// batch carried none.
func settingsJSON(m map[string]string) []byte {
	if m == nil {
		return nil
	}
	b, _ := json.Marshal(m)
	return b
}
