package storage

import (
	"context"
	"fmt"
	"sort"
)

// --- how long-running processes are configured and how their memory grows

// RuntimeSettingValue is how many runs, and installs behind them, used one
// value of a setting.
type RuntimeSettingValue struct {
	Value    string `json:"value"`
	Runs     int64  `json:"runs"`
	Installs int64  `json:"installs"`
}

// RuntimeSetting is one setting's values, most used first. Runs counts the
// runs that reported the setting at all, the denominator of each value's
// share.
type RuntimeSetting struct {
	Key    string                `json:"key"`
	Runs   int64                 `json:"runs"`
	Values []RuntimeSettingValue `json:"values"`
}

// RuntimeSettings is the response of RuntimeSettingsAdoption. Runs counts the
// runs overlapping the range that reported a settings snapshot.
type RuntimeSettings struct {
	Runs     int64            `json:"runs"`
	Settings []RuntimeSetting `json:"settings"`
}

// RuntimeSettingsAdoption reads the latest settings snapshot of every run
// overlapping f.Time and counts, per setting and value, the runs and
// distinct installs using it. Settings are ordered by key, values by runs.
func (q *QueryBuilder) RuntimeSettingsAdoption(ctx context.Context, scope TenantScope, f Filters) (RuntimeSettings, error) {
	pb := runtimePredicates(scope, f)
	out := RuntimeSettings{Settings: []RuntimeSetting{}}
	cte := "WITH " + runsCTE(pb.where())

	if err := q.pool.QueryRow(ctx, cte+`
SELECT count(*) FROM runs WHERE settings IS NOT NULL`, pb.args...).Scan(&out.Runs); err != nil {
		return out, fmt.Errorf("storage: runtime settings: %w", err)
	}
	rows, err := q.pool.Query(ctx, cte+`,
kv AS (
    SELECT r.session_id, r.install_id, s.key, s.value
    FROM runs r, jsonb_each_text(r.settings) s
    WHERE r.settings IS NOT NULL
)
SELECT key, value, count(*) AS runs, count(DISTINCT install_id) AS installs,
       sum(count(*)) OVER (PARTITION BY key)::bigint AS key_runs
FROM kv
GROUP BY key, value
ORDER BY key ASC, runs DESC, value ASC`, pb.args...)
	if err != nil {
		return out, fmt.Errorf("storage: runtime settings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var keyRuns int64
		var v RuntimeSettingValue
		if err := rows.Scan(&key, &v.Value, &v.Runs, &v.Installs, &keyRuns); err != nil {
			return out, fmt.Errorf("storage: scan runtime settings: %w", err)
		}
		if n := len(out.Settings); n == 0 || out.Settings[n-1].Key != key {
			out.Settings = append(out.Settings, RuntimeSetting{Key: key, Runs: keyRuns, Values: []RuntimeSettingValue{}})
		}
		last := &out.Settings[len(out.Settings)-1]
		last.Values = append(last.Values, v)
	}
	return out, rows.Err()
}

// UptimeBands are the uptime ranges memory is compared across, in order.
var UptimeBands = []string{"<1h", "1-6h", "6-24h", "1-3d", "3-7d", ">7d"}

// uptimeBandExpr maps cli.service.uptime_ms to its UptimeBands entry.
const uptimeBandExpr = `CASE
    WHEN up < 3600000 THEN '<1h'
    WHEN up < 21600000 THEN '1-6h'
    WHEN up < 86400000 THEN '6-24h'
    WHEN up < 259200000 THEN '1-3d'
    WHEN up < 604800000 THEN '3-7d'
    ELSE '>7d' END`

// RuntimeMemoryPoint is the resident memory of one version's runs while
// they had been up for a given band of time.
type RuntimeMemoryPoint struct {
	CLIVersion *string  `json:"cli_version"`
	Band       string   `json:"uptime_band"`
	Samples    int64    `json:"samples"`
	Runs       int64    `json:"runs"`
	P50        *float64 `json:"p50_bytes"`
	P95        *float64 `json:"p95_bytes"`
}

// RuntimeMemory compares the RSS reported on heartbeats in f.Time per
// version and uptime band: a version whose memory keeps climbing from band
// to band is likely leaking. It reads raw heartbeat logs, bounded by the
// time range and the logs retention, with tenant and time predicates first.
func (q *QueryBuilder) RuntimeMemory(ctx context.Context, scope TenantScope, f Filters) ([]RuntimeMemoryPoint, error) {
	pb := newScopedPredicates(scope, "tenant_id")
	pb.add("time >= $%d", f.Time.From)
	pb.add("time < $%d", f.Time.To)
	pb.add("event_name = $%d", EventServiceHeartbeat)
	pb.addIfAnyStr("cli_version", f.CLIVersions)
	pb.addIfAnyStr("os", f.OSes)
	pb.addIfAnyStr("arch", f.Arches)
	pb.addIfAnyStr("command_name", f.CommandNames)
	pb.addIfAnyStr("resource_attributes ->> 'service.name'", f.Services)
	pb.addIfNotNilBool("is_ci", f.IsCI)

	sql := fmt.Sprintf(`
WITH hb AS (
    SELECT cli_version, log_attributes ->> 'cli.session_id' AS session_id,
           (log_attributes ->> 'cli.process.rss_bytes')::float8 AS rss,
           (log_attributes ->> 'cli.service.uptime_ms')::bigint AS up
    FROM logs
    WHERE %s AND log_attributes ? 'cli.process.rss_bytes' AND log_attributes ? 'cli.service.uptime_ms'
)
SELECT cli_version, %s AS band, count(*), count(DISTINCT session_id),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY rss), percentile_cont(0.95) WITHIN GROUP (ORDER BY rss)
FROM hb
GROUP BY 1, 2`, pb.where(), uptimeBandExpr)

	rows, err := q.pool.Query(ctx, sql, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("storage: runtime memory: %w", err)
	}
	defer rows.Close()
	out := []RuntimeMemoryPoint{}
	for rows.Next() {
		var p RuntimeMemoryPoint
		if err := rows.Scan(&p.CLIVersion, &p.Band, &p.Samples, &p.Runs, &p.P50, &p.P95); err != nil {
			return nil, fmt.Errorf("storage: scan runtime memory: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: runtime memory: %w", err)
	}
	sortMemory(out)
	return out, nil
}

// sortMemory orders by version (semver ascending, unparsable then missing
// versions last, like VersionFootprint) and then by band, so a version's
// bands read in uptime order.
func sortMemory(points []RuntimeMemoryPoint) {
	band := map[string]int{}
	for i, b := range UptimeBands {
		band[b] = i
	}
	sort.SliceStable(points, func(i, j int) bool {
		if c := compareVersionKeys(points[i].CLIVersion, points[j].CLIVersion); c != 0 {
			return c < 0
		}
		return band[points[i].Band] < band[points[j].Band]
	})
}
