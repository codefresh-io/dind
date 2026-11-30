package policy

import (
	"testing"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

func TestAssess(t *testing.T) {
	space := config.Thresholds{Min: 200, Target: 250, Emergency: 100}
	bytesOnly := config.DiskThresholds{Space: space}
	withInodes := config.DiskThresholds{Space: space, Inodes: config.Thresholds{Min: 200, Target: 250, Emergency: 100}, HasInodes: true}
	stat := func(freeBytes, freeInodes int64) disk.Stat {
		return disk.Stat{TotalBytes: 1000, FreeBytes: freeBytes, TotalInodes: 1000, FreeInodes: freeInodes}
	}
	cases := []struct {
		name       string
		stat       disk.Stat
		thresholds config.DiskThresholds
		want       Pressure
	}{
		{
			name:       "free 300",
			stat:       stat(300, 1000),
			thresholds: bytesOnly,
			want:       Pressure{HasMetTarget: true, HasMetEmergencyTarget: true},
		},
		{
			name:       "free 250 meets the target",
			stat:       stat(250, 1000),
			thresholds: bytesOnly,
			want:       Pressure{HasMetTarget: true, HasMetEmergencyTarget: true},
		},
		{
			name:       "free 220",
			stat:       stat(220, 1000),
			thresholds: bytesOnly,
			want:       Pressure{HasMetEmergencyTarget: true, PruneBytes: 30},
		},
		{
			name:       "free 200 is not below min",
			stat:       stat(200, 1000),
			thresholds: bytesOnly,
			want:       Pressure{HasMetEmergencyTarget: true, PruneBytes: 50},
		},
		{
			name:       "free 150",
			stat:       stat(150, 1000),
			thresholds: bytesOnly,
			want:       Pressure{IsBelowMin: true, HasMetEmergencyTarget: true, PruneBytes: 100},
		},
		{
			name:       "free 90",
			stat:       stat(90, 1000),
			thresholds: bytesOnly,
			want:       Pressure{IsBelowMin: true, IsBelowEmergency: true, PruneBytes: 160, EmergencyPruneBytes: 60},
		},
		{
			name:       "only inodes below min: a prune frees the byte margin",
			stat:       stat(300, 150),
			thresholds: withInodes,
			want:       Pressure{IsBelowMin: true, HasMetEmergencyTarget: true, PruneBytes: 50},
		},
		{
			name:       "only inodes below emergency: a prune frees the byte margin",
			stat:       stat(300, 90),
			thresholds: withInodes,
			want:       Pressure{IsBelowMin: true, IsBelowEmergency: true, PruneBytes: 50, EmergencyPruneBytes: 50},
		},
		{
			name:       "bytes and inodes below target: a prune frees the missing bytes",
			stat:       stat(220, 150),
			thresholds: withInodes,
			want:       Pressure{IsBelowMin: true, HasMetEmergencyTarget: true, PruneBytes: 30},
		},
		{
			name:       "inodes at the target",
			stat:       stat(300, 250),
			thresholds: withInodes,
			want:       Pressure{HasMetTarget: true, HasMetEmergencyTarget: true},
		},
		{
			name:       "inodes ignored when inactive",
			stat:       stat(300, 0),
			thresholds: bytesOnly,
			want:       Pressure{HasMetTarget: true, HasMetEmergencyTarget: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Assess(tc.stat, tc.thresholds); got != tc.want {
				t.Errorf("Assess = %+v, want %+v", got, tc.want)
			}
		})
	}
}
