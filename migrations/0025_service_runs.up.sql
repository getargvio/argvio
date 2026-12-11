-- Long-running processes (serve, daemon, watch): one row per process run,
-- folded at ingest from cli.service.started, cli.service.heartbeat and
-- cli.service.stopped (internal/storage/service_runs.go). Only records that
-- carry cli.session_id (basic tier and above) take part, since the session
-- id is what ties a run's events together.
--
-- A run with no stopped_at whose last_seen is older than three heartbeat
-- intervals (one hour when the interval is unknown) is "lost": killed or
-- crashed without reporting. That is decided at read time, so nothing has
-- to sweep runs into a lost state.
--
-- Purged by `argvio retention sweep` once last_seen passes the tenant's logs
-- retention. No foreign key to tenants, like the other ingest-written tables.
CREATE TABLE service_runs (
    tenant_id             UUID NOT NULL,
    session_id            TEXT NOT NULL,

    install_id            TEXT,
    service_name          TEXT,
    command_name          TEXT,
    cli_version           TEXT,
    os                    TEXT,
    arch                  TEXT,
    is_ci                 BOOLEAN,
    deployment_kind       TEXT,
    heartbeat_interval_ms BIGINT,

    -- started_at is NULL when the cli.service.started event never arrived;
    -- first_seen/last_seen span every event of the run.
    started_at            TIMESTAMPTZ,
    first_seen            TIMESTAMPTZ NOT NULL,
    last_seen             TIMESTAMPTZ NOT NULL,
    stopped_at            TIMESTAMPTZ,
    stop_reason           TEXT,
    exit_code             INTEGER,

    -- Latest reported uptime, current RSS (from the latest heartbeat), and
    -- the largest peak RSS and CPU time reported.
    uptime_ms             BIGINT,
    rss_bytes             BIGINT,
    peak_rss_bytes        BIGINT,
    cpu_time_ms           BIGINT,

    PRIMARY KEY (tenant_id, session_id)
);

CREATE INDEX idx_service_runs_tenant_last_seen ON service_runs (tenant_id, last_seen);
CREATE INDEX idx_service_runs_tenant_first_seen ON service_runs (tenant_id, first_seen);

-- Active installs count installs that keep a long-running process up, not
-- only those that started a session that day: a server started on Monday and
-- still running on Friday is active every day in between. The view is
-- rebuilt (a continuous aggregate's query can't be altered in place) so
-- install_hll also reads cli.service.heartbeat; session_count still counts
-- cli.session.started only.
--
-- The recreated view is empty until refreshed: the refresh policy below
-- backfills the last 30 days; run
--   CALL refresh_continuous_aggregate('cagg_session_activity_daily', NULL, NULL);
-- once after migrating to backfill everything still in raw `logs`.
DROP MATERIALIZED VIEW cagg_session_activity_daily;

CREATE MATERIALIZED VIEW cagg_session_activity_daily
WITH (timescaledb.continuous, timescaledb.materialized_only = false) AS
SELECT
    tenant_id,
    cli_version,
    os,
    arch,
    is_ci,
    time_bucket('1 day', time) AS bucket,
    count(*) FILTER (WHERE event_name = 'cli.session.started') AS session_count,
    hyperloglog(8192, log_attributes ->> 'cli.install_id')     AS install_hll
FROM logs
WHERE event_name IN ('cli.session.started', 'cli.service.heartbeat')
GROUP BY tenant_id, cli_version, os, arch, is_ci, bucket
WITH NO DATA;

SELECT add_continuous_aggregate_policy('cagg_session_activity_daily',
    start_offset      => INTERVAL '30 days',
    end_offset        => INTERVAL '1 hour',
    schedule_interval  => INTERVAL '1 hour'
);

CREATE INDEX idx_cagg_session_activity_daily_tenant_bucket
    ON cagg_session_activity_daily (tenant_id, bucket DESC);

SELECT add_retention_policy('cagg_session_activity_daily', drop_after => INTERVAL '730 days');
