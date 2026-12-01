//go:build integration

// Docker behaviour tests: what the cleaner's design relies on in Docker and
// BuildKit, checked with the cleaner off.

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const eventWait = 30 * time.Second

var cleanerOff = map[string]string{"CLEANER_DISABLED": "true"}

var anonymousVolumeName = regexp.MustCompile(`^[0-9a-f]{64}$`)

func startDindWithoutCleaner(t *testing.T) (*DindContainer, string) {
	t.Helper()
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{Env: cleanerOff})
	return dind, dind.SeedBusybox()
}

func apiTime(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

func TestDockerEventStream(t *testing.T) {
	start := time.Now()
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	dind.MustDocker("rmi", busyboxImage, busybox)

	typeFilter := client.Filters{}.Add("type", "container", "image", "volume")
	seen := watchEvents(t, dind, client.EventsListOptions{Filters: typeFilter})

	imageID := func(ref string) string {
		t.Helper()
		inspected, err := dind.API.ImageInspect(ctx, ref)
		if err != nil {
			t.Fatalf("inspecting image %s: %v", ref, err)
		}
		return inspected.ID
	}
	resolvesTo := func(actorID, want string) bool {
		if actorID == want {
			return true
		}
		inspected, err := dind.API.ImageInspect(ctx, actorID)
		return err == nil && inspected.ID == want
	}
	expect := func(from int, eventType events.Type, action, what string, match func(events.Message) bool) (events.Message, bool) {
		t.Helper()
		message, ok := seen.await(from, func(message events.Message) bool {
			return message.Type == eventType && string(message.Action) == action && (match == nil || match(message))
		})
		if !ok {
			t.Errorf("no %s %s event for %s within %s; events since the action:\n%s", eventType, action, what, eventWait, seen.dump(from))
		}
		return message, ok
	}
	expectImage := func(from int, action, what, want string) {
		t.Helper()
		message, ok := expect(from, events.ImageEventType, action, what, nil)
		if !ok {
			return
		}
		t.Logf("image %s (%s): actor ID %q, attributes %v", action, what, message.Actor.ID, message.Actor.Attributes)
		if !resolvesTo(message.Actor.ID, want) {
			t.Errorf("image %s (%s): actor ID %q does not resolve to %s", action, what, message.Actor.ID, want)
		}
	}
	actorIs := func(id string) func(events.Message) bool {
		return func(message events.Message) bool { return message.Actor.ID == id }
	}

	from := seen.len()
	dind.MustDocker("pull", busybox)
	busyboxID := imageID(busybox)
	expectImage(from, "pull", "pull "+busybox, busyboxID)

	from = seen.len()
	dind.MustDocker("tag", busybox, "copy:1")
	expectImage(from, "tag", "tag copy:1", busyboxID)

	from = seen.len()
	dind.MustDocker("run", "--name", "c1", "-v", "named:/n", "-v", "/anon", busybox, "true")
	c1, err := dind.API.ContainerInspect(ctx, "c1", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspecting c1: %v", err)
	}
	c1ID := c1.Container.ID
	for _, action := range []string{"create", "start"} {
		if message, ok := expect(from, events.ContainerEventType, action, "c1", actorIs(c1ID)); ok && message.Actor.Attributes["image"] != busybox {
			t.Errorf("container %s: attribute image = %q, want %q", action, message.Actor.Attributes["image"], busybox)
		}
	}
	expect(from, events.ContainerEventType, "die", "c1", actorIs(c1ID))
	expect(from, events.VolumeEventType, "create", "named", actorIs("named"))
	expect(from, events.VolumeEventType, "create", "the anonymous volume", func(message events.Message) bool {
		return anonymousVolumeName.MatchString(message.Actor.ID)
	})
	expect(from, events.VolumeEventType, "mount", "named", actorIs("named"))
	expect(from, events.VolumeEventType, "unmount", "named", actorIs("named"))

	archive := filepath.Join(t.TempDir(), "copy.tar")
	from = seen.len()
	dind.MustDocker("save", "copy:1", "-o", archive)
	expectImage(from, "save", "save copy:1", busyboxID)
	dind.MustDocker("rmi", "copy:1")
	from = seen.len()
	dind.MustDocker("load", "-i", archive)
	expectImage(from, "load", "load copy:1", busyboxID)

	from = seen.len()
	impID := dind.ImportImage("imp:1", 1)
	expectImage(from, "import", "import imp:1", impID)

	dind.MustDocker("tag", "imp:1", "registry:5000/imp:1")
	from = seen.len()
	dind.MustDocker("push", "registry:5000/imp:1")
	expectImage(from, "push", "push registry:5000/imp:1", impID)

	from = seen.len()
	dind.BuildKit(blobDockerfile(busybox, 1, 1), "-t", "bk:1")
	expectImage(from, "tag", "BuildKit build bk:1", imageID("bk:1"))

	from = seen.len()
	dind.ClassicBuild(blobDockerfile(busybox, 2, 1), "-t", "cl:1")
	expectImage(from, "tag", "classic build cl:1", imageID("cl:1"))

	from = seen.len()
	dind.MustDocker("rm", "-v", "c1")
	expect(from, events.ContainerEventType, "destroy", "c1", actorIs(c1ID))

	from = seen.len()
	dind.MustDocker("rmi", "imp:1", "registry:5000/imp:1")
	if message, ok := expect(from, events.ImageEventType, "delete", "imp:1", actorIs(impID)); ok {
		t.Logf("image delete (imp:1): actor ID %q, attributes %v", message.Actor.ID, message.Actor.Attributes)
	}

	from = seen.len()
	dind.MustDocker("volume", "rm", "named")
	expect(from, events.VolumeEventType, "destroy", "named", actorIs("named"))

	all := seen.quiet(5 * time.Second)
	for _, message := range all {
		if message.TimeNano <= 0 {
			t.Errorf("event %s %s %q has TimeNano %d", message.Type, message.Action, message.Actor.ID, message.TimeNano)
		}
	}

	replayCtx, cancel := context.WithTimeout(ctx, eventWait)
	defer cancel()
	replay := dind.API.Events(replayCtx, client.EventsListOptions{Since: apiTime(start), Until: apiTime(time.Now()), Filters: typeFilter})
	hasReplayed := false
	for isDone := false; !isDone; {
		select {
		case message := <-replay.Messages:
			if message.Type == events.ContainerEventType && message.Action == "create" && message.Actor.ID == c1ID {
				hasReplayed = true
			}
		case err := <-replay.Err:
			if err != nil && !errors.Is(err, io.EOF) {
				t.Errorf("replaying events since %s: %v", apiTime(start), err)
			}
			isDone = true
		}
	}
	if !hasReplayed {
		t.Errorf("a subscription with since=%s did not replay c1's create event", apiTime(start))
	}
}

func TestDockerRegistryDigest(t *testing.T) {
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	digests := func(ref string) []string {
		t.Helper()
		inspected, err := dind.API.ImageInspect(ctx, ref)
		if err != nil {
			t.Fatalf("inspecting image %s: %v", ref, err)
		}
		var out []string
		for _, digest := range inspected.RepoDigests {
			if !strings.Contains(digest, "<none>") {
				out = append(out, digest)
			}
		}
		return out
	}

	dind.MustDocker("rmi", busyboxImage, busybox)
	dind.MustDocker("pull", busybox)
	if found := digests(busybox); len(found) < 1 {
		t.Errorf("pulled %s has no registry digest", busybox)
	}

	dind.BuildKit(blobDockerfile(busybox, 1, 1), "-t", "bk:1")
	dind.ClassicBuild(blobDockerfile(busybox, 2, 1), "-t", "cl:1")
	if found := digests("bk:1"); len(found) != 0 {
		t.Errorf("BuildKit-built bk:1 has registry digests %v, want none", found)
	}
	if found := digests("cl:1"); len(found) != 0 {
		t.Errorf("classic-built cl:1 has registry digests %v, want none", found)
	}

	dind.ImportImage("imp:1", 1)
	if found := digests("imp:1"); len(found) != 0 {
		t.Errorf("imported imp:1 has registry digests %v, want none", found)
	}

	archive := filepath.Join(t.TempDir(), "cl.tar")
	dind.MustDocker("save", "cl:1", "-o", archive)
	dind.MustDocker("rmi", "cl:1")
	dind.MustDocker("load", "-i", archive)
	if found := digests("cl:1"); len(found) != 0 {
		t.Errorf("loaded cl:1 has registry digests %v, want none", found)
	}

	dind.MustDocker("tag", "bk:1", "registry:5000/bk:1")
	dind.MustDocker("push", "registry:5000/bk:1")
	if found := digests("bk:1"); len(found) < 1 {
		t.Errorf("pushed bk:1 has no registry digest")
	}
}

func TestDockerBuildCachePruneUntil(t *testing.T) {
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	for n := 1; n <= 3; n++ {
		if n > 1 {
			time.Sleep(3 * time.Second)
		}
		dind.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	dind.BuildKit(blobDockerfile(busybox, 4, 20), "-t", "shared:1")

	before := dind.BuildCache()
	logBuildCache(t, "before pruning", before)
	for _, record := range before {
		if strings.Contains(record.Description, "blob-") && record.LastUsedAt == nil {
			t.Errorf("blob record %s (%q) has no LastUsedAt", record.ID, record.Description)
		}
	}
	b1, b2, b3 := blobRecord(t, before, 1), blobRecord(t, before, 2), blobRecord(t, before, 3)
	if b1.LastUsedAt == nil || b2.LastUsedAt == nil {
		t.FailNow()
	}
	cutoff := b1.LastUsedAt.Add(b2.LastUsedAt.Sub(*b1.LastUsedAt) / 2)

	r1, err := dind.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		Filters: client.Filters{}.Add("until", apiTime(cutoff))})
	if err != nil {
		t.Fatalf("pruning build cache until %s: %v", apiTime(cutoff), err)
	}
	t.Logf("prune until %s deleted %v, reclaimed %d bytes", apiTime(cutoff), r1.Report.CachesDeleted, r1.Report.SpaceReclaimed)
	if !contains(r1.Report.CachesDeleted, b1.ID) {
		t.Errorf("prune until %s did not delete blob-1 (%s)", apiTime(cutoff), b1.ID)
	}
	after := ids(dind.BuildCache())
	for _, record := range []build.CacheRecord{b2, b3} {
		if !after[record.ID] {
			t.Errorf("prune until %s removed %s (%q), used after the cutoff", apiTime(cutoff), record.ID, record.Description)
		}
	}
	byID := make(map[string]build.CacheRecord, len(before))
	for _, record := range before {
		byID[record.ID] = record
	}
	for _, id := range r1.Report.CachesDeleted {
		record, ok := byID[id]
		if !ok {
			t.Errorf("prune without all deleted %s, which the listing before pruning did not have", id)
			continue
		}
		if record.Shared || record.Type == "internal" || record.Type == "frontend" {
			t.Errorf("prune without all deleted %s (type %s, shared %t, %q)", id, record.Type, record.Shared, record.Description)
		}
	}

	now := time.Now()
	r2, err := dind.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		All:     true,
		Filters: client.Filters{}.Add("until", apiTime(now))})
	if err != nil {
		t.Fatalf("pruning all build cache until %s: %v", apiTime(now), err)
	}
	t.Logf("prune all until %s deleted %v, reclaimed %d bytes", apiTime(now), r2.Report.CachesDeleted, r2.Report.SpaceReclaimed)
	left := dind.BuildCache()
	logBuildCache(t, "after pruning all", left)
	for _, record := range left {
		if !record.InUse {
			t.Errorf("prune all until %s left unused record %s (type %s, shared %t, %q)", apiTime(now), record.ID, record.Type, record.Shared, record.Description)
		}
	}
}

// TestDockerBuildCacheChain checks how a prune treats a chain of build steps
// after a later build used only the end of the chain. Docker lists the earlier
// steps as unused and last used before that build, yet a prune bounded before
// it keeps them for as long as newer records are built on them. Tier 1 queues
// such a record by its last use, so its prune can delete nothing. That costs
// only a skipped batch as long as what is checked here holds: the prune
// deletes nothing used after its bound, and the kept records go together with
// the records built on them once a bound takes those in.
func TestDockerBuildCacheChain(t *testing.T) {
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	chain := func(steps int) string {
		var builder strings.Builder
		fmt.Fprintf(&builder, "FROM %s\n", busybox)
		for n := 1; n <= steps; n++ {
			fmt.Fprintf(&builder, "RUN echo chain-%d > /chain-%d\n", n, n)
		}
		return builder.String()
	}
	dind.BuildKit(chain(3), "--output", "type=cacheonly")
	time.Sleep(3 * time.Second)
	bound := time.Now()
	time.Sleep(3 * time.Second)
	dind.BuildKit(chain(4), "--output", "type=cacheonly")

	before := dind.BuildCache()
	logBuildCache(t, "after the second build", before)
	var steps, old []build.CacheRecord
	for _, record := range before {
		if !strings.Contains(record.Description, "chain-") {
			continue
		}
		steps = append(steps, record)
		t.Logf("chain record %s parents=%v %q", record.ID, record.Parents, record.Description)
		if record.Type == "regular" && !record.InUse && !record.Shared && record.LastUsedAt != nil && record.LastUsedAt.Before(bound) {
			old = append(old, record)
		}
	}
	if len(steps) < 4 {
		t.Fatalf("found %d build cache records for the chain steps, want at least 4", len(steps))
	}
	if len(old) == 0 {
		t.Logf("no chain record kept a last use before %s: using the end of a chain renews the whole chain", apiTime(bound))
	}

	result, err := dind.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		Filters: client.Filters{}.Add("until", apiTime(bound))})
	if err != nil {
		t.Fatalf("pruning build cache until %s: %v", apiTime(bound), err)
	}
	t.Logf("prune until %s deleted %v", apiTime(bound), result.Report.CachesDeleted)
	for _, record := range old {
		if !contains(result.Report.CachesDeleted, record.ID) {
			t.Logf("the prune kept %s (%q), last used at %s, before the bound: newer records are built on it",
				record.ID, record.Description, record.LastUsedAt.Format(time.RFC3339Nano))
		}
	}
	for _, record := range steps {
		if record.LastUsedAt != nil && record.LastUsedAt.After(bound) && contains(result.Report.CachesDeleted, record.ID) {
			t.Errorf("prune until %s deleted %s (%q), used after the bound", apiTime(bound), record.ID, record.Description)
		}
	}

	later := time.Now()
	rest, err := dind.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		Filters: client.Filters{}.Add("until", apiTime(later))})
	if err != nil {
		t.Fatalf("pruning build cache until %s: %v", apiTime(later), err)
	}
	t.Logf("prune until %s deleted %v", apiTime(later), rest.Report.CachesDeleted)
	for _, record := range steps {
		if !contains(result.Report.CachesDeleted, record.ID) && !contains(rest.Report.CachesDeleted, record.ID) {
			t.Errorf("prune until %s kept %s (%q), unused and last used before the bound", apiTime(later), record.ID, record.Description)
		}
	}
}

func TestDockerBuildCachePruneBound(t *testing.T) {
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	for n := 1; n <= 6; n++ {
		if n > 1 {
			time.Sleep(time.Second)
		}
		dind.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}

	before := dind.BuildCache()
	logBuildCache(t, "before pruning", before)
	var total int64
	for _, record := range before {
		if !record.Shared {
			total += record.Size
		}
	}
	b1, b6 := blobRecord(t, before, 1), blobRecord(t, before, 6)

	now := time.Now()
	bound := total - 45<<20
	pruned, err := dind.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		MaxUsedSpace: bound,
		Filters:      client.Filters{}.Add("until", apiTime(now))})
	if err != nil {
		t.Fatalf("pruning build cache to %d bytes: %v", bound, err)
	}
	t.Logf("unshared total %d bytes; prune to %d bytes until %s deleted %v, reclaimed %d bytes",
		total, bound, apiTime(now), pruned.Report.CachesDeleted, pruned.Report.SpaceReclaimed)
	if !contains(pruned.Report.CachesDeleted, b1.ID) {
		t.Errorf("prune to %d bytes did not delete the oldest record blob-1 (%s)", bound, b1.ID)
	}
	if !ids(dind.BuildCache())[b6.ID] {
		t.Errorf("prune to %d bytes removed the newest record blob-6 (%s); it did not stop at the bound", bound, b6.ID)
	}
	if pruned.Report.SpaceReclaimed < 40<<20 {
		t.Errorf("prune to %d bytes reclaimed %d bytes, want at least %d", bound, pruned.Report.SpaceReclaimed, 40<<20)
	}
}

func TestDockerLowSpaceRuleInert(t *testing.T) {
	env := NewEnv(t)
	probe := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff})
	_, total := probe.Disk()
	reserve := probe.Reserved()
	probe.Stop(30 * time.Second)

	level := total/20 + reserve
	t.Logf("data root total %d bytes, root reserve %d bytes, minFreeSpace %d bytes", total, reserve, level)
	daemonJSON := strings.TrimSuffix(DefaultDaemonJSON, "}") +
		fmt.Sprintf(`,"builder":{"gc":{"enabled":true,"policy":[{"all":true,"minFreeSpace":"%d","maxUsedSpace":"%d"}]}}}`, level, total)
	dind := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff, DaemonJSON: daemonJSON})
	busybox := dind.SeedBusybox()

	for n := 1; n <= 4; n++ {
		dind.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	records := dind.BuildCache()
	logBuildCache(t, "phase A", records)
	var unused []string
	for _, record := range records {
		if !record.InUse {
			unused = append(unused, record.ID)
		}
	}
	time.Sleep(90 * time.Second)
	listed := ids(dind.BuildCache())
	var removed []string
	for _, id := range unused {
		if !listed[id] {
			removed = append(removed, id)
		}
	}
	if len(removed) > 0 {
		t.Errorf("phase A: free space above minFreeSpace %d, yet BuildKit's collector removed %v\n%s", level, removed, dind.Logs())
	}

	free, total := dind.Disk()
	ballastMiB := (free - total*3/100) >> 20
	if ballastMiB <= 0 {
		t.Fatalf("phase B: only %d bytes free of %d, cannot leave 3%% free", free, total)
	}
	dind.Exec("dd", "if=/dev/zero", "of=/var/lib/docker/test-ballast", "bs=1M", fmt.Sprintf("count=%d", ballastMiB))
	freeAfter, _ := dind.Disk()
	t.Logf("phase B: wrote %d MiB of ballast; available %d of %d bytes, free including the root reserve %d, minFreeSpace %d",
		ballastMiB, freeAfter, total, freeAfter+dind.Reserved(), level)
	dind.BuildKit(blobDockerfile(busybox, 5, 1), "--output", "type=cacheonly")
	built := time.Now()
	Eventually(t, 150*time.Second, "the low-space rule removes build cache", func() bool {
		listed := ids(dind.BuildCache())
		for _, id := range unused {
			if !listed[id] {
				return true
			}
		}
		return false
	})
	freeFinal, _ := dind.Disk()
	t.Logf("phase B: BuildKit's collector removed build cache %s after the build; free now %d bytes", time.Since(built).Round(time.Second), freeFinal)
}

func blobRecord(t *testing.T, records []build.CacheRecord, n int) build.CacheRecord {
	t.Helper()
	marker := fmt.Sprintf("blob-%d", n)
	var found []build.CacheRecord
	for _, record := range records {
		if strings.Contains(record.Description, marker) {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		t.Fatalf("found %d build cache records for %s, want 1: %+v", len(found), marker, found)
	}
	return found[0]
}

func logBuildCache(t *testing.T, label string, records []build.CacheRecord) {
	t.Helper()
	noLastUse := 0
	for _, record := range records {
		lastUsed := "nil"
		if record.LastUsedAt != nil {
			lastUsed = record.LastUsedAt.Format(time.RFC3339Nano)
		} else {
			noLastUse++
		}
		t.Logf("%s: %s type=%s inUse=%t shared=%t size=%d lastUsed=%s %q", label, record.ID, record.Type, record.InUse, record.Shared, record.Size, lastUsed, record.Description)
	}
	t.Logf("%s: %d build cache records, %d with nil LastUsedAt", label, len(records), noLastUse)
}

func ids(records []build.CacheRecord) map[string]bool {
	out := make(map[string]bool, len(records))
	for _, record := range records {
		out[record.ID] = true
	}
	return out
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

type eventLog struct {
	mu   sync.Mutex
	msgs []events.Message
	last time.Time
	err  error
}

func watchEvents(t *testing.T, dind *DindContainer, options client.EventsListOptions) *eventLog {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	result := dind.API.Events(ctx, options)
	eventLog := &eventLog{last: time.Now()}
	go func() {
		for {
			select {
			case message := <-result.Messages:
				eventLog.mu.Lock()
				eventLog.msgs = append(eventLog.msgs, message)
				eventLog.last = time.Now()
				eventLog.mu.Unlock()
			case err := <-result.Err:
				eventLog.mu.Lock()
				eventLog.err = err
				eventLog.mu.Unlock()
				return
			}
		}
	}()
	return eventLog
}

func (log *eventLog) len() int {
	log.mu.Lock()
	defer log.mu.Unlock()
	return len(log.msgs)
}

func (log *eventLog) await(from int, match func(events.Message) bool) (events.Message, bool) {
	deadline := time.Now().Add(eventWait)
	for next := from; ; {
		log.mu.Lock()
		msgs, err := log.msgs[next:], log.err
		log.mu.Unlock()
		for _, message := range msgs {
			if match(message) {
				return message, true
			}
		}
		next += len(msgs)
		if err != nil || time.Now().After(deadline) {
			return events.Message{}, false
		}
		time.Sleep(pollInterval)
	}
}

func (log *eventLog) quiet(window time.Duration) []events.Message {
	for {
		log.mu.Lock()
		idle, err := time.Since(log.last), log.err
		log.mu.Unlock()
		if idle >= window || err != nil {
			break
		}
		time.Sleep(pollInterval)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]events.Message(nil), log.msgs...)
}

func (log *eventLog) dump(from int) string {
	log.mu.Lock()
	defer log.mu.Unlock()
	var builder strings.Builder
	for _, message := range log.msgs[from:] {
		fmt.Fprintf(&builder, "  %s %s %q %v\n", message.Type, message.Action, message.Actor.ID, message.Actor.Attributes)
	}
	if log.err != nil {
		fmt.Fprintf(&builder, "  stream error: %v\n", log.err)
	}
	return builder.String()
}

// TestDockerBuildKitBaseImage pins what the usage log can see of an image used
// only as the FROM base of a BuildKit build, and what evicting it costs.
func TestDockerBuildKitBaseImage(t *testing.T) {
	dind, busybox := startDindWithoutCleaner(t)
	ctx := t.Context()
	dind.MustDocker("rmi", busyboxImage, busybox)
	dind.MustDocker("pull", busybox)
	base, err := dind.API.ImageInspect(ctx, busybox)
	if err != nil {
		t.Fatalf("inspecting %s: %v", busybox, err)
	}
	baseID := base.ID
	dockerfile := blobDockerfile(busybox, 1, 1)

	typeFilter := client.Filters{}.Add("type", "container", "image", "volume")
	seen := watchEvents(t, dind, client.EventsListOptions{Filters: typeFilter})
	before := seen.len()
	dind.BuildKit(dockerfile, "--output", "type=cacheonly")
	during := seen.quiet(5 * time.Second)[before:]
	for _, message := range during {
		t.Logf("event during the first build: %s %s %q %v", message.Type, message.Action, message.Actor.ID, message.Actor.Attributes)
		if message.Type == events.ContainerEventType {
			t.Errorf("the BuildKit build emitted container event %s %q", message.Action, message.Actor.ID)
		}
		if message.Type == events.ImageEventType && (message.Actor.ID == baseID || message.Actor.ID == busybox || message.Actor.Attributes["name"] == busybox) {
			t.Errorf("the BuildKit build emitted image event %s for its base %s", message.Action, busybox)
		}
	}
	probe := seen.len()
	dind.MustDocker("volume", "create", "probe")
	if _, ok := seen.await(probe, func(message events.Message) bool {
		return message.Type == events.VolumeEventType && message.Actor.ID == "probe"
	}); !ok {
		t.Fatalf("the event stream did not see volume probe being created, so its silence during the build proves nothing:\n%s", seen.dump(before))
	}

	if _, err := dind.API.ImageRemove(ctx, baseID, client.ImageRemoveOptions{Force: true, PruneChildren: true}); err != nil {
		t.Fatalf("removing the base image %s by ID with force: %v", baseID, err)
	}
	if _, err := dind.API.ImageInspect(ctx, baseID); err == nil {
		t.Fatalf("the base image %s is still there after its removal", baseID)
	}
	before = seen.len()
	dind.BuildKit(dockerfile, "--output", "type=cacheonly")
	for _, message := range seen.quiet(5 * time.Second)[before:] {
		t.Logf("event during the build after the removal: %s %s %q %v", message.Type, message.Action, message.Actor.ID, message.Actor.Attributes)
	}
	_, err = dind.API.ImageInspect(ctx, baseID)
	t.Logf("after the second build the base image is listed again: %t", err == nil)
}
