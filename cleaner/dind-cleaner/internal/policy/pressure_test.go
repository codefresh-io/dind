package policy

import (
	"testing"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

func TestAssess(t *testing.T) {
	space := config.Thresholds{Min: 200, Target: 250, Emergency: 100}
	bytesOnly := config.DiskThresholds{Space: space}
	withInodes := config.DiskThresholds{Space: space, Inodes: config.Thresholds{Min: 200, Target: 250, Emergency: 100}, InodesActive: true}
	stat := func(freeBytes, freeInodes int64) disk.Stat {
		return disk.Stat{TotalBytes: 1000, FreeBytes: freeBytes, TotalInodes: 1000, FreeInodes: freeInodes}
	}
	cases := []struct {
		name string
		s    disk.Stat
		th   config.DiskThresholds
		want Pressure
	}{
		{
			name: "free 300",
			s:    stat(300, 1000),
			th:   bytesOnly,
			want: Pressure{MetTarget: true, MetEmergencyTarget: true},
		},
		{
			name: "free 250 meets the target",
			s:    stat(250, 1000),
			th:   bytesOnly,
			want: Pressure{MetTarget: true, MetEmergencyTarget: true},
		},
		{
			name: "free 220",
			s:    stat(220, 1000),
			th:   bytesOnly,
			want: Pressure{MetEmergencyTarget: true, PruneBytes: 30},
		},
		{
			name: "free 200 is not below min",
			s:    stat(200, 1000),
			th:   bytesOnly,
			want: Pressure{MetEmergencyTarget: true, PruneBytes: 50},
		},
		{
			name: "free 150",
			s:    stat(150, 1000),
			th:   bytesOnly,
			want: Pressure{BelowMin: true, MetEmergencyTarget: true, PruneBytes: 100},
		},
		{
			name: "free 90",
			s:    stat(90, 1000),
			th:   bytesOnly,
			want: Pressure{BelowMin: true, BelowEmergency: true, PruneBytes: 160, EmergencyPruneBytes: 60},
		},
		{
			name: "only inodes below min: a prune frees the byte margin",
			s:    stat(300, 150),
			th:   withInodes,
			want: Pressure{BelowMin: true, MetEmergencyTarget: true, PruneBytes: 50},
		},
		{
			name: "only inodes below emergency: a prune frees the byte margin",
			s:    stat(300, 90),
			th:   withInodes,
			want: Pressure{BelowMin: true, BelowEmergency: true, PruneBytes: 50, EmergencyPruneBytes: 50},
		},
		{
			name: "bytes and inodes below target: a prune frees the missing bytes",
			s:    stat(220, 150),
			th:   withInodes,
			want: Pressure{BelowMin: true, MetEmergencyTarget: true, PruneBytes: 30},
		},
		{
			name: "inodes at the target",
			s:    stat(300, 250),
			th:   withInodes,
			want: Pressure{MetTarget: true, MetEmergencyTarget: true},
		},
		{
			name: "inodes ignored when inactive",
			s:    stat(300, 0),
			th:   bytesOnly,
			want: Pressure{MetTarget: true, MetEmergencyTarget: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Assess(tc.s, tc.th); got != tc.want {
				t.Errorf("Assess = %+v, want %+v", got, tc.want)
			}
		})
	}
}
