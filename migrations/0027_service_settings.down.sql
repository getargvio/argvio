ALTER TABLE service_runs
    DROP COLUMN IF EXISTS settings,
    DROP COLUMN IF EXISTS settings_at;
