package config

import (
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	const totalBytes, totalInodes = int64(16 << 30), int64(1_000_000)
	defaultSpace := Thresholds{3435973836, 4294967296, 1717986918}
	defaultInodes := Thresholds{200000, 250000, 100000}

	tests := []struct {
		name          string
		space         Levels
		inodes        Levels
		totalInodes   int64
		wantSpace     Thresholds
		wantInodes    Thresholds
		wantHasInodes bool
		wantNotes     int
	}{
		{"defaults", DefaultLevels(), DefaultLevels(), totalInodes, defaultSpace, defaultInodes, true, 0},
		{
			"absolute space",
			Levels{Level{Bytes: 5 << 30}, Level{Bytes: 8 << 30}, Level{Bytes: 2 << 30}}, DefaultLevels(), totalInodes,
			Thresholds{5 << 30, 8 << 30, 2 << 30}, defaultInodes, true, 0,
		},
		{
			"mixed space",
			Levels{Level{Percent: 20}, Level{Bytes: 5 << 30}, Level{Bytes: 1 << 30}}, DefaultLevels(), totalInodes,
			Thresholds{3435973836, 5 << 30, 1 << 30}, defaultInodes, true, 0,
		},
		{
			"min not below target",
			Levels{Level{Percent: 20}, Level{Percent: 15}, Level{Percent: 10}}, DefaultLevels(), totalInodes,
			defaultSpace, defaultInodes, true, 1,
		},
		{
			"emergency not below min",
			Levels{Level{Percent: 20}, Level{Percent: 25}, Level{Percent: 20}}, DefaultLevels(), totalInodes,
			defaultSpace, defaultInodes, true, 1,
		},
		{
			"target not below total",
			Levels{Level{Percent: 20}, Level{Bytes: 20 << 30}, Level{Percent: 10}}, DefaultLevels(), totalInodes,
			defaultSpace, defaultInodes, true, 1,
		},
		{"no inode total", DefaultLevels(), DefaultLevels(), 0, defaultSpace, Thresholds{}, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := Config{Space: tt.space, Inodes: tt.inodes}
			got, notes := config.Resolve(totalBytes, tt.totalInodes)
			if got.Space != tt.wantSpace {
				t.Errorf("Space = %+v, want %+v", got.Space, tt.wantSpace)
			}
			if got.Inodes != tt.wantInodes {
				t.Errorf("Inodes = %+v, want %+v", got.Inodes, tt.wantInodes)
			}
			if got.HasInodes != tt.wantHasInodes {
				t.Errorf("HasInodes = %v, want %v", got.HasInodes, tt.wantHasInodes)
			}
			if len(notes) != tt.wantNotes {
				t.Fatalf("notes = %q, want %d", notes, tt.wantNotes)
			}
			if tt.wantNotes == 1 && !strings.Contains(notes[0], "space") {
				t.Errorf("note %q does not name the resource", notes[0])
			}
		})
	}
}

func TestResolveInodesInvalid(t *testing.T) {
	config := Config{
		Space:  DefaultLevels(),
		Inodes: Levels{Level{Percent: 20}, Level{Percent: 15}, Level{Percent: 10}},
	}
	got, notes := config.Resolve(16<<30, 1_000_000)
	if got.Inodes != (Thresholds{200000, 250000, 100000}) {
		t.Errorf("Inodes = %+v, want the defaults", got.Inodes)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "inodes") {
		t.Fatalf("notes = %q, want one naming inodes", notes)
	}
}
