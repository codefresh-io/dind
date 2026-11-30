package policy

import (
	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

type Pressure struct {
	BelowMin           bool
	BelowEmergency     bool
	MetTarget          bool
	MetEmergencyTarget bool
	// PruneBytes and EmergencyPruneBytes are what a build-cache prune is to
	// free on the way to the normal and to the emergency target, 0 once that
	// target is met. They are the bytes missing to the target or, when only
	// inodes are missing, the bytes between the minimum and the target:
	// BuildKit cannot bound a prune by inodes, so the cache then goes in
	// steps of that size until the inodes are there.
	PruneBytes          int64
	EmergencyPruneBytes int64
}

func emergencyTarget(t config.Thresholds) int64 {
	return t.Emergency + (t.Target - t.Min)
}

func Assess(s disk.Stat, th config.DiskThresholds) Pressure {
	space := th.Space
	p := Pressure{
		BelowMin:            s.FreeBytes < space.Min,
		BelowEmergency:      s.FreeBytes < space.Emergency,
		MetTarget:           s.FreeBytes >= space.Target,
		MetEmergencyTarget:  s.FreeBytes >= emergencyTarget(space),
		PruneBytes:          max(space.Target-s.FreeBytes, 0),
		EmergencyPruneBytes: max(emergencyTarget(space)-s.FreeBytes, 0),
	}
	if th.InodesActive {
		inodes := th.Inodes
		p.BelowMin = p.BelowMin || s.FreeInodes < inodes.Min
		p.BelowEmergency = p.BelowEmergency || s.FreeInodes < inodes.Emergency
		p.MetTarget = p.MetTarget && s.FreeInodes >= inodes.Target
		p.MetEmergencyTarget = p.MetEmergencyTarget && s.FreeInodes >= emergencyTarget(inodes)

		margin := space.Target - space.Min
		if !p.MetTarget && p.PruneBytes == 0 {
			p.PruneBytes = margin
		}
		if !p.MetEmergencyTarget && p.EmergencyPruneBytes == 0 {
			p.EmergencyPruneBytes = margin
		}
	}
	return p
}
