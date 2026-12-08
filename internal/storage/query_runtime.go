package storage

import (
	"context"
	"fmt"
	"time"
)

// --- long-running processes, off service_runs --------------------------

// A run that hasn't stopped is lost once its last event is older than
// lostAfterHeartbeats heartbeat intervals, or lostAfterDefaultMs when the
// interval was never reported.
const (
	lostAfterHeartbeats = 3
	lostAfterDefaultMs  = 3600 * 1000
)

// runsCTE selects the filtered runs overlapping [from, to) with the derived
// columns every runtime query uses: run_start, run_end (the stop, or the
// last event of a run that never stopped), lost, running, and uptime (the
// reported uptime, or the time between start and end when none was
// reported). Placeholders for from and to must be the first two of pb.
func runsCTE(where string) string {
	return fmt.Sprintf(`runs AS (
    SELECT session_id, install_id, deployment_kind, stopped_at, stop_reason, last_seen, settings,
           COALESCE(started_at, first_seen) AS run_start,
           COALESCE(stopped_at, last_seen) AS run_end,
           lost,
           stopped_at IS NULL AND NOT lost AS running,
           COALESCE(uptime_ms::float8,
                    extract(epoch FROM COALESCE(stopped_at, last_seen) - COALESCE(started_at, first_seen)) * 1000) AS uptime
    FROM (
        SELECT *, stopped_at IS NULL
                  AND last_seen + %d * COALESCE(heartbeat_interval_ms, %d) * interval '1 millisecond' < now() AS lost
        FROM service_runs
        WHERE %s
    ) s
    WHERE COALESCE(started_at, first_seen) < $2 AND COALESCE(stopped_at, last_seen) >= $1
)`, lostAfterHeartbeats, lostAfterDefaultMs, where)
}

// runtimePredicates filters service_runs. from and to are always $1 and $2
// (after the tenant), which runsCTE and the queries below rely on.
func runtimePredicates(scope TenantScope, f Filters) *predicateBuilder {
	pb := &predicateBuilder{args: []any{f.Time.From, f.Time.To}}
	pb.add("tenant_id = $%d", scope.tenantID)
	pb.addIfAnyStr("cli_version", f.CLIVersions)
	pb.addIfAnyStr("os", f.OSes)
	pb.addIfAnyStr("arch", f.Arches)
	pb.addIfAnyStr("command_name", f.CommandNames)
	pb.addIfAnyStr("service_name", f.Services)
	pb.addIfNotNilBool("is_ci", f.IsCI)
	return pb
}

// Stop reasons grouped for the series: a stop the process chose, one it was
// forced into, and anything else it reported.
const (
	gracefulStopReasons = "('shutdown', 'idle', 'upgrade')"
	failedStopReasons   = "('error', 'panic')"
)

// RuntimeSummary describes the runs of long-running commands overlapping a
// time range.
type RuntimeSummary struct {
	// Running counts runs still sending heartbeats now.
	Running int64 `json:"running"`
	// Lost counts runs that went silent in the range without reporting a
	// stop: killed, crashed, or the machine went away.
	Lost int64 `json:"lost"`
	// Starts counts runs that started in the range.
	Starts int64 `json:"starts"`
	// Stops counts reported stops in the range, by reason, most first.
	Stops []RuntimeReasonCount `json:"stops"`
	// Uptime describes how long the runs that ended in the range (stopped
	// or lost) had been up.
	Uptime RuntimeUptime `json:"uptime"`
	// CrashLoopingInstalls counts installs whose runs ended in failure
	// (error, panic or lost) at least crashLoopThreshold times in the range.
	CrashLoopingInstalls int64 `json:"crash_looping_installs"`
	// Deployments counts runs overlapping the range per deployment kind,
	// "unknown" when the SDK didn't report one, most first.
	Deployments []RuntimeDeploymentCount `json:"deployments"`
}

// RuntimeReasonCount is how many runs stopped for one reason.
type RuntimeReasonCount struct {
	Reason string `json:"reason"`
	Runs   int64  `json:"runs"`
}

// RuntimeDeploymentCount is how many runs one deployment kind had.
type RuntimeDeploymentCount struct {
	Kind string `json:"kind"`
	Runs int64  `json:"runs"`
}

// RuntimeUptime holds uptime percentiles in milliseconds; nil when no run
// ended in the range.
type RuntimeUptime struct {
	Runs int64    `json:"runs"`
	P50  *float64 `json:"p50_ms"`
	P90  *float64 `json:"p90_ms"`
	P99  *float64 `json:"p99_ms"`
}

// crashLoopThreshold is how many failed ends in the range make an install
// count as crash-looping.
const crashLoopThreshold = 3

// RuntimeSummary aggregates the runs of long-running commands that overlap
// f.Time. Only basic-tier-or-above runs are tracked (a run is keyed by its
// session id).
func (q *QueryBuilder) RuntimeSummary(ctx context.Context, scope TenantScope, f Filters) (RuntimeSummary, error) {
	pb := runtimePredicates(scope, f)
	cte := "WITH " + runsCTE(pb.where())
	out := RuntimeSummary{Stops: []RuntimeReasonCount{}, Deployments: []RuntimeDeploymentCount{}}

	failedEnd := fmt.Sprintf(`(lost AND last_seen >= $1 AND last_seen < $2)
        OR (stopped_at >= $1 AND stopped_at < $2 AND stop_reason IN %s)`, failedStopReasons)
	err := q.pool.QueryRow(ctx, cte+fmt.Sprintf(`,
ended AS (
    SELECT uptime FROM runs
    WHERE (stopped_at >= $1 AND stopped_at < $2) OR (lost AND last_seen >= $1 AND last_seen < $2)
),
pct AS (
    SELECT count(*) AS n, percentile_cont(ARRAY[0.5, 0.9, 0.99]) WITHIN GROUP (ORDER BY uptime) AS p FROM ended
)
SELECT
    (SELECT count(*) FILTER (WHERE running) FROM runs),
    (SELECT count(*) FILTER (WHERE lost AND last_seen >= $1 AND last_seen < $2) FROM runs),
    (SELECT count(*) FILTER (WHERE run_start >= $1) FROM runs),
    (SELECT count(*) FROM (
        SELECT install_id FROM runs
        WHERE install_id IS NOT NULL AND (%s)
        GROUP BY install_id HAVING count(*) >= %d) c),
    pct.n, pct.p[1], pct.p[2], pct.p[3]
FROM pct`, failedEnd, crashLoopThreshold), pb.args...).Scan(
		&out.Running, &out.Lost, &out.Starts, &out.CrashLoopingInstalls,
		&out.Uptime.Runs, &out.Uptime.P50, &out.Uptime.P90, &out.Uptime.P99)
	if err != nil {
		return out, fmt.Errorf("storage: runtime summary: %w", err)
	}

	rows, err := q.pool.Query(ctx, cte+`
SELECT COALESCE(stop_reason, 'other') AS reason, count(*) AS runs
FROM runs
WHERE stopped_at >= $1 AND stopped_at < $2
GROUP BY 1
ORDER BY 2 DESC, 1 ASC`, pb.args...)
	if err != nil {
		return out, fmt.Errorf("storage: runtime stops: %w", err)
	}
	for rows.Next() {
		var r RuntimeReasonCount
		if err := rows.Scan(&r.Reason, &r.Runs); err != nil {
			rows.Close()
			return out, fmt.Errorf("storage: scan runtime stops: %w", err)
		}
		out.Stops = append(out.Stops, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("storage: runtime stops: %w", err)
	}

	rows, err = q.pool.Query(ctx, cte+`
SELECT COALESCE(deployment_kind, 'unknown') AS kind, count(*) AS runs
FROM runs
GROUP BY 1
ORDER BY 2 DESC, 1 ASC`, pb.args...)
	if err != nil {
		return out, fmt.Errorf("storage: runtime deployments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d RuntimeDeploymentCount
		if err := rows.Scan(&d.Kind, &d.Runs); err != nil {
			return out, fmt.Errorf("storage: scan runtime deployments: %w", err)
		}
		out.Deployments = append(out.Deployments, d)
	}
	return out, rows.Err()
}

// RuntimePoint is one bucket of the runtime series.
type RuntimePoint struct {
	Bucket time.Time `json:"bucket"`
	// Starts counts runs that started in the bucket.
	Starts int64 `json:"starts"`
	// GracefulStops counts stops the process chose (shutdown, idle,
	// upgrade), FailedStops those it was forced into (error, panic), and
	// OtherStops any other reported stop.
	GracefulStops int64 `json:"graceful_stops"`
	FailedStops   int64 `json:"failed_stops"`
	OtherStops    int64 `json:"other_stops"`
	// Lost counts runs that went silent in the bucket without a stop.
	Lost int64 `json:"lost"`
	// Running counts runs up at any point in the bucket.
	Running int64 `json:"running"`
}

// bucketStep is the interval between buckets for generate_series. Fixed
// literals only, like rebucket.
var bucketStep = map[Bucket]string{
	BucketHour:  "1 hour",
	BucketDay:   "1 day",
	BucketWeek:  "1 week",
	BucketMonth: "1 month",
}

// RuntimeSeries counts starts, stops, lost and running runs per bucket over
// f.Time. Every bucket in the range is returned, empty ones as zeros.
func (q *QueryBuilder) RuntimeSeries(ctx context.Context, scope TenantScope, f Filters, bucket Bucket) ([]RuntimePoint, error) {
	step, ok := bucketStep[bucket]
	if !ok {
		return nil, fmt.Errorf("storage: unsupported bucket %q", bucket)
	}
	pb := runtimePredicates(scope, f)
	in := func(col string) string {
		return fmt.Sprintf("%[1]s >= b.b AND %[1]s < b.b + interval '%[2]s'", col, step)
	}
	sql := "WITH " + runsCTE(pb.where()) + fmt.Sprintf(`,
b AS (
    SELECT generate_series(date_trunc('%[1]s', $1::timestamptz, 'UTC'), $2::timestamptz - interval '1 microsecond', interval '%[2]s') AS b
)
SELECT b.b,
       count(r.session_id) FILTER (WHERE %[3]s),
       count(r.session_id) FILTER (WHERE %[4]s AND r.stop_reason IN %[5]s),
       count(r.session_id) FILTER (WHERE %[4]s AND r.stop_reason IN %[6]s),
       count(r.session_id) FILTER (WHERE %[4]s AND (r.stop_reason IS NULL OR r.stop_reason NOT IN %[5]s AND r.stop_reason NOT IN %[6]s)),
       count(r.session_id) FILTER (WHERE r.lost AND %[7]s),
       count(r.session_id)
FROM b
LEFT JOIN runs r ON r.run_start < b.b + interval '%[2]s' AND r.run_end >= b.b
GROUP BY b.b
ORDER BY b.b ASC`, bucket, step, in("r.run_start"), in("r.stopped_at"), gracefulStopReasons, failedStopReasons, in("r.last_seen"))

	rows, err := q.pool.Query(ctx, sql, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("storage: runtime series: %w", err)
	}
	defer rows.Close()
	out := []RuntimePoint{}
	for rows.Next() {
		var p RuntimePoint
		if err := rows.Scan(&p.Bucket, &p.Starts, &p.GracefulStops, &p.FailedStops, &p.OtherStops, &p.Lost, &p.Running); err != nil {
			return nil, fmt.Errorf("storage: scan runtime series: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
