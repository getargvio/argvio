package otlp

import (
	"context"
	"sort"
	"strings"

	"github.com/getargvio/argvio/internal/storage"
)

// Plausibility bounds for the lifecycle attributes of a long-running
// process, for the same reason as the resource-usage bounds in usage.go: one
// faulty client must not drag a version's percentiles or make a live run
// look lost forever.
const (
	// maxPlausibleUptimeMs is 400 days; a process reporting more has a broken
	// clock or counter rather than that uptime.
	maxPlausibleUptimeMs int64 = 400 * 24 * 3600 * 1000
	// Heartbeat intervals outside 1 second to 1 day are misconfigurations:
	// shorter floods ingest, longer can't tell a live run from a lost one.
	minPlausibleHeartbeatMs int64 = 1000
	maxPlausibleHeartbeatMs int64 = 24 * 3600 * 1000
)

// serviceBounds is the accepted range of each integer lifecycle attribute.
var serviceBounds = map[string][2]int64{
	"cli.service.uptime_ms":             {0, maxPlausibleUptimeMs},
	"cli.service.heartbeat_interval_ms": {minPlausibleHeartbeatMs, maxPlausibleHeartbeatMs},
	"cli.process.rss_bytes":             {1, maxPlausiblePeakRSSBytes},
	"cli.process.peak_rss_bytes":        {1, maxPlausiblePeakRSSBytes},
	"cli.process.cpu_time_ms":           {1, maxPlausibleCPUTimeMs},
}

// dropImplausibleServiceAttrs removes lifecycle attributes whose value is
// outside its bounds, keeping the rest of the record. Unlike the command
// span's resource usage they stay in log_attributes, where service_runs
// tracking and the memory queries read them.
func dropImplausibleServiceAttrs(eventName string, kept map[string]any) {
	if !storage.IsServiceEvent(eventName) {
		return
	}
	for k, b := range serviceBounds {
		v, ok := kept[k]
		if !ok {
			continue
		}
		if n, isInt := v.(int64); !isInt || n < b[0] || n > b[1] {
			delete(kept, k)
		}
	}
}

// trackServiceRuns folds the batch's lifecycle events into service_runs,
// failing soft like trackInstalls: the logs are already stored, and
// `argvio installs backfill` rebuilds the runs from them.
func (p *Pipeline) trackServiceRuns(ctx context.Context, rows []storage.LogRow) {
	var events []storage.ServiceRunEvent
	for _, r := range rows {
		if e, ok := storage.ServiceRunEventFromLog(r); ok {
			events = append(events, e)
		}
	}
	if err := p.Writer.TrackServiceRuns(ctx, events); err != nil {
		p.Log.Error("otlp: tracking service runs failed", "error", err, "tenant_id", p.tenantUUID())
	}
}

// maxSettingsPerEvent bounds how many cli.setting.* attributes one
// cli.service.config event keeps, so a misbehaving product can't make one
// run's snapshot (and every settings query) grow without bound.
const maxSettingsPerEvent = 32

// capSettings drops the settings of a cli.service.config record past the
// first maxSettingsPerEvent in key order, so the choice is deterministic.
func capSettings(eventName string, kept map[string]any) {
	if eventName != storage.EventServiceConfig {
		return
	}
	var keys []string
	for k := range kept {
		if strings.HasPrefix(k, storage.SettingPrefix) {
			keys = append(keys, k)
		}
	}
	if len(keys) <= maxSettingsPerEvent {
		return
	}
	sort.Strings(keys)
	for _, k := range keys[maxSettingsPerEvent:] {
		delete(kept, k)
	}
}
