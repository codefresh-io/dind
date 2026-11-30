package policy

import (
	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

type Pressure struct {
	IsBelowMin            bool
	IsBelowEmergency      bool
	HasMetTarget          bool
	HasMetEmergencyTarget bool
	// PruneBytes and EmergencyPruneBytes are what a build-cache prune is to
	// free on the way to the normal and to the emergency target, 0 once that
	// target is met. They are the bytes missing to the target or, when only
	// inodes are missing, the bytes between the minimum and the target:
	// BuildKit cannot bound a prune by inodes, so the cache then goes in
	// steps of that size until the inodes are there.
	PruneBytes          int64
	EmergencyPruneBytes int64
}

func emergencyTarget(thresholds config.Thresholds) int64 {
	return thresholds.Emergency + (thresholds.Target - thresholds.Min)
}

func Assess(stat disk.Stat, thresholds config.DiskThresholds) Pressure {
	space := thresholds.Space
	pressure := Pressure{
		IsBelowMin:            stat.FreeBytes < space.Min,
		IsBelowEmergency:      stat.FreeBytes < space.Emergency,
		HasMetTarget:          stat.FreeBytes >= space.Target,
		HasMetEmergencyTarget: stat.FreeBytes >= emergencyTarget(space),
		PruneBytes:            max(space.Target-stat.FreeBytes, 0),
		EmergencyPruneBytes:   max(emergencyTarget(space)-stat.FreeBytes, 0),
	}
	if thresholds.HasInodes {
		inodes := thresholds.Inodes
		pressure.IsBelowMin = pressure.IsBelowMin || stat.FreeInodes < inodes.Min
		pressure.IsBelowEmergency = pressure.IsBelowEmergency || stat.FreeInodes < inodes.Emergency
		pressure.HasMetTarget = pressure.HasMetTarget && stat.FreeInodes >= inodes.Target
		pressure.HasMetEmergencyTarget = pressure.HasMetEmergencyTarget && stat.FreeInodes >= emergencyTarget(inodes)

		margin := space.Target - space.Min
		if !pressure.HasMetTarget && pressure.PruneBytes == 0 {
			pressure.PruneBytes = margin
		}
		if !pressure.HasMetEmergencyTarget && pressure.EmergencyPruneBytes == 0 {
			pressure.EmergencyPruneBytes = margin
		}
	}
	return pressure
}
