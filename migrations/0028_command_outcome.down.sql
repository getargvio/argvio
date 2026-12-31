DROP VIEW IF EXISTS command_stats_daily;
DROP VIEW IF EXISTS command_stats_hourly;
DROP MATERIALIZED VIEW IF EXISTS cagg_command_outcomes_daily;
DROP MATERIALIZED VIEW IF EXISTS cagg_command_outcomes_hourly;
ALTER TABLE logs   DROP COLUMN IF EXISTS outcome;
ALTER TABLE traces DROP COLUMN IF EXISTS outcome;
