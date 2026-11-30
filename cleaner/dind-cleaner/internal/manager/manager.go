package manager

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

type Deps struct {
	Docker   docker.API
	Disk     func() (disk.Stat, error)
	Usage    *usage.Log
	Reporter report.Reporter
	Logger   *slog.Logger
	Now      func() time.Time
}

type Options struct {
	Config     config.Config
	Thresholds config.Thresholds
	PodStart   time.Time
	StatDir    string // the old cleaner's files live here
	StatePath  string // <StatDir>/cleaner/state.json
}

type Manager struct {
	o Options
	d Deps

	woken atomic.Bool

	idle bool
	// lastPass is when the pass that entered or renewed idle ended.
	// lastBelowEmergency is whether space was below emergency then, cleared by
	// any Tick that sees it recover, so each drop below emergency wakes idle
	// once.
	lastPass           time.Time
	lastBelowEmergency bool

	lastSweep     time.Time
	lastSaveTried time.Time

	totals map[int]report.Totals
}

func New(o Options, d Deps) *Manager {
	return &Manager{o: o, d: d, totals: map[int]report.Totals{}}
}

func (m *Manager) Wake() { m.woken.Store(true) }

func (m *Manager) Tick(ctx context.Context) {
	stat, err := m.d.Disk()
	if err != nil {
		m.d.Logger.Error("cannot read free space", "error", err)
		return
	}
	defer m.saveIfDue()
	if m.o.Config.MaxUnusedAge > 0 {
		if now := m.d.Now(); now.Sub(m.lastSweep) >= m.o.Config.AgeSweepInterval {
			m.sweep(ctx, now)
		}
	}
	p := policy.Assess(stat, m.o.Thresholds)
	if !p.BelowEmergency {
		m.lastBelowEmergency = false
	}
	if !p.BelowMin {
		m.idle = false
		return
	}
	if m.idle && !m.recheckDue(p) {
		return
	}

	woken := m.woken.Swap(false)
	res := m.pass(ctx)
	switch res.outcome {
	case met:
		m.idle = false
	case exhausted:
		if !m.idle {
			m.d.Reporter.NothingLeft(nothingLeft(res.stat, policy.Protected(res.input)))
		}
		m.idle = true
		m.lastPass = m.d.Now()
		m.lastBelowEmergency = res.pressure.BelowEmergency
	case failed, stopped:
		if woken {
			m.woken.Store(true)
		}
	}
}

// saveIfDue writes the state file when it has changed, at most once per
// Config.StateWriteInterval. A failed write waits for the next interval too.
func (m *Manager) saveIfDue() {
	if !m.d.Usage.Dirty() {
		return
	}
	now := m.d.Now()
	if now.Sub(m.lastSaveTried) < m.o.Config.StateWriteInterval {
		return
	}
	m.lastSaveTried = now
	m.saveState()
}

func (m *Manager) saveState() {
	if err := m.d.Usage.Save(m.o.StatePath, m.o.PodStart); err != nil {
		m.d.Logger.Error("cannot write the state file", "path", m.o.StatePath, "error", err)
	}
}

// recheckDue reports whether idle ends for one pass. A container that died
// or was removed may have freed an image or volume, but a build can end
// containers every second, so those wakes are spaced by
// Config.WakeRecheckInterval.
func (m *Manager) recheckDue(p policy.Pressure) bool {
	sinceLastPass := m.d.Now().Sub(m.lastPass)
	return (p.BelowEmergency && !m.lastBelowEmergency) ||
		sinceLastPass >= m.o.Config.IdleRecheckInterval ||
		(m.woken.Load() && sinceLastPass >= m.o.Config.WakeRecheckInterval)
}

func nothingLeft(stat disk.Stat, n policy.Counts) report.NothingLeft {
	return report.NothingLeft{
		Disk:            stat,
		ImagesInUse:     n.ImagesInUse,
		VolumesInUse:    n.VolumesInUse,
		BuildCacheInUse: n.BuildCacheInUse,
		Containers:      n.Containers,
		Pinned:          n.Pinned,
		ThisBuild:       n.ThisBuild,
	}
}
