package config

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Enabled, DryRun         bool
	Space, Inodes           Levels
	KeepImages, KeepVolumes Patterns
	MaxUnusedAge            time.Duration
	CheckInterval, IdleRecheckInterval, AgeSweepInterval, StateWriteInterval,
	EventsRetryInterval, DockerTimeout, ShutdownTimeout time.Duration
	Notes []string
}

var (
	positiveInteger = regexp.MustCompile(`^[1-9][0-9]*$`)
	wholeNumber     = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

var ignoredOldVariables = []string{
	"CLEAN_DOCKER", "CLEAN_PERIOD_SECONDS", "CLEAN_PERIOD_BUILDS", "IMAGE_RETAIN_PERIOD", "VOLUMES_RETAIN_PERIOD",
}

func Load(getenv func(string) string) Config {
	l := loader{getenv: getenv}
	c := Config{
		DryRun:              l.dryRun(),
		KeepImages:          parsePatterns(getenv("CLEANER_KEEP_IMAGES")),
		KeepVolumes:         parsePatterns(getenv("CLEANER_KEEP_VOLUMES")),
		MaxUnusedAge:        l.maxUnusedAge(),
		CheckInterval:       l.seconds("CLEANER_CHECK_INTERVAL_SECONDS", 1),
		IdleRecheckInterval: l.seconds("CLEANER_IDLE_RECHECK_INTERVAL_SECONDS", 30),
		AgeSweepInterval:    l.seconds("CLEANER_AGE_SWEEP_INTERVAL_SECONDS", 3600),
		StateWriteInterval:  l.seconds("CLEANER_STATE_WRITE_INTERVAL_SECONDS", 10),
		EventsRetryInterval: l.seconds("CLEANER_EVENTS_RETRY_INTERVAL_SECONDS", 1),
		DockerTimeout:       l.seconds("CLEANER_DOCKER_TIMEOUT_SECONDS", 60),
		ShutdownTimeout:     l.seconds("CLEANER_SHUTDOWN_TIMEOUT_SECONDS", 20),
	}
	c.Enabled = l.enabled()
	c.Space = l.levels(levelVars{"space", "CLEANER_SPACE", "DISK_USAGE_THRESHOLD", false})
	c.Inodes = l.levels(levelVars{"inodes", "CLEANER_INODES", "INODES_USAGE_THRESHOLD", true})
	if note := l.oldVariablesNote(c); note != "" {
		l.notes = append(l.notes, note)
	}
	c.Notes = l.notes
	return c
}

type loader struct {
	getenv func(string) string
	notes  []string
}

func (l *loader) notef(format string, args ...any) {
	l.notes = append(l.notes, fmt.Sprintf(format, args...))
}

func (l *loader) levels(v levelVars) Levels {
	levels, notes := loadLevels(l.getenv, v)
	l.notes = append(l.notes, notes...)
	return levels
}

func (l *loader) seconds(name string, def int64) time.Duration {
	value := l.getenv(name)
	if value == "" {
		return time.Duration(def) * time.Second
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if !positiveInteger.MatchString(value) || err != nil || n > math.MaxInt64/int64(time.Second) {
		l.notef("%s=%q is not a positive whole number of seconds; using %d", name, value, def)
		return time.Duration(def) * time.Second
	}
	return time.Duration(n) * time.Second
}

func (l *loader) maxUnusedAge() time.Duration {
	const name = "CLEANER_MAX_UNUSED_AGE_HOURS"
	value := l.getenv(name)
	if value == "" {
		return 0
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if !wholeNumber.MatchString(value) || err != nil || n > math.MaxInt64/int64(time.Hour) {
		l.notef("%s=%q is not a whole number of hours; the age limit stays off", name, value)
		return 0
	}
	return time.Duration(n) * time.Hour
}

func (l *loader) dryRun() bool {
	value := l.getenv("CLEANER_DRY_RUN")
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes":
		return true
	case "", "0", "false":
	default:
		l.notef("CLEANER_DRY_RUN=%q is not recognized; dry run is off", value)
	}
	return false
}

func (l *loader) enabled() bool {
	value := l.getenv("CLEANER_ENABLED")
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0":
		return false
	case "true", "1":
		return true
	case "":
	default:
		l.notef("CLEANER_ENABLED=%q is not recognized; falling back to the old variables", value)
	}
	return l.getenv("DISABLE_CLEANER_AGENT") == "" || l.getenv("CLEAN_DOCKER") != ""
}

func (l *loader) oldVariablesNote(c Config) string {
	var ignored []string
	for _, name := range ignoredOldVariables {
		if l.getenv(name) != "" {
			ignored = append(ignored, name)
		}
	}
	var parts []string
	if len(ignored) > 0 {
		parts = append(parts, strings.Join(ignored, ", ")+" ignored")
	}
	if l.getenv("DISABLE_CLEANER_AGENT") != "" {
		parts = append(parts, "DISABLE_CLEANER_AGENT is only a fallback for CLEANER_ENABLED")
	}
	parts = append(parts,
		l.oldThresholdPart("DISK_USAGE_THRESHOLD", "CLEANER_SPACE_MIN_FREE", c.Space),
		l.oldThresholdPart("INODES_USAGE_THRESHOLD", "CLEANER_INODES_MIN_FREE", c.Inodes))
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return "old variables set: " + strings.Join(kept, "; ")
}

func (l *loader) oldThresholdPart(name, minFree string, levels Levels) string {
	value := l.getenv(name)
	if value == "" {
		return ""
	}
	if l.getenv(minFree) != "" {
		return fmt.Sprintf("%s=%s ignored, %s is set", name, value, minFree)
	}
	if _, ok := deriveFromOldThreshold(value); !ok {
		return fmt.Sprintf("%s=%s ignored, it is not strictly between 0 and 1", name, value)
	}
	return fmt.Sprintf("%s=%s used: min %s, target %s, emergency %s", name, value, levels.Min, levels.Target, levels.Emergency)
}
