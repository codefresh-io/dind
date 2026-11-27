package policy

import (
	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

type Pressure struct {
	BelowMin, BelowEmergency      bool
	MetTarget, MetEmergencyTarget bool
	ShortBytes                    int64 // bytes missing to the normal target, 0 if none
	ShortBytesEmergency           int64 // bytes missing to the emergency target
}

func emergencyTarget(t config.Triple) int64 {
	return t.Emergency + (t.Target - t.Min)
}

func Assess(s disk.Stat, th config.Thresholds) Pressure {
	space := th.Space
	p := Pressure{
		BelowMin:            s.FreeBytes < space.Min,
		BelowEmergency:      s.FreeBytes < space.Emergency,
		MetTarget:           s.FreeBytes >= space.Target,
		MetEmergencyTarget:  s.FreeBytes >= emergencyTarget(space),
		ShortBytes:          max(space.Target-s.FreeBytes, 0),
		ShortBytesEmergency: max(emergencyTarget(space)-s.FreeBytes, 0),
	}
	if th.InodesActive {
		inodes := th.Inodes
		p.BelowMin = p.BelowMin || s.FreeInodes < inodes.Min
		p.BelowEmergency = p.BelowEmergency || s.FreeInodes < inodes.Emergency
		p.MetTarget = p.MetTarget && s.FreeInodes >= inodes.Target
		p.MetEmergencyTarget = p.MetEmergencyTarget && s.FreeInodes >= emergencyTarget(inodes)
	}
	return p
}
