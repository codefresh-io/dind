package config

import "testing"

func TestIsBareRepository(t *testing.T) {
	for pattern, want := range map[string]bool{
		"codefresh/fs-ops":         true,
		"alpine":                   true,
		"registry:5000/app":        true,
		"alpine:3.20":              false,
		"registry:5000/app:1":      false,
		"alpine@sha256:ab":         false,
		"quay.io/codefresh/*":      false,
		"*":                        false,
		"quay.io/*/fs-ops":         false,
		"quay.io/codefresh/fs-ops": true,
	} {
		if got := isBareRepository(pattern); got != want {
			t.Errorf("isBareRepository(%q) = %t, want %t", pattern, got, want)
		}
	}
}

func TestPatterns(t *testing.T) {
	tests := []struct {
		name     string
		patterns Patterns
		names    []string
		want     bool
	}{
		{"prefix wildcard matches", Patterns{"alpine:*"}, []string{"alpine:3.20"}, true},
		{"prefix wildcard needs the full name", Patterns{"alpine:*"}, []string{"docker.io/library/alpine:3.20"}, false},
		{"star crosses slash", Patterns{"*"}, []string{"quay.io/codefresh/fs-ops:1.2"}, true},
		{"any name matches", Patterns{"quay.io/codefresh/*"}, []string{"x", "quay.io/codefresh/pikolo@sha256:ab"}, true},
		{"case sensitive", Patterns{"Alpine:*"}, []string{"alpine:3.20"}, false},
		{"only star is special", Patterns{"a?c", "a[b]c"}, []string{"abc"}, false},
		{"question mark is literal", Patterns{"a?c"}, []string{"a?c"}, true},
		{"no patterns", Patterns{}, []string{"anything"}, false},
		{"middle wildcard", Patterns{"a*c*e"}, []string{"abcde"}, true},
		{"middle wildcard needs order", Patterns{"a*c*e"}, []string{"aecdb"}, false},
		{"no names", Patterns{"*"}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.patterns.Match(tt.names...); got != tt.want {
				t.Fatalf("Match(%q) = %v, want %v", tt.names, got, tt.want)
			}
		})
	}
}
