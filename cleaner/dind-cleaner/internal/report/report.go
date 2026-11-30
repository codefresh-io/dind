package report

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

type Reason string

const (
	BelowMinFree Reason = "below-min-free"
	Emergency    Reason = "emergency"
	AgeLimit     Reason = "age-limit"
	Leftover     Reason = "leftover"
)

// Tier is the stage of eviction, in the order of the harm it can do. The
// logs show it as a number.
type Tier int

const (
	TierStartup Tier = iota
	TierNormal
	TierEmergency
)

var tiers = []Tier{TierStartup, TierNormal, TierEmergency}

func (t Tier) String() string {
	return strconv.Itoa(int(t))
}

func (r Reason) Tier() Tier {
	switch r {
	case Leftover:
		return TierStartup
	case Emergency:
		return TierEmergency
	}
	return TierNormal
}

type StartSummary struct {
	Disk                               disk.Stat
	Levels                             config.Thresholds
	Images, Volumes, BuildCacheRecords int
	BuildCacheBytes                    int64
	StateFound                         bool
	StateAge                           time.Duration
}

type Eviction struct {
	Kind, ID                          string
	Tags                              []string
	LastUsed                          time.Time
	Reason                            Reason
	FreedBytes, FreeBefore, FreeAfter int64
	DryRun                            bool
}

type NothingLeft struct {
	Disk                                                                      disk.Stat
	ImagesInUse, VolumesInUse, BuildCacheInUse, Containers, Pinned, ThisBuild int
}

type Totals struct {
	Count      int
	FreedBytes int64
}

type EndSummary struct {
	Tiers                                  map[Tier]Totals
	ContainersRemoved, ExportImagesRemoved int
	FreeBytes                              int64
}

type Reporter interface {
	Started(StartSummary)
	Evicted(Eviction)
	NothingLeft(NothingLeft)
	Finished(EndSummary)
}

type logReporter struct {
	l *slog.Logger
}

func NewLog(l *slog.Logger) Reporter {
	return &logReporter{l: l}
}

func (r *logReporter) Started(s StartSummary) {
	r.l.LogAttrs(context.Background(), slog.LevelInfo, "cleaner started",
		slog.Int64("free_bytes", s.Disk.FreeBytes),
		slog.Int64("total_bytes", s.Disk.TotalBytes),
		slog.Int64("free_inodes", s.Disk.FreeInodes),
		slog.Int64("total_inodes", s.Disk.TotalInodes),
		slog.Int64("min_free_bytes", s.Levels.Space.Min),
		slog.Int64("target_free_bytes", s.Levels.Space.Target),
		slog.Int64("emergency_free_bytes", s.Levels.Space.Emergency),
		slog.Int64("min_free_inodes", s.Levels.Inodes.Min),
		slog.Int64("target_free_inodes", s.Levels.Inodes.Target),
		slog.Int64("emergency_free_inodes", s.Levels.Inodes.Emergency),
		slog.Int("images", s.Images),
		slog.Int("volumes", s.Volumes),
		slog.Int("build_cache_records", s.BuildCacheRecords),
		slog.Int64("build_cache_bytes", s.BuildCacheBytes),
		slog.Bool("state_found", s.StateFound),
		slog.Int64("state_age_seconds", int64(s.StateAge/time.Second)),
	)
}

func (r *logReporter) Evicted(e Eviction) {
	msg := "evicted"
	if e.DryRun {
		msg = "would evict"
	}
	attrs := []slog.Attr{slog.String("kind", e.Kind), slog.String("id", e.ID)}
	if len(e.Tags) > 0 {
		attrs = append(attrs, slog.String("tags", strings.Join(e.Tags, ",")))
	}
	attrs = append(attrs,
		slog.String("last_used", e.LastUsed.UTC().Format(time.RFC3339Nano)),
		slog.Int("tier", int(e.Reason.Tier())),
		slog.String("reason", string(e.Reason)),
		slog.Int64("freed_bytes_approx", e.FreedBytes),
		slog.Int64("free_before_bytes", e.FreeBefore),
		slog.Int64("free_after_bytes", e.FreeAfter),
	)
	r.l.LogAttrs(context.Background(), slog.LevelInfo, msg, attrs...)
}

func (r *logReporter) NothingLeft(n NothingLeft) {
	r.l.LogAttrs(context.Background(), slog.LevelInfo, "nothing left to evict",
		slog.Int64("free_bytes", n.Disk.FreeBytes),
		slog.Int("images_in_use", n.ImagesInUse),
		slog.Int("volumes_in_use", n.VolumesInUse),
		slog.Int("build_cache_in_use", n.BuildCacheInUse),
		slog.Int("containers", n.Containers),
		slog.Int("pinned", n.Pinned),
		slog.Int("this_build", n.ThisBuild),
	)
}

func (r *logReporter) Finished(s EndSummary) {
	attrs := make([]slog.Attr, 0, 9)
	for _, tier := range tiers {
		totals := s.Tiers[tier]
		prefix := "tier" + tier.String()
		attrs = append(attrs,
			slog.Int(prefix+"_evictions", totals.Count),
			slog.Int64(prefix+"_freed_bytes_approx", totals.FreedBytes),
		)
	}
	attrs = append(attrs,
		slog.Int("shutdown_containers_removed", s.ContainersRemoved),
		slog.Int("shutdown_export_images_removed", s.ExportImagesRemoved),
		slog.Int64("free_bytes", s.FreeBytes),
	)
	r.l.LogAttrs(context.Background(), slog.LevelInfo, "cleaner finished", attrs...)
}
