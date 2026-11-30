package manager

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

// Docker is what the manager asks of the Docker adapter.
type Docker interface {
	Snapshot(ctx context.Context) (inventory.Snapshot, error)
	Containers(ctx context.Context) ([]inventory.Container, error)
	ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error)
	RemoveImage(ctx context.Context, id string) error
	RemoveVolume(ctx context.Context, name string) error
	RemoveContainer(ctx context.Context, id string, options docker.RemoveContainerOptions) error
	PruneBuildCache(ctx context.Context, options docker.PruneOptions) (deleted int, err error)
	PruneNetworks(ctx context.Context) error
}

type Deps struct {
	Docker   Docker
	Disk     func() (disk.Stat, error)
	Usage    *usage.Log
	Reporter report.Reporter
	Logger   *slog.Logger
	Now      func() time.Time
}

type Options struct {
	Config     config.Config
	Thresholds config.DiskThresholds
	PodStart   time.Time
	StatDir    string // the old cleaner's files live here
	StatePath  string
}

type Manager struct {
	config     config.Config
	thresholds config.DiskThresholds
	podStart   time.Time
	statDir    string
	statePath  string

	docker   Docker
	readDisk func() (disk.Stat, error)
	usage    *usage.Log
	reporter report.Reporter
	logger   *slog.Logger
	now      func() time.Time

	isWoken atomic.Bool

	isIdle bool
	// lastPass is when the pass that entered or renewed idle ended.
	// lastBelowEmergency is whether space was below emergency then, cleared by
	// any Tick that sees it recover, so each drop below emergency wakes idle
	// once.
	lastPass          time.Time
	wasBelowEmergency bool

	lastSweep     time.Time
	lastSaveTried time.Time

	totals map[report.Tier]report.Totals
}

func New(options Options, deps Deps) *Manager {
	return &Manager{
		config:     options.Config,
		thresholds: options.Thresholds,
		podStart:   options.PodStart,
		statDir:    options.StatDir,
		statePath:  options.StatePath,
		docker:     deps.Docker,
		readDisk:   deps.Disk,
		usage:      deps.Usage,
		reporter:   deps.Reporter,
		logger:     deps.Logger,
		now:        deps.Now,
		totals:     map[report.Tier]report.Totals{},
	}
}

func (manager *Manager) Wake() { manager.isWoken.Store(true) }

// diskStat reads the data root's filesystem. A failure is logged here, so
// callers only decide how to go on without the figures.
func (manager *Manager) diskStat() (disk.Stat, error) {
	stat, err := manager.readDisk()
	if err != nil {
		manager.logger.Error("cannot read free space", "error", err)
	}
	return stat, err
}

func (manager *Manager) Tick(ctx context.Context) {
	stat, err := manager.diskStat()
	if err != nil {
		return
	}
	defer manager.saveIfDue()
	if manager.config.MaxUnusedAge > 0 {
		if now := manager.now(); now.Sub(manager.lastSweep) >= manager.config.AgeSweepInterval {
			manager.sweep(ctx, now)
		}
	}
	pressure := policy.Assess(stat, manager.thresholds)
	if !pressure.IsBelowEmergency {
		manager.wasBelowEmergency = false
	}
	if !pressure.IsBelowMin {
		manager.isIdle = false
		return
	}
	if manager.isIdle && !manager.isRecheckDue(pressure) {
		return
	}

	wasWoken := manager.isWoken.Swap(false)
	result := manager.pass(ctx)
	switch result.outcome {
	case met:
		manager.isIdle = false
	case exhausted:
		if !manager.isIdle {
			manager.reporter.NothingLeft(report.NothingLeft{Disk: result.stat, Counts: policy.Protected(result.input)})
		}
		manager.isIdle = true
		manager.lastPass = manager.now()
		manager.wasBelowEmergency = result.pressure.IsBelowEmergency
	case failed, stopped:
		if wasWoken {
			manager.isWoken.Store(true)
		}
	}
}

// saveIfDue writes the state file when it has changed, at most once per
// Config.StateWriteInterval. A failed write waits for the next interval too.
func (manager *Manager) saveIfDue() {
	if !manager.usage.IsDirty() {
		return
	}
	now := manager.now()
	if now.Sub(manager.lastSaveTried) < manager.config.StateWriteInterval {
		return
	}
	manager.lastSaveTried = now
	manager.saveState()
}

func (manager *Manager) saveState() {
	if err := manager.usage.Save(manager.statePath, manager.podStart); err != nil {
		manager.logger.Error("cannot write the state file", "path", manager.statePath, "error", err)
	}
}

// recheckDue reports whether idle ends for one pass. A container that died
// or was removed may have freed an image or volume, but a build can end
// containers every second, so those wakes are spaced by
// Config.WakeRecheckInterval.
func (manager *Manager) isRecheckDue(pressure policy.Pressure) bool {
	sinceLastPass := manager.now().Sub(manager.lastPass)
	return (pressure.IsBelowEmergency && !manager.wasBelowEmergency) ||
		sinceLastPass >= manager.config.IdleRecheckInterval ||
		(manager.isWoken.Load() && sinceLastPass >= manager.config.WakeRecheckInterval)
}
