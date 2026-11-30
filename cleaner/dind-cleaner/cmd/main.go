/*
Copyright 2018 The Codefresh Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/daemonconfig"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/docker"
	"github.com/codefresh-io/dind-cleaner/internal/manager"
	"github.com/codefresh-io/dind-cleaner/internal/report"
	"github.com/codefresh-io/dind-cleaner/internal/tracker"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

const usageText = `Usage: dind-cleaner <command> [options]

Commands:
  daemon-config --input <file> --output <file> --data-root <dir>
      Write the effective dockerd config, with the BuildKit GC backstop.
  run --data-root <dir> --stat-dir <dir> --pod-start <unix seconds>
      Run the cleaner until SIGTERM or SIGINT. --pod-start is required.
`

func main() {
	os.Exit(dispatch(os.Args[1:], os.Getenv, os.Stdout))
}

func dispatch(args []string, getenv func(string) string, stdout io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageText)
		return 2
	}
	logger := slog.New(slog.NewTextHandler(stdout, nil)).With("component", "dind-cleaner")
	switch args[0] {
	case "daemon-config":
		return daemonConfigCommand(args[1:], getenv, stdout, logger)
	case "run":
		return runCommand(args[1:], getenv, stdout, logger)
	default:
		fmt.Fprintf(stdout, "unknown command %q\n\n%s", args[0], usageText)
		return 2
	}
}

func newFlags(name string, stdout io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stdout)
	fs.Usage = func() { fmt.Fprint(stdout, usageText) }
	return fs
}

func dataRootFlag(fs *flag.FlagSet, getenv func(string) string) *string {
	def := getenv("DOCKERD_DATA_ROOT")
	if def == "" {
		def = "/var/lib/docker"
	}
	return fs.String("data-root", def, "Docker data root")
}

func logNotes(logger *slog.Logger, notes []string) {
	for _, note := range notes {
		logger.Info(note)
	}
}

func daemonConfigCommand(args []string, getenv func(string) string, stdout io.Writer, logger *slog.Logger) int {
	fs := newFlags("daemon-config", stdout)
	input := fs.String("input", "/etc/docker/daemon.json", "daemon.json to read")
	output := fs.String("output", "", "effective daemon.json to write")
	dataRoot := dataRootFlag(fs, getenv)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *output == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}

	cfg, notes := config.Load(getenv)
	logNotes(logger, notes)
	if !cfg.Enabled {
		logger.Info("cleaner is disabled; no effective daemon.json written")
		return 0
	}
	s, err := disk.Read(*dataRoot)
	if err != nil {
		logger.Error("cannot read the data root", "error", err)
		return 1
	}
	th, notes := cfg.Resolve(s.TotalBytes, s.TotalInodes)
	logNotes(logger, notes)
	in, err := os.ReadFile(*input)
	if err != nil {
		logger.Error("cannot read daemon.json", "error", err)
		return 1
	}
	reserve, isMeasured := s.RootReserve()
	if !isMeasured {
		logger.Warn("the data root has no available space, so its root reserve cannot be measured; the BuildKit GC backstop assumes at least 5% of the size",
			"reserve_bytes", reserve)
	}
	out, gc, err := daemonconfig.Generate(in, th, s.TotalBytes, reserve)
	if err != nil {
		logger.Error("cannot generate daemon.json", "input", *input, "error", err)
		return 1
	}
	// Only the added section is logged: the rest of daemon.json may hold
	// credentials.
	if cfg.DryRun {
		if gc == nil {
			logger.Info("dry run: the customer's GC rules stay in effect; no effective daemon.json written")
		} else {
			logger.Info("dry run: would add the BuildKit GC backstop; no effective daemon.json written", "builder_gc", string(gc))
		}
		return 0
	}
	if err := os.WriteFile(*output, out, 0o644); err != nil {
		logger.Error("cannot write daemon.json", "error", err)
		return 1
	}
	if gc == nil {
		logger.Info("the customer's GC rules are in effect", "output", *output)
	} else {
		logger.Info("BuildKit GC backstop added", "output", *output, "builder_gc", string(gc))
	}
	return 0
}

func runCommand(args []string, getenv func(string) string, stdout io.Writer, logger *slog.Logger) int {
	fs := newFlags("run", stdout)
	dataRoot := dataRootFlag(fs, getenv)
	statDir := fs.String("stat-dir", getenv("DIND_VOLUME_STAT_DIR"), "stat directory (default <data-root>/dind-volume)")
	podStartArg := fs.String("pod-start", "", "pod start time in unix seconds (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	if *statDir == "" {
		*statDir = filepath.Join(*dataRoot, "dind-volume")
	}

	cfg, notes := config.Load(getenv)
	logNotes(logger, notes)
	if !cfg.Enabled {
		logger.Info("cleaner is disabled")
		return 0
	}
	podStart, err := parsePodStart(*podStartArg)
	if err != nil {
		fmt.Fprintf(stdout, "%v\n\n%s", err, usageText)
		return 2
	}

	readDisk := func() (disk.Stat, error) { return disk.Read(*dataRoot) }
	s, err := readDisk()
	if err != nil {
		logger.Error("cannot read the data root", "error", err)
		return 1
	}
	th, notes := cfg.Resolve(s.TotalBytes, s.TotalInodes)
	logNotes(logger, notes)
	statePath := filepath.Join(*statDir, "cleaner", "state.json")
	usageLog, meta := loadUsage(statePath, logger)
	client, err := docker.NewClient(cfg.DockerTimeout)
	if err != nil {
		logger.Error("cannot create the Docker client", "error", err)
		return 1
	}

	m := manager.New(manager.Options{
		Config:     cfg,
		Thresholds: th,
		PodStart:   podStart,
		StatDir:    *statDir,
		StatePath:  statePath,
	}, manager.Deps{
		Docker:   client,
		Disk:     readDisk,
		Usage:    usageLog,
		Reporter: report.NewLog(logger),
		Logger:   logger,
		Now:      time.Now,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	covered := podStart
	if meta.SamePod(podStart) {
		covered = meta.Written
	}
	track := func(ready func()) {
		tracker.New(tracker.Options{
			PodStart:      podStart,
			Covered:       covered,
			RetryInterval: cfg.EventsRetryInterval,
			Ready:         ready,
			Wake:          m.Wake,
		}, tracker.Deps{
			Source:   client,
			Resolver: client,
			Usage:    usageLog,
			Logger:   logger,
			Now:      time.Now,
		}).Run(ctx)
	}
	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()
	if err := serve(ctx, m, track, meta, ticker.C, cfg.ShutdownTimeout); err != nil {
		logger.Error("startup failed", "error", err)
		return 1
	}
	return 0
}

// loadUsage returns the usage log from the state file, or an empty one when
// the file cannot be used.
func loadUsage(statePath string, logger *slog.Logger) (*usage.Log, usage.Meta) {
	usageLog, meta, err := usage.Load(statePath, time.Now())
	if err != nil {
		logger.Error("cannot load the usage log; starting empty", "error", err)
		return usage.New(), usage.Meta{}
	}
	return usageLog, meta
}

type lifecycle interface {
	Startup(ctx context.Context, meta usage.Meta) error
	Tick(ctx context.Context)
	Shutdown(ctx context.Context)
}

// serve starts the tracker and runs the startup routine only once the
// tracker's catch-up is complete, so the startup sweep and every pass see the
// uses made in this pod before the cleaner started. ctx ends on termination,
// which abandons a removal in flight; the shutdown routine then runs under
// its own deadline, so that removal cannot use the deadline up. The returned
// error is a startup failure, after which nothing else runs.
func serve(ctx context.Context, m lifecycle, track func(ready func()), meta usage.Meta, ticks <-chan time.Time, shutdownTimeout time.Duration) error {
	ready := make(chan struct{})
	go track(func() { close(ready) })
	select {
	case <-ready:
		if err := m.Startup(ctx, meta); err != nil && ctx.Err() == nil {
			return err
		}
		for ctx.Err() == nil {
			m.Tick(ctx)
			select {
			case <-ctx.Done():
			case <-ticks:
			}
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	m.Shutdown(shutdownCtx)
	return nil
}

func parsePodStart(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, errors.New("--pod-start is required: the pod start time in unix seconds")
	}
	secs, err := strconv.ParseInt(value, 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}, fmt.Errorf("--pod-start %q is not a positive whole number of unix seconds", value)
	}
	return time.Unix(secs, 0), nil
}
