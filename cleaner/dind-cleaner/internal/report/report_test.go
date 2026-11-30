package report

import (
	"bytes"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
	"github.com/codefresh-io/dind-cleaner/internal/policy"
)

func dropTime(groups []string, attr slog.Attr) slog.Attr {
	if len(groups) == 0 && attr.Key == slog.TimeKey {
		return slog.Attr{}
	}
	return attr
}

func capture(call func(Reporter)) string {
	var buf bytes.Buffer
	call(NewLog(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: dropTime}))))
	return buf.String()
}

func TestReasonTier(t *testing.T) {
	want := map[Reason]Tier{
		Leftover:     TierStartup,
		BelowMinFree: TierNormal,
		AgeLimit:     TierNormal,
		Emergency:    TierEmergency,
	}
	for reason, tier := range want {
		if got := reason.Tier(); got != tier {
			t.Errorf("%s: tier %s, want %s", reason, got, tier)
		}
	}
	if got := []string{TierStartup.String(), TierNormal.String(), TierEmergency.String()}; !slices.Equal(got, []string{"0", "1", "2"}) {
		t.Errorf("tiers print as %v, want 0, 1, 2", got)
	}
}

func TestLines(t *testing.T) {
	lastUsed := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	eviction := Eviction{Kind: "image", ID: "sha256:abc", Tags: []string{"a:1", "b:2"},
		LastUsed: lastUsed, Reason: BelowMinFree,
		FreedBytes: 1048576, FreeBefore: 100, FreeAfter: 1048676}
	dry := eviction
	dry.IsDryRun = true
	untagged := Eviction{Kind: "volume", ID: "cache-go", LastUsed: lastUsed, Reason: Emergency,
		FreedBytes: 5, FreeBefore: 6, FreeAfter: 11}

	tests := []struct {
		name string
		call func(Reporter)
		want string
	}{
		{"evicted", func(reporter Reporter) { reporter.Evicted(eviction) },
			"level=INFO msg=evicted kind=image id=sha256:abc tags=a:1,b:2 last_used=2026-11-27T10:00:00Z tier=1 reason=below-min-free freed_bytes_approx=1048576 free_before_bytes=100 free_after_bytes=1048676\n"},
		{"would evict", func(reporter Reporter) { reporter.Evicted(dry) },
			"level=INFO msg=\"would evict\" kind=image id=sha256:abc tags=a:1,b:2 last_used=2026-11-27T10:00:00Z tier=1 reason=below-min-free freed_bytes_approx=1048576 free_before_bytes=100 free_after_bytes=1048676\n"},
		{"evicted without tags", func(reporter Reporter) { reporter.Evicted(untagged) },
			"level=INFO msg=evicted kind=volume id=cache-go last_used=2026-11-27T10:00:00Z tier=2 reason=emergency freed_bytes_approx=5 free_before_bytes=6 free_after_bytes=11\n"},
		{"started", func(reporter Reporter) {
			reporter.Started(StartSummary{Disk: disk.Stat{TotalBytes: 1000, FreeBytes: 400, TotalInodes: 50, FreeInodes: 20},
				Thresholds: config.DiskThresholds{Space: config.Thresholds{Min: 200, Target: 250, Emergency: 100}, Inodes: config.Thresholds{Min: 10, Target: 12, Emergency: 5}, HasInodes: true},
				Images:     3, Volumes: 2, BuildCacheRecords: 7, BuildCacheBytes: 123, HasState: true, StateAge: 90 * time.Second})
		}, "level=INFO msg=\"cleaner started\" free_bytes=400 total_bytes=1000 free_inodes=20 total_inodes=50 min_free_bytes=200 target_free_bytes=250 emergency_free_bytes=100 min_free_inodes=10 target_free_inodes=12 emergency_free_inodes=5 images=3 volumes=2 build_cache_records=7 build_cache_bytes=123 state_found=true state_age_seconds=90\n"},
		{"nothing left", func(reporter Reporter) {
			reporter.NothingLeft(NothingLeft{Disk: disk.Stat{FreeBytes: 150}, Counts: policy.Counts{ImagesInUse: 1, VolumesInUse: 2, BuildCacheInUse: 3, Containers: 4, Pinned: 5, ThisBuild: 6}})
		}, "level=INFO msg=\"nothing left to evict\" free_bytes=150 images_in_use=1 volumes_in_use=2 build_cache_in_use=3 containers=4 pinned=5 this_build=6\n"},
		{"finished", func(reporter Reporter) {
			reporter.Finished(EndSummary{Tiers: map[Tier]Totals{TierNormal: {Count: 2, FreedBytes: 300}}, ContainersRemoved: 4, ExportImagesRemoved: 1, FreeBytes: 500})
		}, "level=INFO msg=\"cleaner finished\" tier0_evictions=0 tier0_freed_bytes_approx=0 tier1_evictions=2 tier1_freed_bytes_approx=300 tier2_evictions=0 tier2_freed_bytes_approx=0 shutdown_containers_removed=4 shutdown_export_images_removed=1 free_bytes=500\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := capture(tt.call); got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}
