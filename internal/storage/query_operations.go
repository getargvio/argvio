package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Operation rollups (migrations/0026), same hourly/daily layering as the
// measure ones.
const (
	caggOperationsHourly = "cagg_operations_hourly"
	caggOperationsDaily  = "cagg_operations_daily"
)

// operationAggregates sums a rollup's histogram columns, splits the calls by
// outcome and unions the install sketches; operationAgg scans it.
const operationAggregates = `COALESCE(sum(call_count), 0)::bigint, COALESCE(sum(datapoint_count), 0)::bigint, sum(sum_ms), min(min_ms), max(max_ms),
       COALESCE(sum(bkt_0), 0)::bigint, COALESCE(sum(bkt_1), 0)::bigint, COALESCE(sum(bkt_2), 0)::bigint, COALESCE(sum(bkt_3), 0)::bigint, COALESCE(sum(bkt_4), 0)::bigint, COALESCE(sum(bkt_5), 0)::bigint, COALESCE(sum(bkt_6), 0)::bigint, COALESCE(sum(bkt_7), 0)::bigint, COALESCE(sum(bkt_8), 0)::bigint, COALESCE(sum(bkt_9), 0)::bigint, COALESCE(sum(bkt_10), 0)::bigint, COALESCE(sum(bkt_11), 0)::bigint,
       COALESCE(sum(call_count) FILTER (WHERE outcome = 'server_error'), 0)::bigint,
       COALESCE(sum(call_count) FILTER (WHERE outcome = 'client_error'), 0)::bigint,
       COALESCE(sum(call_count) FILTER (WHERE outcome = 'canceled'), 0)::bigint,
       sum(install_datapoint_count)::bigint,
       distinct_count(rollup(install_hll))`

type operationAgg struct {
	measureAgg
	serverErrors, clientErrors, canceled int64
	installPoints                        *int64
	installs                             *int64
}

func (a *operationAgg) dest() []any {
	return append(a.measureAgg.dest(), &a.serverErrors, &a.clientErrors, &a.canceled, &a.installPoints, &a.installs)
}

// OperationStats summarizes the calls behind a group of
// cli.operation.duration data points. Latency percentiles are estimates
// interpolated from the fixed histogram buckets, nil without calls. ErrorRate
// is server errors over calls, ClientErrorRate client errors over calls, both
// nil without calls. Installs is the approximate number of installs that
// reported the operation; nil when no data point carried an install id
// (anonymous tier only).
type OperationStats struct {
	Calls           int64    `json:"calls"`
	ServerErrors    int64    `json:"server_errors"`
	ClientErrors    int64    `json:"client_errors"`
	Canceled        int64    `json:"canceled"`
	ErrorRate       *float64 `json:"error_rate"`
	ClientErrorRate *float64 `json:"client_error_rate"`
	SumMS           float64  `json:"sum_ms"`
	P50             *float64 `json:"p50_ms"`
	P95             *float64 `json:"p95_ms"`
	P99             *float64 `json:"p99_ms"`
	MaxMS           *float64 `json:"max_ms"`
	Installs        *int64   `json:"installs"`
}

func (a *operationAgg) stats() OperationStats {
	m := a.measureAgg.stats()
	s := OperationStats{
		Calls: a.count, ServerErrors: a.serverErrors, ClientErrors: a.clientErrors, Canceled: a.canceled,
		SumMS: m.SumMS, P50: m.P50, P95: m.P95, P99: m.P99, MaxMS: m.MaxMS,
	}
	if a.count > 0 {
		e, c := float64(a.serverErrors)/float64(a.count), float64(a.clientErrors)/float64(a.count)
		s.ErrorRate, s.ClientErrorRate = &e, &c
	}
	if a.installPoints != nil && *a.installPoints > 0 {
		s.Installs = a.installs
	}
	return s
}

// OperationSummary is one operation over the query window. Kind is the kind
// most of its calls reported ("" when none did).
type OperationSummary struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	OperationStats
}

// OperationOverflow is how many cli.operation.duration data points a tenant
// has had stored as "other" past public.max_operation_names_per_tenant.
// Names that looked like raw paths are folded too but not counted here.
type OperationOverflow struct {
	FoldedNames  int64      `json:"folded_names"`
	LastFoldedAt *time.Time `json:"last_folded_at"`
}

// OperationList is the response of Operations.
type OperationList struct {
	Operations []OperationSummary `json:"operations"`
	Overflow   OperationOverflow  `json:"overflow"`
}

// operationPredicates is vendorPredicates for the operation rollups, plus a
// filter on the operation kind.
func operationPredicates(scope TenantScope, f Filters, kinds []string) *predicateBuilder {
	pb := vendorPredicates(scope, f)
	pb.addIfAnyStr("operation_kind", kinds)
	return pb
}

// Operations lists the tenant's operations with their statistics over
// f.Time, most called first, off the daily rollup, with the tenant's fold
// counts.
func (q *QueryBuilder) Operations(ctx context.Context, scope TenantScope, f Filters, kinds []string) (OperationList, error) {
	pb := operationPredicates(scope, f, kinds)
	limitPh := pb.nextPlaceholder(clampLimit(f.Limit))
	offsetPh := pb.nextPlaceholder(f.Offset)

	sql := fmt.Sprintf(`
SELECT operation_name, COALESCE(mode() WITHIN GROUP (ORDER BY operation_kind), ''), %s
FROM %s
WHERE %s
GROUP BY operation_name
ORDER BY 3 DESC, operation_name ASC
LIMIT %s OFFSET %s`, operationAggregates, caggOperationsDaily, pb.where(), limitPh, offsetPh)

	rows, err := q.pool.Query(ctx, sql, pb.args...)
	if err != nil {
		return OperationList{}, fmt.Errorf("storage: operations: %w", err)
	}
	defer rows.Close()
	out := OperationList{Operations: []OperationSummary{}}
	for rows.Next() {
		var o OperationSummary
		var a operationAgg
		if err := rows.Scan(append([]any{&o.Name, &o.Kind}, a.dest()...)...); err != nil {
			return OperationList{}, fmt.Errorf("storage: scan operations: %w", err)
		}
		o.OperationStats = a.stats()
		out.Operations = append(out.Operations, o)
	}
	if err := rows.Err(); err != nil {
		return OperationList{}, fmt.Errorf("storage: operations: %w", err)
	}

	err = q.pool.QueryRow(ctx, `SELECT folded_names, last_folded_at FROM operation_overflow WHERE tenant_id = $1`, scope.tenantID).
		Scan(&out.Overflow.FoldedNames, &out.Overflow.LastFoldedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return OperationList{}, fmt.Errorf("storage: operation overflow: %w", err)
	}
	return out, nil
}

// OperationPoint is one bucket of an operation's time series.
type OperationPoint struct {
	Bucket time.Time `json:"bucket"`
	OperationStats
}

// OperationDetail is one operation over the query window: its overall
// statistics and the per-bucket series.
type OperationDetail struct {
	Name   string           `json:"name"`
	Kind   string           `json:"kind"`
	Stats  OperationStats   `json:"stats"`
	Series []OperationPoint `json:"series"`
}

// OperationSeries returns one operation's statistics over f.Time and per
// bucket, off the hourly rollup for bucket=hour and the daily one otherwise.
// Installs per bucket are distinct within the bucket; the overall figure is
// distinct across the whole window, not a sum.
func (q *QueryBuilder) OperationSeries(ctx context.Context, scope TenantScope, f Filters, kinds []string, name string, bucket Bucket) (OperationDetail, error) {
	table, bucketExpr := caggOperationsHourly, bucketColumn
	if bucket != BucketHour {
		expr, err := rebucket(bucket, BucketDay)
		if err != nil {
			return OperationDetail{}, err
		}
		table, bucketExpr = caggOperationsDaily, expr
	}
	pb := operationPredicates(scope, f, kinds)
	pb.add("operation_name = $%d", name)
	out := OperationDetail{Name: name, Series: []OperationPoint{}}

	var total operationAgg
	if err := q.pool.QueryRow(ctx, fmt.Sprintf(`
SELECT COALESCE(mode() WITHIN GROUP (ORDER BY operation_kind), ''), %s FROM %s WHERE %s`,
		operationAggregates, table, pb.where()), pb.args...).Scan(append([]any{&out.Kind}, total.dest()...)...); err != nil {
		return OperationDetail{}, fmt.Errorf("storage: operation stats: %w", err)
	}
	out.Stats = total.stats()

	rows, err := q.pool.Query(ctx, fmt.Sprintf(`
SELECT %s AS b, %s FROM %s WHERE %s GROUP BY 1 ORDER BY 1 ASC`,
		bucketExpr, operationAggregates, table, pb.where()), pb.args...)
	if err != nil {
		return OperationDetail{}, fmt.Errorf("storage: operation series: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p OperationPoint
		var a operationAgg
		if err := rows.Scan(append([]any{&p.Bucket}, a.dest()...)...); err != nil {
			return OperationDetail{}, fmt.Errorf("storage: scan operation series: %w", err)
		}
		p.OperationStats = a.stats()
		out.Series = append(out.Series, p)
	}
	return out, rows.Err()
}
