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
	Enabled bool
	DryRun  bool

	Space  Levels
	Inodes Levels

	KeepImages  Patterns
	KeepVolumes Patterns

	MaxUnusedAge time.Duration

	CheckInterval       time.Duration
	IdleRecheckInterval time.Duration
	WakeRecheckInterval time.Duration
	AgeSweepInterval    time.Duration
	StateWriteInterval  time.Duration
	EventsRetryInterval time.Duration
	DockerTimeout       time.Duration
	ShutdownTimeout     time.Duration
}

var (
	positiveInteger = regexp.MustCompile(`^[1-9][0-9]*$`)
	wholeNumber     = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
)

var ignoredOldVariables = []string{
	"CLEAN_DOCKER", "CLEAN_PERIOD_SECONDS", "CLEAN_PERIOD_BUILDS", "IMAGE_RETAIN_PERIOD", "VOLUMES_RETAIN_PERIOD",
}

// Load reads the configuration from the environment. The notes say which
// values were not used as given and what was done with the old variables.
func Load(getenv func(string) string) (Config, []string) {
	l := loader{getenv: getenv}
	c := Config{
		DryRun:              l.dryRun(),
		KeepImages:          parsePatterns(getenv("CLEANER_KEEP_IMAGES")),
		KeepVolumes:         parsePatterns(getenv("CLEANER_KEEP_VOLUMES")),
		MaxUnusedAge:        l.maxUnusedAge(),
		CheckInterval:       l.seconds("CLEANER_CHECK_INTERVAL_SECONDS", 1),
		IdleRecheckInterval: l.seconds("CLEANER_IDLE_RECHECK_INTERVAL_SECONDS", 30),
		WakeRecheckInterval: l.seconds("CLEANER_WAKE_RECHECK_INTERVAL_SECONDS", 5),
		AgeSweepInterval:    l.seconds("CLEANER_AGE_SWEEP_INTERVAL_SECONDS", 3600),
		StateWriteInterval:  l.seconds("CLEANER_STATE_WRITE_INTERVAL_SECONDS", 10),
		EventsRetryInterval: l.seconds("CLEANER_EVENTS_RETRY_INTERVAL_SECONDS", 1),
		DockerTimeout:       l.seconds("CLEANER_DOCKER_TIMEOUT_SECONDS", 60),
		ShutdownTimeout:     l.seconds("CLEANER_SHUTDOWN_TIMEOUT_SECONDS", 20),
	}
	for _, pattern := range c.KeepImages {
		if isBareRepository(pattern) {
			l.notef("CLEANER_KEEP_IMAGES pattern %q has no tag, digest or *, so it matches no image; use %q to pin every tag", pattern, pattern+":*")
		}
	}
	c.Enabled = l.enabled()
	c.Space = l.levels(levelVars{
		resource:     "space",
		prefix:       "CLEANER_SPACE",
		oldThreshold: "DISK_USAGE_THRESHOLD",
	})
	c.Inodes = l.levels(levelVars{
		resource:     "inodes",
		prefix:       "CLEANER_INODES",
		oldThreshold: "INODES_USAGE_THRESHOLD",
		percentOnly:  true,
	})
	if note := l.oldVariablesNote(c); note != "" {
		l.notes = append(l.notes, note)
	}
	return c, l.notes
}

type loader struct {
	getenv func(string) string
	notes  []string
	// oldThresholds says what was done with DISK_USAGE_THRESHOLD and
	// INODES_USAGE_THRESHOLD, as decided where the levels are loaded.
	oldThresholds []string
	enabledSet    bool
}

func (l *loader) notef(format string, args ...any) {
	l.notes = append(l.notes, fmt.Sprintf(format, args...))
}

func (l *loader) levels(v levelVars) Levels {
	levels, notes, old := loadLevels(l.getenv, v)
	l.notes = append(l.notes, notes...)
	if old != "" {
		l.oldThresholds = append(l.oldThresholds, old)
	}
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
	switch strings.ToLower(strings.TrimSpace(l.getenv("CLEANER_DRY_RUN"))) {
	case "", "0", "false":
		return false
	}
	return true
}

func (l *loader) enabled() bool {
	value := l.getenv("CLEANER_ENABLED")
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0":
		l.enabledSet = true
		return false
	case "true", "1":
		l.enabledSet = true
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
		parts = append(parts, l.disableCleanerAgentPart(c.Enabled))
	}
	parts = append(parts, l.oldThresholds...)
	if len(parts) == 0 {
		return ""
	}
	return "old variables set: " + strings.Join(parts, "; ")
}

func (l *loader) disableCleanerAgentPart(enabled bool) string {
	switch {
	case l.enabledSet:
		return "DISABLE_CLEANER_AGENT ignored, CLEANER_ENABLED is set"
	case enabled:
		return "DISABLE_CLEANER_AGENT ignored, CLEAN_DOCKER is set"
	default:
		return "DISABLE_CLEANER_AGENT is set and CLEAN_DOCKER is not, so the cleaner is off as with the old cleaner; CLEANER_ENABLED=true turns it on"
	}
}
