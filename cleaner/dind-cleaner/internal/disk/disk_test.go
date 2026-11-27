package disk

import (
	"path/filepath"
	"testing"
)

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
