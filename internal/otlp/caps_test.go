package otlp

import (
	"testing"

	"github.com/getargvio/argvio/internal/tenant"
)

func TestMetricCapsResolution(t *testing.T) {
	names, dims, ops := 7, 5, 30
	p := &Pipeline{
		Bounds: Bounds{MaxCounterNamesPerTenant: 200, MaxCounterLabelsPerName: 50, MaxMetricDims: 3, MaxOperationNamesPerTenant: 500},
		Tenant: &tenant.Resolved{Config: tenant.Config{MetricCaps: tenant.MetricCaps{MaxCounterNames: &names, MaxMetricDims: &dims, MaxOperationNames: &ops}}},
	}
	got := p.metricCaps()
	want := metricCaps{
		counterNames: 7, counterLabels: 50, // override, then global
		measureNames: defaultMaxMeasureNames, measureLabels: defaultMaxMeasureLabels, // neither: the default
		valueNames: defaultMaxValueNames, valueLabels: defaultMaxValueLabels,
		dims: 5, dimValues: defaultMaxDimValuesPerKey,
		operationNames: 30, // override over global
	}
	if got != want {
		t.Errorf("metricCaps() = %+v, want %+v", got, want)
	}
}
