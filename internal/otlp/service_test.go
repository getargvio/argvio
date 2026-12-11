package otlp

import "testing"

func TestDropImplausibleServiceAttrs(t *testing.T) {
	kept := map[string]any{
		"cli.service.uptime_ms":             int64(-1),
		"cli.service.heartbeat_interval_ms": int64(10),
		"cli.process.rss_bytes":             int64(1 << 20),
		"cli.process.peak_rss_bytes":        int64(1 << 50),
		"cli.process.cpu_time_ms":           "12",
		"cli.session_id":                    "s1",
	}
	dropImplausibleServiceAttrs("cli.service.heartbeat", kept)
	for _, k := range []string{"cli.service.uptime_ms", "cli.service.heartbeat_interval_ms", "cli.process.peak_rss_bytes", "cli.process.cpu_time_ms"} {
		if _, ok := kept[k]; ok {
			t.Errorf("%s kept, want dropped", k)
		}
	}
	if kept["cli.process.rss_bytes"] != int64(1<<20) || kept["cli.session_id"] != "s1" {
		t.Errorf("plausible attributes dropped: %v", kept)
	}

	other := map[string]any{"cli.process.peak_rss_bytes": int64(-5)}
	dropImplausibleServiceAttrs("cli.command.completed", other)
	if _, ok := other["cli.process.peak_rss_bytes"]; !ok {
		t.Error("attributes of other events must be left alone")
	}

	zero := map[string]any{"cli.service.uptime_ms": int64(0)}
	dropImplausibleServiceAttrs("cli.service.stopped", zero)
	if _, ok := zero["cli.service.uptime_ms"]; !ok {
		t.Error("an uptime of zero is a real measurement")
	}
}
