package dns

import "testing"

func TestMatchWildcard(t *testing.T) {
	tests := []struct {
		pattern  string
		hostname string
		want     bool
	}{
		// Exact matches
		{"example.com", "example.com", true},
		{"example.com", "other.com", false},

		// Single wildcard (*)
		{"*.example.com", "foo.example.com", true},
		{"*.example.com", "bar.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "foo.bar.example.com", false}, // * only matches one label

		// Wildcard in middle
		{"api.*.internal", "api.foo.internal", true},
		{"api.*.internal", "api.bar.internal", true},
		{"api.*.internal", "web.foo.internal", false},

		// Double wildcard (**)
		{"**.example.com", "foo.example.com", true},
		{"**.example.com", "bar.foo.example.com", true},
		{"**.example.com", "a.b.c.example.com", true},
		{"**.example.com", "example.com", true},
		{"**.example.com", "other.com", false},

		// Multiple wildcards
		{"*.*.example.com", "a.b.example.com", true},
		{"*.*.example.com", "a.example.com", false},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.hostname, func(t *testing.T) {
			got := matchWildcard(tt.pattern, tt.hostname)
			if got != tt.want {
				t.Errorf("matchWildcard(%q, %q) = %v, want %v", tt.pattern, tt.hostname, got, tt.want)
			}
		})
	}
}
