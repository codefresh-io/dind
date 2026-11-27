package config

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/docker/go-units"
)

type Level struct {
	Percent float64
	Bytes   int64
}

type Levels struct{ Min, Target, Emergency Level }

func DefaultLevels() Levels {
	return Levels{Min: Level{Percent: 20}, Target: Level{Percent: 25}, Emergency: Level{Percent: 10}}
}

type Triple struct{ Min, Target, Emergency int64 }

type Thresholds struct {
	Space        Triple
	Inodes       Triple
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

func (l Levels) resolve(total int64) Triple {
	return Triple{Min: l.Min.resolve(total), Target: l.Target.resolve(total), Emergency: l.Emergency.resolve(total)}
}

func (t Triple) valid(total int64) bool {
	return 0 < t.Emergency && t.Emergency < t.Min && t.Min < t.Target && t.Target < total
}

func resolveResource(name string, levels Levels, total int64) (Triple, string) {
	triple := levels.resolve(total)
	if triple.valid(total) {
		return triple, ""
	}
	note := fmt.Sprintf(
		"%s levels min %s, target %s, emergency %s need 0 < emergency < min < target < total (%d); using defaults",
		name, levels.Min, levels.Target, levels.Emergency, total)
	return DefaultLevels().resolve(total), note
}

func (c Config) Resolve(totalBytes, totalInodes int64) (Thresholds, []string) {
	var notes []string
	var th Thresholds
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
	min := roundPercent((1 - v) * 100)
	return Levels{
		Min:       Level{Percent: min},
		Target:    Level{Percent: roundPercent(min + 5)},
		Emergency: Level{Percent: roundPercent(min / 2)},
	}, true
}

type levelVars struct {
	resource     string
	prefix       string
	oldThreshold string
	percentOnly  bool
}

// loadLevels returns the levels for one resource, notes about invalid values,
// and what was done with the old threshold variable, empty when it is unset.
func loadLevels(getenv func(string) string, v levelVars) (Levels, []string, string) {
	vars := [3]string{v.prefix + "_MIN_FREE", v.prefix + "_TARGET_FREE", v.prefix + "_EMERGENCY_FREE"}
	oldValue := getenv(v.oldThreshold)
	var parsed [3]Level
	var set [3]bool
	for i, name := range vars {
		value := strings.TrimSpace(getenv(name))
		if value == "" {
			continue
		}
		level, ok := parseLevel(value, v.percentOnly)
		if !ok {
			want := "a percentage between 0% and 100% or a size with a unit such as 5GB"
			if v.percentOnly {
				want = "a percentage between 0% and 100%"
			}
			var old string
			if oldValue != "" {
				old = fmt.Sprintf("%s=%s not used, %s is invalid and the %s levels fell back to defaults", v.oldThreshold, oldValue, name, v.resource)
			}
			return DefaultLevels(), []string{fmt.Sprintf(
				"%s=%q is not %s; using default %s levels", name, getenv(name), want, v.resource)}, old
		}
		parsed[i], set[i] = level, true
	}

	levels := DefaultLevels()
	var old string
	switch derived, ok := deriveFromOldThreshold(oldValue); {
	case oldValue == "":
	case set[0]:
		old = fmt.Sprintf("%s=%s ignored, %s is set", v.oldThreshold, oldValue, vars[0])
	case !ok:
		old = fmt.Sprintf("%s=%s ignored, it is not strictly between 0 and 1", v.oldThreshold, oldValue)
	default:
		levels = derived
	}
	for i, target := range []*Level{&levels.Min, &levels.Target, &levels.Emergency} {
		if set[i] {
			*target = parsed[i]
		}
	}
	if oldValue != "" && old == "" {
		old = fmt.Sprintf("%s=%s used: min %s, target %s, emergency %s", v.oldThreshold, oldValue, levels.Min, levels.Target, levels.Emergency)
	}
	return levels, nil, old
}
