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
	IsEnabled bool
	IsDryRun  bool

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
	loader := envLoader{getenv: getenv}
	config := Config{
		IsDryRun:            loader.isDryRun(),
		KeepImages:          parsePatterns(getenv("CLEANER_KEEP_IMAGES")),
		KeepVolumes:         parsePatterns(getenv("CLEANER_KEEP_VOLUMES")),
		MaxUnusedAge:        loader.maxUnusedAge(),
		CheckInterval:       loader.seconds("CLEANER_CHECK_INTERVAL_SECONDS", 1),
		IdleRecheckInterval: loader.seconds("CLEANER_IDLE_RECHECK_INTERVAL_SECONDS", 30),
		WakeRecheckInterval: loader.seconds("CLEANER_WAKE_RECHECK_INTERVAL_SECONDS", 5),
		AgeSweepInterval:    loader.seconds("CLEANER_AGE_SWEEP_INTERVAL_SECONDS", 3600),
		StateWriteInterval:  loader.seconds("CLEANER_STATE_WRITE_INTERVAL_SECONDS", 10),
		EventsRetryInterval: loader.seconds("CLEANER_EVENTS_RETRY_INTERVAL_SECONDS", 1),
		DockerTimeout:       loader.seconds("CLEANER_DOCKER_TIMEOUT_SECONDS", 60),
		ShutdownTimeout:     loader.seconds("CLEANER_SHUTDOWN_TIMEOUT_SECONDS", 20),
	}
	for _, pattern := range config.KeepImages {
		if isBareRepository(pattern) {
			loader.notef("CLEANER_KEEP_IMAGES pattern %q has no tag, digest or *, so it matches no image; use %q to pin every tag", pattern, pattern+":*")
		}
	}
	config.IsEnabled = loader.isEnabled()
	config.Space = loader.levels(levelVars{
		resource:     "space",
		prefix:       "CLEANER_SPACE",
		oldThreshold: "DISK_USAGE_THRESHOLD",
	})
	config.Inodes = loader.levels(levelVars{
		resource:      "inodes",
		prefix:        "CLEANER_INODES",
		oldThreshold:  "INODES_USAGE_THRESHOLD",
		isPercentOnly: true,
	})
	if note := loader.oldVariablesNote(config); note != "" {
		loader.notes = append(loader.notes, note)
	}
	return config, loader.notes
}

type envLoader struct {
	getenv func(string) string
	notes  []string
	// oldThresholds says what was done with DISK_USAGE_THRESHOLD and
	// INODES_USAGE_THRESHOLD, as decided where the levels are loaded.
	oldThresholds []string
	isEnabledSet  bool
}

func (loader *envLoader) notef(format string, args ...any) {
	loader.notes = append(loader.notes, fmt.Sprintf(format, args...))
}

func (loader *envLoader) levels(vars levelVars) Levels {
	levels, notes, old := loadLevels(loader.getenv, vars)
	loader.notes = append(loader.notes, notes...)
	if old != "" {
		loader.oldThresholds = append(loader.oldThresholds, old)
	}
	return levels
}

func (loader *envLoader) seconds(name string, defaultSeconds int64) time.Duration {
	value := loader.getenv(name)
	if value == "" {
		return time.Duration(defaultSeconds) * time.Second
	}
	seconds, err := strconv.ParseInt(value, 10, 64)
	if !positiveInteger.MatchString(value) || err != nil || seconds > math.MaxInt64/int64(time.Second) {
		loader.notef("%s=%q is not a positive whole number of seconds; using %d", name, value, defaultSeconds)
		return time.Duration(defaultSeconds) * time.Second
	}
	return time.Duration(seconds) * time.Second
}

func (loader *envLoader) maxUnusedAge() time.Duration {
	const name = "CLEANER_MAX_UNUSED_AGE_HOURS"
	value := loader.getenv(name)
	if value == "" {
		return 0
	}
	hours, err := strconv.ParseInt(value, 10, 64)
	if !wholeNumber.MatchString(value) || err != nil || hours > math.MaxInt64/int64(time.Hour) {
		loader.notef("%s=%q is not a whole number of hours; the age limit stays off", name, value)
		return 0
	}
	return time.Duration(hours) * time.Hour
}

func (loader *envLoader) isDryRun() bool {
	switch strings.ToLower(strings.TrimSpace(loader.getenv("CLEANER_DRY_RUN"))) {
	case "", "0", "false":
		return false
	}
	return true
}

func (loader *envLoader) isEnabled() bool {
	value := loader.getenv("CLEANER_ENABLED")
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0":
		loader.isEnabledSet = true
		return false
	case "true", "1":
		loader.isEnabledSet = true
		return true
	case "":
	default:
		loader.notef("CLEANER_ENABLED=%q is not recognized; falling back to the old variables", value)
	}
	return loader.getenv("DISABLE_CLEANER_AGENT") == "" || loader.getenv("CLEAN_DOCKER") != ""
}

func (loader *envLoader) oldVariablesNote(config Config) string {
	var ignored []string
	for _, name := range ignoredOldVariables {
		if loader.getenv(name) != "" {
			ignored = append(ignored, name)
		}
	}
	var parts []string
	if len(ignored) > 0 {
		parts = append(parts, strings.Join(ignored, ", ")+" ignored")
	}
	if loader.getenv("DISABLE_CLEANER_AGENT") != "" {
		parts = append(parts, loader.disableCleanerAgentPart(config.IsEnabled))
	}
	parts = append(parts, loader.oldThresholds...)
	if len(parts) == 0 {
		return ""
	}
	return "old variables set: " + strings.Join(parts, "; ")
}

func (loader *envLoader) disableCleanerAgentPart(isEnabled bool) string {
	switch {
	case loader.isEnabledSet:
		return "DISABLE_CLEANER_AGENT ignored, CLEANER_ENABLED is set"
	case isEnabled:
		return "DISABLE_CLEANER_AGENT ignored, CLEAN_DOCKER is set"
	default:
		return "DISABLE_CLEANER_AGENT is set and CLEAN_DOCKER is not, so the cleaner is off as with the old cleaner; CLEANER_ENABLED=true turns it on"
	}
}
