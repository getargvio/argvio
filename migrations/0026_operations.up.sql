-- Operations handled by long-running processes (cli.operation.duration):
-- HTTP routes, RPC methods, jobs. The name vocabulary is capped per tenant like
-- the vendor metrics' (internal/storage/operations.go); an operation has no
-- label, so there is no labels table. folded_labels stays 0 and is only there
-- because admission shares one statement with the other vocabularies.
CREATE TABLE operation_names (
    tenant_id      UUID NOT NULL,
    operation_name TEXT NOT NULL,
    first_seen     TIMESTAMPTZ NOT NULL,
    last_seen      TIMESTAMPTZ NOT NULL,

    PRIMARY KEY (tenant_id, operation_name)
);

CREATE TABLE operation_overflow (
    tenant_id      UUID PRIMARY KEY,
    folded_names   BIGINT NOT NULL,
    folded_labels  BIGINT NOT NULL DEFAULT 0,
    last_folded_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE tenant_config
    ADD COLUMN max_operation_names INTEGER CHECK (max_operation_names > 0);

-- Rollups, like cagg_measures_* (same bucket bounds, migration 0014) with the
-- operation's kind and outcome instead of a label, and the installs behind
-- each row for reach (migration 0022).
CREATE MATERIALIZED VIEW cagg_operations_hourly
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    tenant_id,
    datapoint_attributes ->> 'cli.operation.name'    AS operation_name,
    datapoint_attributes ->> 'cli.operation.kind'    AS operation_kind,
    datapoint_attributes ->> 'cli.operation.outcome' AS outcome,
    resource_attributes ->> 'service.name' AS service_name,
    command_name,
    cli_version,
    os,
    arch,
    is_ci,
    time_bucket('1 hour', time) AS bucket,
    sum(histogram_count)        AS call_count,
    sum(histogram_sum)          AS sum_ms,
    min(histogram_min)          AS min_ms,
    max(histogram_max)          AS max_ms,
    sum(histogram_bucket_counts[1]) AS bkt_0,
    sum(histogram_bucket_counts[2]) AS bkt_1,
    sum(histogram_bucket_counts[3]) AS bkt_2,
    sum(histogram_bucket_counts[4]) AS bkt_3,
    sum(histogram_bucket_counts[5]) AS bkt_4,
    sum(histogram_bucket_counts[6]) AS bkt_5,
    sum(histogram_bucket_counts[7]) AS bkt_6,
    sum(histogram_bucket_counts[8]) AS bkt_7,
    sum(histogram_bucket_counts[9]) AS bkt_8,
    sum(histogram_bucket_counts[10]) AS bkt_9,
    sum(histogram_bucket_counts[11]) AS bkt_10,
    sum(histogram_bucket_counts[12]) AS bkt_11,
    count(*)                    AS datapoint_count,
    hyperloglog(8192, datapoint_attributes ->> 'cli.install_id') AS install_hll,
    count(datapoint_attributes ->> 'cli.install_id') AS install_datapoint_count
FROM metrics
WHERE metric_name = 'cli.operation.duration' AND metric_type = 'histogram'
GROUP BY tenant_id, datapoint_attributes ->> 'cli.operation.name', datapoint_attributes ->> 'cli.operation.kind',
         datapoint_attributes ->> 'cli.operation.outcome', resource_attributes ->> 'service.name',
         command_name, cli_version, os, arch, is_ci, bucket
WITH NO DATA;

SELECT add_continuous_aggregate_policy('cagg_operations_hourly',
    start_offset      => INTERVAL '3 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval  => INTERVAL '1 hour'
);

CREATE INDEX idx_cagg_operations_hourly_tenant_name_bucket
    ON cagg_operations_hourly (tenant_id, operation_name, bucket DESC);

SELECT add_retention_policy('cagg_operations_hourly', drop_after => INTERVAL '90 days');

CREATE MATERIALIZED VIEW cagg_operations_daily
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    tenant_id,
    operation_name,
    operation_kind,
    outcome,
    service_name,
    command_name,
    cli_version,
    os,
    arch,
    is_ci,
    time_bucket('1 day', bucket) AS bucket,
    sum(call_count)              AS call_count,
    sum(sum_ms)                  AS sum_ms,
    min(min_ms)                  AS min_ms,
    max(max_ms)                  AS max_ms,
    sum(bkt_0) AS bkt_0,
    sum(bkt_1) AS bkt_1,
    sum(bkt_2) AS bkt_2,
    sum(bkt_3) AS bkt_3,
    sum(bkt_4) AS bkt_4,
    sum(bkt_5) AS bkt_5,
    sum(bkt_6) AS bkt_6,
    sum(bkt_7) AS bkt_7,
    sum(bkt_8) AS bkt_8,
    sum(bkt_9) AS bkt_9,
    sum(bkt_10) AS bkt_10,
    sum(bkt_11) AS bkt_11,
    sum(datapoint_count)         AS datapoint_count,
    rollup(install_hll)          AS install_hll,
    sum(install_datapoint_count) AS install_datapoint_count
FROM cagg_operations_hourly
GROUP BY tenant_id, operation_name, operation_kind, outcome, service_name, command_name, cli_version, os, arch, is_ci,
         time_bucket('1 day', bucket)
WITH NO DATA;

SELECT add_continuous_aggregate_policy('cagg_operations_daily',
    start_offset      => INTERVAL '30 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval  => INTERVAL '1 hour'
);

CREATE INDEX idx_cagg_operations_daily_tenant_bucket
    ON cagg_operations_daily (tenant_id, bucket DESC);
CREATE INDEX idx_cagg_operations_daily_tenant_name_bucket
    ON cagg_operations_daily (tenant_id, operation_name, bucket DESC);

SELECT add_retention_policy('cagg_operations_daily', drop_after => INTERVAL '730 days');
