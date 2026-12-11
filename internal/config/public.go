package config

import "time"

// PublicConfig configures the OTLP ingest server. Every bound here exists
// because the public server treats every incoming request as untrusted —
// see docs/architecture.md.
type PublicConfig struct {
	GRPCListenAddr string    `koanf:"grpc_listen_addr"`
	HTTPListenAddr string    `koanf:"http_listen_addr"`
	TLS            TLSConfig `koanf:"tls"`

	// Layer 1 structural bounds (docs/allowlist.md). Deliberately config,
	// not magic numbers in the ingest code.
	MaxBatchSize                  int           `koanf:"max_batch_size"`
	MaxAttributeCount             int           `koanf:"max_attribute_count"`
	MaxAttributeKeyLength         int           `koanf:"max_attribute_key_length"`
	MaxAttributeStringValueLength int           `koanf:"max_attribute_string_value_length"`
	MaxTimestampSkewPast          time.Duration `koanf:"max_timestamp_skew_past"`
	MaxTimestampSkewFuture        time.Duration `koanf:"max_timestamp_skew_future"`

	// Distinct cli.error.reason values kept per tenant; past it, new ones
	// are stored as "other" (internal/otlp/reasons.go).
	MaxErrorReasonsPerTenant int `koanf:"max_error_reasons_per_tenant"`
	// Distinct cli.counter.name values kept per tenant, and distinct
	// cli.counter.label values kept per name; past them, new ones are stored
	// as "other" (internal/otlp/counters.go).
	MaxCounterNamesPerTenant int `koanf:"max_counter_names_per_tenant"`
	MaxCounterLabelsPerName  int `koanf:"max_counter_labels_per_name"`
	// The same for cli.measure.name and cli.measure.label
	// (internal/otlp/measures.go).
	MaxMeasureNamesPerTenant int `koanf:"max_measure_names_per_tenant"`
	MaxMeasureLabelsPerName  int `koanf:"max_measure_labels_per_name"`
	// Dimensions (cli.dim.<key> attributes) a cli.counter or cli.measure
	// data point may carry; a point with more is rejected, never truncated.
	// Their canonical tuple is stored as the label, so the *_labels_per_name
	// caps above bound the tuples per name.
	MaxMetricDims int `koanf:"max_metric_dims"`
	// The same caps as counters for cli.value names and labels
	// (internal/otlp/values.go).
	MaxValueNamesPerTenant int `koanf:"max_value_names_per_tenant"`
	MaxValueLabelsPerName  int `koanf:"max_value_labels_per_name"`
	// Distinct cli.operation.name values kept per tenant; past it, new ones
	// are stored as "other" (internal/otlp/operations.go).
	MaxOperationNamesPerTenant int `koanf:"max_operation_names_per_tenant"`
	// Distinct values kept per (counter or measure name, dimension key); past
	// it, new ones are stored as "other" inside the tuple
	// (internal/otlp/dims.go).
	MaxDimValuesPerKey int `koanf:"max_dim_values_per_key"`

	APIKeyCacheTTL time.Duration `koanf:"api_key_cache_ttl"`
	// How long ingest caches a tenant's metric catalog (the rules it checks
	// vendor metrics against). A catalog change applies within it.
	MetricCatalogCacheTTL time.Duration `koanf:"metric_catalog_cache_ttl"`

	RateLimitRequestsPerSecond float64 `koanf:"rate_limit_requests_per_second"`
	RateLimitBytesPerSecond    float64 `koanf:"rate_limit_bytes_per_second"`
	RateLimitBurst             int     `koanf:"rate_limit_burst"`

	// JWT/OIDC rate limits, separate from the api_key ones above. Zero inherits them.
	JWTRateLimitRequestsPerSecond float64 `koanf:"jwt_rate_limit_requests_per_second"`
	JWTRateLimitBytesPerSecond    float64 `koanf:"jwt_rate_limit_bytes_per_second"`
	JWTRateLimitBurst             int     `koanf:"jwt_rate_limit_burst"`

	// Allowlist/tier schema (internal/allowlist).
	AllowlistSchemaPath string `koanf:"allowlist_schema_path"`
	AllowlistHotReload  bool   `koanf:"allowlist_hot_reload"`

	ShutdownGracePeriod time.Duration `koanf:"shutdown_grace_period"`
}

func publicDefaults() map[string]any {
	return map[string]any{
		"public.grpc_listen_addr": "0.0.0.0:4317",
		"public.http_listen_addr": "0.0.0.0:4318",
		"public.tls.enabled":      false,

		"public.max_batch_size":                    1000,
		"public.max_attribute_count":               64,
		"public.max_attribute_key_length":          128,
		"public.max_attribute_string_value_length": 4096,
		"public.max_timestamp_skew_past":           defaultDayDuration,
		"public.max_timestamp_skew_future":         "5m",
		"public.max_error_reasons_per_tenant":      100,
		"public.max_counter_names_per_tenant":      200,
		"public.max_counter_labels_per_name":       50,
		"public.max_measure_names_per_tenant":      100,
		"public.max_measure_labels_per_name":       50,
		"public.max_metric_dims":                   3,
		"public.max_value_names_per_tenant":        100,
		"public.max_value_labels_per_name":         50,
		"public.max_operation_names_per_tenant":    200,
		"public.max_dim_values_per_key":            50,

		"public.api_key_cache_ttl":        defaultCacheTTL,
		"public.metric_catalog_cache_ttl": defaultCacheTTL,

		"public.rate_limit_requests_per_second": 200.0,
		"public.rate_limit_bytes_per_second":    5_000_000.0,
		"public.rate_limit_burst":               400,

		"public.jwt_rate_limit_requests_per_second": 0.0,
		"public.jwt_rate_limit_bytes_per_second":    0.0,
		"public.jwt_rate_limit_burst":               0,

		"public.allowlist_schema_path": "schema/allowlist/v1.yaml",
		"public.allowlist_hot_reload":  true,

		"public.shutdown_grace_period": "15s",
	}
}
