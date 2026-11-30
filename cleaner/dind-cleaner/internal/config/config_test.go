package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func TestLoadDefaults(t *testing.T) {
	config, notes := Load(env(nil))
	if !config.IsEnabled {
		t.Error("Enabled = false")
	}
	if config.IsDryRun {
		t.Error("DryRun = true")
	}
	if config.Space != DefaultLevels() || config.Inodes != DefaultLevels() {
		t.Errorf("levels = %+v / %+v, want defaults", config.Space, config.Inodes)
	}
	if config.MaxUnusedAge != 0 {
		t.Errorf("MaxUnusedAge = %v", config.MaxUnusedAge)
	}
	if len(config.KeepImages) != 0 || len(config.KeepVolumes) != 0 {
		t.Errorf("keep patterns = %q / %q", config.KeepImages, config.KeepVolumes)
	}
	if len(notes) != 0 {
		t.Errorf("Notes = %q", notes)
	}
	durations := map[string][2]time.Duration{
		"CheckInterval":       {config.CheckInterval, time.Second},
		"IdleRecheckInterval": {config.IdleRecheckInterval, 30 * time.Second},
		"AgeSweepInterval":    {config.AgeSweepInterval, 3600 * time.Second},
		"StateWriteInterval":  {config.StateWriteInterval, 10 * time.Second},
		"EventsRetryInterval": {config.EventsRetryInterval, time.Second},
		"DockerTimeout":       {config.DockerTimeout, 60 * time.Second},
		"ShutdownTimeout":     {config.ShutdownTimeout, 20 * time.Second},
	}
	for name, duration := range durations {
		if duration[0] != duration[1] {
			t.Errorf("%s = %v, want %v", name, duration[0], duration[1])
		}
	}
}

func pct(percent float64) Level { return Level{Percent: percent} }

func levels(minFree, target, emergency float64) Levels {
	return Levels{Min: pct(minFree), Target: pct(target), Emergency: pct(emergency)}
}

func TestLoadTimings(t *testing.T) {
	fields := []struct {
		variable string
		get      func(Config) time.Duration
		def      time.Duration
	}{
		{"CLEANER_CHECK_INTERVAL_SECONDS", func(config Config) time.Duration { return config.CheckInterval }, time.Second},
		{"CLEANER_IDLE_RECHECK_INTERVAL_SECONDS", func(config Config) time.Duration { return config.IdleRecheckInterval }, 30 * time.Second},
		{"CLEANER_WAKE_RECHECK_INTERVAL_SECONDS", func(config Config) time.Duration { return config.WakeRecheckInterval }, 5 * time.Second},
		{"CLEANER_AGE_SWEEP_INTERVAL_SECONDS", func(config Config) time.Duration { return config.AgeSweepInterval }, 3600 * time.Second},
		{"CLEANER_STATE_WRITE_INTERVAL_SECONDS", func(config Config) time.Duration { return config.StateWriteInterval }, 10 * time.Second},
		{"CLEANER_EVENTS_RETRY_INTERVAL_SECONDS", func(config Config) time.Duration { return config.EventsRetryInterval }, time.Second},
		{"CLEANER_DOCKER_TIMEOUT_SECONDS", func(config Config) time.Duration { return config.DockerTimeout }, 60 * time.Second},
		{"CLEANER_SHUTDOWN_TIMEOUT_SECONDS", func(config Config) time.Duration { return config.ShutdownTimeout }, 20 * time.Second},
	}
	for _, field := range fields {
		t.Run(field.variable+"=5", func(t *testing.T) {
			config, notes := Load(env(map[string]string{field.variable: "5"}))
			if got := field.get(config); got != 5*time.Second {
				t.Errorf("got %v, want 5s", got)
			}
			if len(notes) != 0 {
				t.Errorf("Notes = %q", notes)
			}
		})
		for _, bad := range []string{"0", "-1", "1.5", "abc", "99999999999999999999"} {
			t.Run(field.variable+"="+bad, func(t *testing.T) {
				config, notes := Load(env(map[string]string{field.variable: bad}))
				if got := field.get(config); got != field.def {
					t.Errorf("got %v, want default %v", got, field.def)
				}
				if len(notes) != 1 || !strings.Contains(notes[0], field.variable) {
					t.Errorf("Notes = %q, want one naming %s", notes, field.variable)
				}
			})
		}
	}
}

func TestLoadLevels(t *testing.T) {
	tests := []struct {
		name       string
		env        map[string]string
		wantSpace  Levels
		wantInodes Levels
		wantNotes  int
		noteNames  string
	}{
		{
			name: "absolute sizes",
			env: map[string]string{
				"CLEANER_SPACE_MIN_FREE": "5GB", "CLEANER_SPACE_TARGET_FREE": "8GB", "CLEANER_SPACE_EMERGENCY_FREE": "2GB",
			},
			wantSpace: Levels{Level{Bytes: 5 << 30}, Level{Bytes: 8 << 30}, Level{Bytes: 2 << 30}},
		},
		{
			name: "fractional percentage",
			env: map[string]string{
				"CLEANER_SPACE_MIN_FREE": "12.5%", "CLEANER_SPACE_TARGET_FREE": "25%", "CLEANER_SPACE_EMERGENCY_FREE": "10%",
			},
			wantSpace: Levels{pct(12.5), pct(25), pct(10)},
		},
		{
			name:      "one level alone resets all three",
			env:       map[string]string{"CLEANER_SPACE_MIN_FREE": "5GB"},
			wantSpace: DefaultLevels(), wantNotes: 1,
			noteNames: "CLEANER_SPACE_MIN_FREE set without CLEANER_SPACE_TARGET_FREE, CLEANER_SPACE_EMERGENCY_FREE",
		},
		{
			name:      "two levels reset all three",
			env:       map[string]string{"CLEANER_SPACE_MIN_FREE": "15%", "CLEANER_SPACE_EMERGENCY_FREE": "5%"},
			wantSpace: DefaultLevels(), wantNotes: 1,
			noteNames: "CLEANER_SPACE_MIN_FREE, CLEANER_SPACE_EMERGENCY_FREE set without CLEANER_SPACE_TARGET_FREE",
		},
		{
			name:       "one inode level alone resets all three",
			env:        map[string]string{"CLEANER_INODES_TARGET_FREE": "30%"},
			wantSpace:  DefaultLevels(),
			wantInodes: DefaultLevels(), wantNotes: 1,
			noteNames: "CLEANER_INODES_TARGET_FREE set without CLEANER_INODES_MIN_FREE, CLEANER_INODES_EMERGENCY_FREE",
		},
		{
			name: "sizes with any unit",
			env: map[string]string{
				"CLEANER_SPACE_MIN_FREE": "512m", "CLEANER_SPACE_TARGET_FREE": "1GiB", "CLEANER_SPACE_EMERGENCY_FREE": "4096b",
			},
			wantSpace: Levels{Level{Bytes: 512 << 20}, Level{Bytes: 1 << 30}, Level{Bytes: 4096}},
		},
		{
			name: "unitless sizes are invalid",
			env: map[string]string{
				"CLEANER_SPACE_MIN_FREE": "20", "CLEANER_SPACE_TARGET_FREE": "25", "CLEANER_SPACE_EMERGENCY_FREE": "10",
			},
			wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_MIN_FREE",
		},
		{name: "unitless emergency is invalid", env: map[string]string{"CLEANER_SPACE_EMERGENCY_FREE": "1073741824"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_EMERGENCY_FREE"},
		{name: "invalid abc", env: map[string]string{"CLEANER_SPACE_MIN_FREE": "abc"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_MIN_FREE"},
		{name: "invalid 0%", env: map[string]string{"CLEANER_SPACE_MIN_FREE": "0%"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_MIN_FREE"},
		{name: "invalid 100%", env: map[string]string{"CLEANER_SPACE_MIN_FREE": "100%"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_MIN_FREE"},
		{name: "invalid -5%", env: map[string]string{"CLEANER_SPACE_MIN_FREE": "-5%"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_MIN_FREE"},
		{
			name: "one invalid value resets all three",
			env: map[string]string{
				"CLEANER_SPACE_MIN_FREE": "5GB", "CLEANER_SPACE_TARGET_FREE": "abc", "CLEANER_SPACE_EMERGENCY_FREE": "2GB",
			},
			wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_SPACE_TARGET_FREE",
		},
		{
			name:       "inodes accept percentages only",
			env:        map[string]string{"CLEANER_INODES_MIN_FREE": "5GB"},
			wantSpace:  DefaultLevels(),
			wantInodes: DefaultLevels(), wantNotes: 1, noteNames: "CLEANER_INODES_MIN_FREE",
		},
		{
			name:      "old threshold 0.8",
			env:       map[string]string{"DISK_USAGE_THRESHOLD": "0.8"},
			wantSpace: levels(20, 25, 10),
			wantNotes: 1,
		},
		{
			name:      "old threshold 0.9",
			env:       map[string]string{"DISK_USAGE_THRESHOLD": "0.9"},
			wantSpace: levels(10, 15, 5),
			wantNotes: 1,
		},
		{
			name: "the three levels win over the old threshold",
			env: map[string]string{
				"DISK_USAGE_THRESHOLD":   "0.9",
				"CLEANER_SPACE_MIN_FREE": "15%", "CLEANER_SPACE_TARGET_FREE": "30%", "CLEANER_SPACE_EMERGENCY_FREE": "5%",
			},
			wantSpace: levels(15, 30, 5),
			wantNotes: 1,
		},
		{
			name:      "an incomplete set of levels does not fall back to the old threshold",
			env:       map[string]string{"DISK_USAGE_THRESHOLD": "0.9", "CLEANER_SPACE_TARGET_FREE": "30%"},
			wantSpace: DefaultLevels(),
			wantNotes: 2,
		},
		{name: "old threshold 1.5", env: map[string]string{"DISK_USAGE_THRESHOLD": "1.5"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "DISK_USAGE_THRESHOLD"},
		{name: "old threshold 0", env: map[string]string{"DISK_USAGE_THRESHOLD": "0"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "DISK_USAGE_THRESHOLD"},
		{name: "old threshold abc", env: map[string]string{"DISK_USAGE_THRESHOLD": "abc"}, wantSpace: DefaultLevels(), wantNotes: 1, noteNames: "DISK_USAGE_THRESHOLD"},
		{
			name:       "old inodes threshold",
			env:        map[string]string{"INODES_USAGE_THRESHOLD": "0.7"},
			wantSpace:  DefaultLevels(),
			wantInodes: levels(30, 35, 15),
			wantNotes:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, notes := Load(env(tt.env))
			wantInodes := tt.wantInodes
			if wantInodes == (Levels{}) {
				wantInodes = DefaultLevels()
			}
			if config.Space != tt.wantSpace {
				t.Errorf("Space = %+v, want %+v", config.Space, tt.wantSpace)
			}
			if config.Inodes != wantInodes {
				t.Errorf("Inodes = %+v, want %+v", config.Inodes, wantInodes)
			}
			if len(notes) != tt.wantNotes {
				t.Fatalf("Notes = %q, want %d", notes, tt.wantNotes)
			}
			if tt.noteNames != "" && !strings.Contains(notes[0], tt.noteNames) {
				t.Errorf("note %q does not name %s", notes[0], tt.noteNames)
			}
		})
	}
}

func TestLoadOldThresholdIgnoredNote(t *testing.T) {
	_, notes := Load(env(map[string]string{
		"DISK_USAGE_THRESHOLD":   "0.9",
		"CLEANER_SPACE_MIN_FREE": "15%", "CLEANER_SPACE_TARGET_FREE": "30%", "CLEANER_SPACE_EMERGENCY_FREE": "5%",
	}))
	if len(notes) != 1 || !strings.Contains(notes[0], "DISK_USAGE_THRESHOLD") || !strings.Contains(notes[0], "ignored") {
		t.Fatalf("Notes = %q, want one saying DISK_USAGE_THRESHOLD was ignored", notes)
	}
}

func TestLoadOldThresholdNoteFollowsTheOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"used", map[string]string{"DISK_USAGE_THRESHOLD": "0.9"}, "DISK_USAGE_THRESHOLD=0.9 used: min 10%, target 15%, emergency 5%"},
		{"incomplete new levels", map[string]string{"DISK_USAGE_THRESHOLD": "0.9", "CLEANER_SPACE_TARGET_FREE": "30%"}, "DISK_USAGE_THRESHOLD=0.9 not used, the space levels are incomplete and fell back to defaults"},
		{"invalid new level", map[string]string{"DISK_USAGE_THRESHOLD": "0.9", "CLEANER_SPACE_TARGET_FREE": "abc"}, "DISK_USAGE_THRESHOLD=0.9 not used, CLEANER_SPACE_TARGET_FREE is invalid and the space levels fell back to defaults"},
		{"inodes", map[string]string{"INODES_USAGE_THRESHOLD": "0.7", "CLEANER_INODES_EMERGENCY_FREE": "5GB"}, "INODES_USAGE_THRESHOLD=0.7 not used, CLEANER_INODES_EMERGENCY_FREE is invalid and the inodes levels fell back to defaults"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, loaded := Load(env(tc.env))
			notes := strings.Join(loaded, "\n")
			if !strings.Contains(notes, tc.want) {
				t.Errorf("notes %q do not contain %q", notes, tc.want)
			}
			if strings.Contains(tc.want, "not used") && strings.Contains(notes, "used: ") {
				t.Errorf("notes %q say the old threshold was used", notes)
			}
		})
	}
}

func TestLoadDisableCleanerAgentNote(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"turns the cleaner off", map[string]string{"DISABLE_CLEANER_AGENT": "1"},
			"DISABLE_CLEANER_AGENT is set and CLEAN_DOCKER is not, so the cleaner is off as with the old cleaner; CLEANER_ENABLED=true turns it on"},
		{"CLEAN_DOCKER set", map[string]string{"DISABLE_CLEANER_AGENT": "1", "CLEAN_DOCKER": "true"},
			"DISABLE_CLEANER_AGENT ignored, CLEAN_DOCKER is set"},
		{"CLEANER_ENABLED set", map[string]string{"DISABLE_CLEANER_AGENT": "1", "CLEANER_ENABLED": "true"},
			"DISABLE_CLEANER_AGENT ignored, CLEANER_ENABLED is set"},
		{"CLEANER_ENABLED unrecognized", map[string]string{"DISABLE_CLEANER_AGENT": "1", "CLEANER_ENABLED": "maybe"},
			"DISABLE_CLEANER_AGENT is set and CLEAN_DOCKER is not, so the cleaner is off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, loaded := Load(env(tc.env))
			notes := strings.Join(loaded, "\n")
			if !strings.Contains(notes, tc.want) {
				t.Errorf("notes %q do not contain %q", notes, tc.want)
			}
		})
	}
}

func TestLoadDryRun(t *testing.T) {
	values := map[string]bool{
		"": false, "false": false, "0": false, "FALSE": false, " ": false,
		"1": true, "true": true, "yes": true, "on": true, "maybe": true,
	}
	for value, want := range values {
		t.Run("value="+value, func(t *testing.T) {
			config, notes := Load(env(map[string]string{"CLEANER_DRY_RUN": value}))
			if config.IsDryRun != want {
				t.Errorf("DryRun = %v, want %v", config.IsDryRun, want)
			}
			if len(notes) != 0 {
				t.Errorf("Notes = %q", notes)
			}
		})
	}
	t.Run("unset", func(t *testing.T) {
		if config, _ := Load(env(nil)); config.IsDryRun {
			t.Error("DryRun = true")
		}
	})
}

func TestLoadEnabled(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		want      bool
		wantNotes int
	}{
		{"false", map[string]string{"CLEANER_ENABLED": "false"}, false, 0},
		{"zero", map[string]string{"CLEANER_ENABLED": "0"}, false, 0},
		{"old disable flag", map[string]string{"DISABLE_CLEANER_AGENT": "1"}, false, 1},
		{"old disable flag with CLEAN_DOCKER", map[string]string{"DISABLE_CLEANER_AGENT": "1", "CLEAN_DOCKER": "true"}, true, 1},
		{"CLEANER_ENABLED wins over old disable flag", map[string]string{"DISABLE_CLEANER_AGENT": "1", "CLEANER_ENABLED": "true"}, true, 1},
		{"unrecognized value", map[string]string{"CLEANER_ENABLED": "maybe"}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, notes := Load(env(tt.env))
			if config.IsEnabled != tt.want {
				t.Errorf("Enabled = %v, want %v", config.IsEnabled, tt.want)
			}
			if len(notes) != tt.wantNotes {
				t.Errorf("Notes = %q, want %d", notes, tt.wantNotes)
			}
		})
	}
	t.Run("unrecognized value names the variable", func(t *testing.T) {
		_, notes := Load(env(map[string]string{"CLEANER_ENABLED": "maybe"}))
		if !strings.Contains(notes[0], "CLEANER_ENABLED") {
			t.Errorf("note %q does not name CLEANER_ENABLED", notes[0])
		}
	})
}

func TestLoadMaxUnusedAge(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		want      time.Duration
		wantNotes int
	}{
		{"72", map[string]string{"CLEANER_MAX_UNUSED_AGE_HOURS": "72"}, 72 * time.Hour, 0},
		{"zero", map[string]string{"CLEANER_MAX_UNUSED_AGE_HOURS": "0"}, 0, 0},
		{"unset", nil, 0, 0},
		{"negative", map[string]string{"CLEANER_MAX_UNUSED_AGE_HOURS": "-1"}, 0, 1},
		{"fractional", map[string]string{"CLEANER_MAX_UNUSED_AGE_HOURS": "1.5"}, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, notes := Load(env(tt.env))
			if config.MaxUnusedAge != tt.want {
				t.Errorf("MaxUnusedAge = %v, want %v", config.MaxUnusedAge, tt.want)
			}
			if len(notes) != tt.wantNotes {
				t.Fatalf("Notes = %q, want %d", notes, tt.wantNotes)
			}
			if tt.wantNotes == 1 && !strings.Contains(notes[0], "CLEANER_MAX_UNUSED_AGE_HOURS") {
				t.Errorf("note %q does not name the variable", notes[0])
			}
		})
	}
}

func TestLoadKeepPatterns(t *testing.T) {
	config, _ := Load(env(map[string]string{
		"CLEANER_KEEP_IMAGES":  " alpine:* , ,quay.io/codefresh/* ",
		"CLEANER_KEEP_VOLUMES": "data-*",
	}))
	if want := (Patterns{"alpine:*", "quay.io/codefresh/*"}); !reflect.DeepEqual(config.KeepImages, want) {
		t.Errorf("KeepImages = %q, want %q", config.KeepImages, want)
	}
	if want := (Patterns{"data-*"}); !reflect.DeepEqual(config.KeepVolumes, want) {
		t.Errorf("KeepVolumes = %q, want %q", config.KeepVolumes, want)
	}
}

func TestLoadNotesImagePatternsThatMatchNothing(t *testing.T) {
	config, notes := Load(env(map[string]string{
		"CLEANER_KEEP_IMAGES":  "codefresh/fs-ops,alpine:*,registry:5000/app",
		"CLEANER_KEEP_VOLUMES": "data",
	}))
	if want := (Patterns{"codefresh/fs-ops", "alpine:*", "registry:5000/app"}); !reflect.DeepEqual(config.KeepImages, want) {
		t.Errorf("KeepImages = %q, want %q: the patterns stay as written", config.KeepImages, want)
	}
	if len(notes) != 2 {
		t.Fatalf("Notes = %q, want one for each of the two bare repositories", notes)
	}
	for i, pattern := range []string{"codefresh/fs-ops", "registry:5000/app"} {
		if !strings.Contains(notes[i], `"`+pattern+`"`) || !strings.Contains(notes[i], `"`+pattern+`:*"`) {
			t.Errorf("note %q does not name %s and what to write", notes[i], pattern)
		}
	}
}

func TestLoadOldVariablesNote(t *testing.T) {
	_, notes := Load(env(map[string]string{
		"CLEAN_DOCKER":         "true",
		"CLEAN_PERIOD_SECONDS": "21600",
		"IMAGE_RETAIN_PERIOD":  "14400",
		"DISK_USAGE_THRESHOLD": "0.8",
	}))
	if len(notes) != 1 {
		t.Fatalf("Notes = %q, want exactly one", notes)
	}
	for _, want := range []string{
		"CLEAN_DOCKER", "CLEAN_PERIOD_SECONDS", "IMAGE_RETAIN_PERIOD", "ignored",
		"DISK_USAGE_THRESHOLD=0.8 used: min 20%, target 25%, emergency 10%",
	} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("note %q does not contain %q", notes[0], want)
		}
	}
}
