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
	"sync"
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
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout))
}

func run(args []string, getenv func(string) string, stdout io.Writer) int {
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

func logConfigNotes(logger *slog.Logger, cfg config.Config) {
	for _, note := range cfg.Notes {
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

	cfg := config.Load(getenv)
	logConfigNotes(logger, cfg)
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
	for _, note := range notes {
		logger.Info(note)
	}
	in, err := os.ReadFile(*input)
	if err != nil {
		logger.Error("cannot read daemon.json", "error", err)
		return 1
	}
	out, gc, err := daemonconfig.Generate(in, th, s.TotalBytes, s.ReservedBytes)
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

	cfg := config.Load(getenv)
	logConfigNotes(logger, cfg)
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
	for _, note := range notes {
		logger.Info(note)
	}
	statePath := filepath.Join(*statDir, "cleaner", "state.json")
	log, meta, err := usage.Load(statePath, time.Now())
	if err != nil {
		logger.Error("cannot load the usage log; starting empty", "error", err)
	}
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
		Usage:    log,
		Reporter: report.NewLog(logger),
		Logger:   logger,
		Now:      time.Now,
	})

	hard, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Only serve calls Startup, Tick and Shutdown, so they never overlap: the
	// signal goroutine just stops the manager, arms the deadline and lets
	// serve leave after the current step.
	term := make(chan struct{})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
		case <-hard.Done():
			return
		}
		m.Stop()
		time.AfterFunc(cfg.ShutdownTimeout, cancel)
		close(term)
	}()

	covered := podStart
	if meta.SamePod(podStart) {
		covered = meta.Written
	}
	track := func(ready func()) {
		tracker.Run(hard, client, log, client, tracker.Options{
			PodStart: podStart,
			Covered:  covered,
			Retry:    cfg.EventsRetryInterval,
			Now:      time.Now,
			Ready:    ready,
			Wake:     m.Wake,
			Logger:   logger,
		})
	}
	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()
	return serve(hard, m, track, meta, term, ticker.C, logger)
}

type lifecycle interface {
	Startup(ctx context.Context, meta usage.Meta) error
	Tick(ctx context.Context)
	Shutdown(ctx context.Context)
}

// serve starts the tracker and runs the startup routine only once the
// tracker's catch-up is complete, so the startup sweep and every pass see the
// uses made in this pod before the cleaner started. Termination at any point
// runs the shutdown routine.
func serve(ctx context.Context, m lifecycle, track func(ready func()), meta usage.Meta, term <-chan struct{}, ticks <-chan time.Time, logger *slog.Logger) int {
	ready := make(chan struct{})
	var once sync.Once
	go track(func() { once.Do(func() { close(ready) }) })
	select {
	case <-ready:
	case <-term:
		m.Shutdown(ctx)
		return 0
	}

	if err := m.Startup(ctx, meta); err != nil {
		logger.Error("startup failed", "error", err)
		return 1
	}
	for {
		select {
		case <-term:
			m.Shutdown(ctx)
			return 0
		default:
		}
		m.Tick(ctx)
		select {
		case <-term:
		case <-ticks:
		}
	}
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
