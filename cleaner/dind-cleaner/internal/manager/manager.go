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

	woken   atomic.Bool
	stopped atomic.Bool

	idle bool
	// lastPass is the pass that entered or renewed idle. lastBelowEmergency is
	// whether space was below emergency then, cleared by any Tick that sees it
	// recover, so each drop below emergency wakes idle once.
	lastPass           time.Time
	lastBelowEmergency bool

	lastSweep     time.Time
	lastSaveTried time.Time

	totals map[int]report.Totals
}

func New(o Options, d Deps) *Manager {
	return &Manager{o: o, d: d, totals: map[int]report.Totals{}}
}

// Wake tells the manager that an event may have created candidates.
func (m *Manager) Wake() { m.woken.Store(true) }

// Stop makes passes and sweeps return before their next removal.
func (m *Manager) Stop() { m.stopped.Store(true) }

// Tick is one loop iteration, called every Config.CheckInterval.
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
	now := m.d.Now()
	if m.idle && !m.recheckDue(p, now) {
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
		m.lastPass = now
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

func (m *Manager) recheckDue(p policy.Pressure, now time.Time) bool {
	return m.woken.Load() ||
		(p.BelowEmergency && !m.lastBelowEmergency) ||
		now.Sub(m.lastPass) >= m.o.Config.IdleRecheckInterval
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
