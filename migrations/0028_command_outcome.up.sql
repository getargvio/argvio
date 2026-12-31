-- What a run's outcome was, when the CLI declares it (cli.command.outcome:
-- 'success' or 'failure') instead of leaving it to the exit code. A linter or
-- a scanner exits non-zero to say it found something, which is not a failure.
-- NULL means "not declared": the run failed if its exit code isn't 0.
ALTER TABLE traces ADD COLUMN outcome TEXT;
ALTER TABLE logs   ADD COLUMN outcome TEXT;

-- cagg_command_stats_* count every non-zero exit as an error, and dropping
-- them to change that would lose the rollup rows older than the 30 days of raw
-- traces they could be rebuilt from (see 0009). So the runs whose declared
-- outcome contradicts their exit code get a rollup of their own, with what to
-- add to error_count for them: -1 for a success that exited non-zero, +1 for
-- a failure that exited 0. Few runs declare one, so it stays small.
CREATE MATERIALIZED VIEW cagg_command_outcomes_hourly
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    tenant_id,
    command_name,
    cli_version,
    os,
    arch,
    is_ci,
    time_bucket('1 hour', time) AS bucket,
    count(*) FILTER (WHERE outcome = 'failure')
        - count(*) FILTER (WHERE outcome = 'success') AS error_correction
FROM traces
WHERE (span_name LIKE 'cli.command.%' OR span_name LIKE 'cli.subcommand.%')
  AND ((outcome = 'success' AND exit_code IS DISTINCT FROM 0)
    OR (outcome = 'failure' AND exit_code = 0))
GROUP BY tenant_id, command_name, cli_version, os, arch, is_ci, bucket
WITH NO DATA;

SELECT add_continuous_aggregate_policy('cagg_command_outcomes_hourly',
    start_offset      => INTERVAL '3 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval => INTERVAL '1 hour'
);

CREATE INDEX idx_cagg_command_outcomes_hourly_tenant_bucket
    ON cagg_command_outcomes_hourly (tenant_id, bucket DESC);

SELECT add_retention_policy('cagg_command_outcomes_hourly', drop_after => INTERVAL '90 days');

CREATE MATERIALIZED VIEW cagg_command_outcomes_daily
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    tenant_id,
    command_name,
    cli_version,
    os,
    arch,
    is_ci,
    time_bucket('1 day', bucket) AS bucket,
    sum(error_correction)        AS error_correction
FROM cagg_command_outcomes_hourly
GROUP BY tenant_id, command_name, cli_version, os, arch, is_ci, time_bucket('1 day', bucket)
WITH NO DATA;

SELECT add_continuous_aggregate_policy('cagg_command_outcomes_daily',
    start_offset      => INTERVAL '30 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval => INTERVAL '1 hour'
);

CREATE INDEX idx_cagg_command_outcomes_daily_tenant_bucket
    ON cagg_command_outcomes_daily (tenant_id, bucket DESC);

SELECT add_retention_policy('cagg_command_outcomes_daily', drop_after => INTERVAL '730 days');

-- The command stats with the corrections as extra rows, for queries that sum
-- error_count: sum(error_count) over any grouping is the number of failures.
CREATE VIEW command_stats_hourly AS
SELECT tenant_id, command_name, cli_version, os, arch, is_ci, bucket,
       invocation_count, error_count, duration_percentiles
FROM cagg_command_stats_hourly
UNION ALL
SELECT tenant_id, command_name, cli_version, os, arch, is_ci, bucket,
       0, error_correction, NULL
FROM cagg_command_outcomes_hourly;

CREATE VIEW command_stats_daily AS
SELECT tenant_id, command_name, cli_version, os, arch, is_ci, bucket,
       invocation_count, error_count, duration_percentiles
FROM cagg_command_stats_daily
UNION ALL
SELECT tenant_id, command_name, cli_version, os, arch, is_ci, bucket,
       0, error_correction, NULL
FROM cagg_command_outcomes_daily;
