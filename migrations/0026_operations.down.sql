DROP MATERIALIZED VIEW IF EXISTS cagg_operations_daily;
DROP MATERIALIZED VIEW IF EXISTS cagg_operations_hourly;

ALTER TABLE tenant_config DROP COLUMN IF EXISTS max_operation_names;

DROP TABLE IF EXISTS operation_overflow;
DROP TABLE IF EXISTS operation_names;
