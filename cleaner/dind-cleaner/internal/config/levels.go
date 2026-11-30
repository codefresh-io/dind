package config

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/docker/go-units"
)

// Level is one level as configured: a percentage of the filesystem or an
// absolute size.
type Level struct {
	Percent float64
	Bytes   int64
}

// Levels are the configured levels of one resource, space or inodes.
type Levels struct {
	Min       Level
	Target    Level
	Emergency Level
}

func DefaultLevels() Levels {
	return Levels{Min: Level{Percent: 20}, Target: Level{Percent: 25}, Emergency: Level{Percent: 10}}
}

// Thresholds are the levels of one resource resolved against the filesystem:
// free bytes for space, free inodes for inodes.
type Thresholds struct {
	Min       int64
	Target    int64
	Emergency int64
}

// DiskThresholds are the thresholds of the data root's filesystem.
type DiskThresholds struct {
	Space        Thresholds
	Inodes       Thresholds
	InodesActive bool
}

func (l Level) String() string {
	if l.Bytes > 0 {
		return units.BytesSize(float64(l.Bytes))
	}
	return strconv.FormatFloat(l.Percent, 'f', -1, 64) + "%"
}

func (l Level) resolve(total int64) int64 {
	if l.Bytes > 0 {
		return l.Bytes
	}
	return int64(float64(total) * l.Percent / 100)
}

func (l Levels) resolve(total int64) Thresholds {
	return Thresholds{Min: l.Min.resolve(total), Target: l.Target.resolve(total), Emergency: l.Emergency.resolve(total)}
}

func (t Thresholds) valid(total int64) bool {
	return 0 < t.Emergency && t.Emergency < t.Min && t.Min < t.Target && t.Target < total
}

func resolveResource(name string, levels Levels, total int64) (Thresholds, string) {
	thresholds := levels.resolve(total)
	if thresholds.valid(total) {
		return thresholds, ""
	}
	note := fmt.Sprintf(
		"%s levels min %s, target %s, emergency %s need 0 < emergency < min < target < total (%d); using defaults",
		name, levels.Min, levels.Target, levels.Emergency, total)
	return DefaultLevels().resolve(total), note
}

func (c Config) Resolve(totalBytes, totalInodes int64) (DiskThresholds, []string) {
	var notes []string
	var th DiskThresholds
	var note string
	th.Space, note = resolveResource("space", c.Space, totalBytes)
	if note != "" {
		notes = append(notes, note)
	}
	if totalInodes > 0 {
		th.InodesActive = true
		th.Inodes, note = resolveResource("inodes", c.Inodes, totalInodes)
		if note != "" {
			notes = append(notes, note)
		}
	}
	return th, notes
}

func parsePercent(value string) (float64, bool) {
	number, ok := strings.CutSuffix(value, "%")
	if !ok {
		return 0, false
	}
	p, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
	if err != nil || !(0 < p && p < 100) {
		return 0, false
	}
	return p, true
}

func parseLevel(value string, percentOnly bool) (Level, bool) {
	value = strings.TrimSpace(value)
	if p, ok := parsePercent(value); ok {
		return Level{Percent: p}, true
	}
	// A bare number would be read as bytes, so a forgotten % sign would turn
	// the cleaner off without a word.
	if percentOnly || value == "" || !unicode.IsLetter(rune(value[len(value)-1])) {
		return Level{}, false
	}
	b, err := units.RAMInBytes(value)
	if err != nil || b <= 0 {
		return Level{}, false
	}
	return Level{Bytes: b}, true
}

func roundPercent(p float64) float64 {
	return float64(int64(p*1e4+0.5)) / 1e4
}

func deriveFromOldThreshold(value string) (Levels, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || !(0 < v && v < 1) {
		return Levels{}, false
	}
	minFree := roundPercent((1 - v) * 100)
	return Levels{
		Min:       Level{Percent: minFree},
		Target:    Level{Percent: roundPercent(minFree + 5)},
		Emergency: Level{Percent: roundPercent(minFree / 2)},
	}, true
}

type levelVars struct {
	resource     string
	prefix       string
	oldThreshold string
	percentOnly  bool
}

// loadLevels returns the levels for one resource, notes about values that
// were not used, and what was done with the old threshold variable, empty
// when it is unset. The three variables are set together or not at all. With
// none of them set the old threshold decides, and without it the defaults.
func loadLevels(getenv func(string) string, v levelVars) (Levels, []string, string) {
	oldValue := getenv(v.oldThreshold)
	oldNote := func(outcome string) string {
		if oldValue == "" {
			return ""
		}
		return fmt.Sprintf("%s=%s %s", v.oldThreshold, oldValue, outcome)
	}

	var parsed []Level
	var set, unset []string
	for _, name := range []string{v.prefix + "_MIN_FREE", v.prefix + "_TARGET_FREE", v.prefix + "_EMERGENCY_FREE"} {
		value := strings.TrimSpace(getenv(name))
		if value == "" {
			unset = append(unset, name)
			continue
		}
		level, ok := parseLevel(value, v.percentOnly)
		if !ok {
			want := "a percentage between 0% and 100% or a size with a unit such as 5GB"
			if v.percentOnly {
				want = "a percentage between 0% and 100%"
			}
			note := fmt.Sprintf("%s=%q is not %s; using default %s levels", name, getenv(name), want, v.resource)
			return DefaultLevels(), []string{note}, oldNote(fmt.Sprintf(
				"not used, %s is invalid and the %s levels fell back to defaults", name, v.resource))
		}
		set = append(set, name)
		parsed = append(parsed, level)
	}

	switch {
	case len(unset) == 0:
		levels := Levels{Min: parsed[0], Target: parsed[1], Emergency: parsed[2]}
		return levels, nil, oldNote(fmt.Sprintf("ignored, the %s levels are set", v.resource))
	case len(set) > 0:
		note := fmt.Sprintf("%s set without %s; set all three %s levels or none; using default %s levels",
			strings.Join(set, ", "), strings.Join(unset, ", "), v.resource, v.resource)
		return DefaultLevels(), []string{note}, oldNote(fmt.Sprintf(
			"not used, the %s levels are incomplete and fell back to defaults", v.resource))
	case oldValue == "":
		return DefaultLevels(), nil, ""
	}
	levels, ok := deriveFromOldThreshold(oldValue)
	if !ok {
		return DefaultLevels(), nil, oldNote("ignored, it is not strictly between 0 and 1")
	}
	return levels, nil, oldNote(fmt.Sprintf("used: min %s, target %s, emergency %s", levels.Min, levels.Target, levels.Emergency))
}
