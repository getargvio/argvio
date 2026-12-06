package metricsapi

import (
	"strings"
	"testing"
)

func TestValidTraceID(t *testing.T) {
	cases := map[string]bool{
		"ed6651f361204ea8a9b1e0f9cf092661":   true,
		strings.Repeat("0", 32):              true,
		"":                                   false,
		"ed6651f361204ea8a9b1e0f9cf09266":    false, // 31
		"ed6651f361204ea8a9b1e0f9cf0926611":  false, // 33
		"ED6651F361204EA8A9B1E0F9CF092661":   false, // stored lowercase
		"ed6651f361204ea8a9b1e0f9cf09266g":   false,
		"ed6651f3-6120-4ea8-a9b1-e0f9cf0926": false,
	}
	for in, want := range cases {
		if got := validTraceID(in); got != want {
			t.Errorf("validTraceID(%q) = %v, want %v", in, got, want)
		}
	}
}
