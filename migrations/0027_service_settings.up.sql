-- The latest settings snapshot of a long-running process (cli.service.config),
-- kept on its run: {"storage": "postgres", "tls": "on"}, keys without the
-- cli.setting. prefix. settings_at is when that snapshot was taken, so an
-- older one arriving late never replaces a newer one. Both NULL when the run
-- never reported its settings.
ALTER TABLE service_runs
    ADD COLUMN settings    JSONB,
    ADD COLUMN settings_at TIMESTAMPTZ;
