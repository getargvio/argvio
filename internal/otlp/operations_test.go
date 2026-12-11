package otlp

import "testing"

func TestLooksConcrete(t *testing.T) {
	for name, want := range map[string]bool{
		"GET /users/{id}":                     false,
		"textDocument/hover":                  false,
		"/pkg.v1.Service/Method":              false,
		"GET /v2/orders":                      false,
		"job.reindex":                         false,
		"GET /api/deadbeef":                   false, // a word, not an id
		"GET /users/42":                       true,
		"/orders:9001":                        true,
		"GET /files/3f2a9b1c4d5e6f708192a3b4": true,
		"DELETE /items/550e8400-e29b-41d4-a716-446655440000": true,
	} {
		if got := looksConcrete(name); got != want {
			t.Errorf("looksConcrete(%q) = %v, want %v", name, got, want)
		}
	}
}
