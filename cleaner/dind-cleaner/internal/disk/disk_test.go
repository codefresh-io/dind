package disk

import (
	"path/filepath"
	"testing"
)

func TestRootReserve(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stat       Stat
		want       int64
		isMeasured bool
	}{
		{"space available", Stat{TotalBytes: 1000, FreeBytes: 100, ReservedBytes: 50}, 50, true},
		{"space available, no reserve", Stat{TotalBytes: 1000, FreeBytes: 100}, 0, true},
		{"filled into the reserve", Stat{TotalBytes: 1000, ReservedBytes: 10}, 50, false},
		{"full", Stat{TotalBytes: 1000}, 50, false},
		{"filled into a reserve larger than the default", Stat{TotalBytes: 1000, ReservedBytes: 80}, 80, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, isMeasured := tc.stat.RootReserve()
			if got != tc.want || isMeasured != tc.isMeasured {
				t.Errorf("RootReserve() = %d, %t; want %d, %t", got, isMeasured, tc.want, tc.isMeasured)
			}
		})
	}
}

func TestRead(t *testing.T) {
	s, err := Read(t.TempDir())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if s.TotalBytes <= 0 {
		t.Errorf("TotalBytes = %d, want > 0", s.TotalBytes)
	}
	if s.FreeBytes < 0 || s.FreeBytes > s.TotalBytes {
		t.Errorf("FreeBytes = %d, want within [0, %d]", s.FreeBytes, s.TotalBytes)
	}
	if s.ReservedBytes < 0 {
		t.Errorf("ReservedBytes = %d, want >= 0", s.ReservedBytes)
	}
	if s.FreeBytes+s.ReservedBytes > s.TotalBytes {
		t.Errorf("FreeBytes %d + ReservedBytes %d exceeds TotalBytes %d", s.FreeBytes, s.ReservedBytes, s.TotalBytes)
	}

	if _, err := Read(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("Read of a missing path: err = nil, want error")
	}
}
