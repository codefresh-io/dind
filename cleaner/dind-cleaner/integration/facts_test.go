//go:build integration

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

var cleanerOff = map[string]string{"CLEANER_ENABLED": "false", "DISABLE_CLEANER_AGENT": "1"}

var anonymousVolumeName = regexp.MustCompile(`^[0-9a-f]{64}$`)

func startFactPod(t *testing.T) (*Pod, string) {
	t.Helper()
	p := NewEnv(t).StartPod(t, PodOptions{Env: cleanerOff})
	return p, p.SeedBusybox()
}

func apiTime(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

func TestFactEventStream(t *testing.T) {
	start := time.Now()
	p, busybox := startFactPod(t)
	ctx := t.Context()
	p.MustDocker("rmi", busyboxImage, busybox)

	typeFilter := client.Filters{}.Add("type", "container", "image", "volume")
	seen := watchEvents(t, p, client.EventsListOptions{Filters: typeFilter})

	imageID := func(ref string) string {
		t.Helper()
		r, err := p.API.ImageInspect(ctx, ref)
		if err != nil {
			t.Fatalf("inspecting image %s: %v", ref, err)
		}
		return r.ID
	}
	resolvesTo := func(actorID, want string) bool {
		if actorID == want {
			return true
		}
		r, err := p.API.ImageInspect(ctx, actorID)
		return err == nil && r.ID == want
	}
	expect := func(from int, typ events.Type, action, what string, match func(events.Message) bool) (events.Message, bool) {
		t.Helper()
		m, ok := seen.await(from, func(m events.Message) bool {
			return m.Type == typ && string(m.Action) == action && (match == nil || match(m))
		})
		if !ok {
			t.Errorf("no %s %s event for %s within %s; events since the action:\n%s", typ, action, what, eventWait, seen.dump(from))
		}
		return m, ok
	}
	expectImage := func(from int, action, what, want string) {
		t.Helper()
		m, ok := expect(from, events.ImageEventType, action, what, nil)
		if !ok {
			return
		}
		t.Logf("image %s (%s): actor ID %q, attributes %v", action, what, m.Actor.ID, m.Actor.Attributes)
		if !resolvesTo(m.Actor.ID, want) {
			t.Errorf("image %s (%s): actor ID %q does not resolve to %s", action, what, m.Actor.ID, want)
		}
	}
	actorIs := func(id string) func(events.Message) bool {
		return func(m events.Message) bool { return m.Actor.ID == id }
	}

	from := seen.len()
	p.MustDocker("pull", busybox)
	busyboxID := imageID(busybox)
	expectImage(from, "pull", "pull "+busybox, busyboxID)

	from = seen.len()
	p.MustDocker("tag", busybox, "copy:1")
	expectImage(from, "tag", "tag copy:1", busyboxID)

	from = seen.len()
	p.MustDocker("run", "--name", "c1", "-v", "named:/n", "-v", "/anon", busybox, "true")
	c1, err := p.API.ContainerInspect(ctx, "c1", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspecting c1: %v", err)
	}
	c1ID := c1.Container.ID
	for _, action := range []string{"create", "start"} {
		if m, ok := expect(from, events.ContainerEventType, action, "c1", actorIs(c1ID)); ok && m.Actor.Attributes["image"] != busybox {
			t.Errorf("container %s: attribute image = %q, want %q", action, m.Actor.Attributes["image"], busybox)
		}
	}
	expect(from, events.ContainerEventType, "die", "c1", actorIs(c1ID))
	expect(from, events.VolumeEventType, "create", "named", actorIs("named"))
	expect(from, events.VolumeEventType, "create", "the anonymous volume", func(m events.Message) bool {
		return anonymousVolumeName.MatchString(m.Actor.ID)
	})
	expect(from, events.VolumeEventType, "mount", "named", actorIs("named"))
	expect(from, events.VolumeEventType, "unmount", "named", actorIs("named"))

	archive := filepath.Join(t.TempDir(), "copy.tar")
	from = seen.len()
	p.MustDocker("save", "copy:1", "-o", archive)
	expectImage(from, "save", "save copy:1", busyboxID)
	p.MustDocker("rmi", "copy:1")
	from = seen.len()
	p.MustDocker("load", "-i", archive)
	expectImage(from, "load", "load copy:1", busyboxID)

	from = seen.len()
	impID := p.ImportImage("imp:1", 1)
	expectImage(from, "import", "import imp:1", impID)

	p.MustDocker("tag", "imp:1", "registry:5000/imp:1")
	from = seen.len()
	p.MustDocker("push", "registry:5000/imp:1")
	expectImage(from, "push", "push registry:5000/imp:1", impID)

	from = seen.len()
	p.BuildKit(blobDockerfile(busybox, 1, 1), "-t", "bk:1")
	expectImage(from, "tag", "BuildKit build bk:1", imageID("bk:1"))

	from = seen.len()
	p.ClassicBuild(blobDockerfile(busybox, 2, 1), "-t", "cl:1")
	expectImage(from, "tag", "classic build cl:1", imageID("cl:1"))

	from = seen.len()
	p.MustDocker("rm", "-v", "c1")
	expect(from, events.ContainerEventType, "destroy", "c1", actorIs(c1ID))

	from = seen.len()
	p.MustDocker("rmi", "imp:1", "registry:5000/imp:1")
	if m, ok := expect(from, events.ImageEventType, "delete", "imp:1", actorIs(impID)); ok {
		t.Logf("image delete (imp:1): actor ID %q, attributes %v", m.Actor.ID, m.Actor.Attributes)
	}

	from = seen.len()
	p.MustDocker("volume", "rm", "named")
	expect(from, events.VolumeEventType, "destroy", "named", actorIs("named"))

	all := seen.quiet(5 * time.Second)
	for _, m := range all {
		if m.TimeNano <= 0 {
			t.Errorf("event %s %s %q has TimeNano %d", m.Type, m.Action, m.Actor.ID, m.TimeNano)
		}
	}

	replayCtx, cancel := context.WithTimeout(ctx, eventWait)
	defer cancel()
	replay := p.API.Events(replayCtx, client.EventsListOptions{Since: apiTime(start), Until: apiTime(time.Now()), Filters: typeFilter})
	replayed := false
	for done := false; !done; {
		select {
		case m := <-replay.Messages:
			if m.Type == events.ContainerEventType && m.Action == "create" && m.Actor.ID == c1ID {
				replayed = true
			}
		case err := <-replay.Err:
			if err != nil && !errors.Is(err, io.EOF) {
				t.Errorf("replaying events since %s: %v", apiTime(start), err)
			}
			done = true
		}
	}
	if !replayed {
		t.Errorf("a subscription with since=%s did not replay c1's create event", apiTime(start))
	}
}

func TestFactRegistryDigest(t *testing.T) {
	p, busybox := startFactPod(t)
	ctx := t.Context()
	digests := func(ref string) []string {
		t.Helper()
		r, err := p.API.ImageInspect(ctx, ref)
		if err != nil {
			t.Fatalf("inspecting image %s: %v", ref, err)
		}
		var out []string
		for _, d := range r.RepoDigests {
			if !strings.Contains(d, "<none>") {
				out = append(out, d)
			}
		}
		return out
	}

	p.MustDocker("rmi", busyboxImage, busybox)
	p.MustDocker("pull", busybox)
	if d := digests(busybox); len(d) < 1 {
		t.Errorf("pulled %s has no registry digest", busybox)
	}

	p.BuildKit(blobDockerfile(busybox, 1, 1), "-t", "bk:1")
	p.ClassicBuild(blobDockerfile(busybox, 2, 1), "-t", "cl:1")
	if d := digests("bk:1"); len(d) != 0 {
		t.Errorf("BuildKit-built bk:1 has registry digests %v, want none", d)
	}
	if d := digests("cl:1"); len(d) != 0 {
		t.Errorf("classic-built cl:1 has registry digests %v, want none", d)
	}

	p.ImportImage("imp:1", 1)
	if d := digests("imp:1"); len(d) != 0 {
		t.Errorf("imported imp:1 has registry digests %v, want none", d)
	}

	archive := filepath.Join(t.TempDir(), "cl.tar")
	p.MustDocker("save", "cl:1", "-o", archive)
	p.MustDocker("rmi", "cl:1")
	p.MustDocker("load", "-i", archive)
	if d := digests("cl:1"); len(d) != 0 {
		t.Errorf("loaded cl:1 has registry digests %v, want none", d)
	}

	p.MustDocker("tag", "bk:1", "registry:5000/bk:1")
	p.MustDocker("push", "registry:5000/bk:1")
	if d := digests("bk:1"); len(d) < 1 {
		t.Errorf("pushed bk:1 has no registry digest")
	}
}

func TestFactBuildCachePruneUntil(t *testing.T) {
	p, busybox := startFactPod(t)
	ctx := t.Context()
	for n := 1; n <= 3; n++ {
		if n > 1 {
			time.Sleep(3 * time.Second)
		}
		p.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	p.BuildKit(blobDockerfile(busybox, 4, 20), "-t", "shared:1")

	before := p.BuildCache()
	logBuildCache(t, "before pruning", before)
	for _, r := range before {
		if strings.Contains(r.Description, "blob-") && r.LastUsedAt == nil {
			t.Errorf("blob record %s (%q) has no LastUsedAt", r.ID, r.Description)
		}
	}
	b1, b2, b3 := blobRecord(t, before, 1), blobRecord(t, before, 2), blobRecord(t, before, 3)
	if b1.LastUsedAt == nil || b2.LastUsedAt == nil {
		t.FailNow()
	}
	cutoff := b1.LastUsedAt.Add(b2.LastUsedAt.Sub(*b1.LastUsedAt) / 2)

	r1, err := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		Filters: client.Filters{}.Add("until", apiTime(cutoff))})
	if err != nil {
		t.Fatalf("pruning build cache until %s: %v", apiTime(cutoff), err)
	}
	t.Logf("prune until %s deleted %v, reclaimed %d bytes", apiTime(cutoff), r1.Report.CachesDeleted, r1.Report.SpaceReclaimed)
	if !contains(r1.Report.CachesDeleted, b1.ID) {
		t.Errorf("prune until %s did not delete blob-1 (%s)", apiTime(cutoff), b1.ID)
	}
	after := ids(p.BuildCache())
	for _, r := range []build.CacheRecord{b2, b3} {
		if !after[r.ID] {
			t.Errorf("prune until %s removed %s (%q), used after the cutoff", apiTime(cutoff), r.ID, r.Description)
		}
	}
	byID := make(map[string]build.CacheRecord, len(before))
	for _, r := range before {
		byID[r.ID] = r
	}
	for _, id := range r1.Report.CachesDeleted {
		r, ok := byID[id]
		if !ok {
			t.Errorf("prune without all deleted %s, which the listing before pruning did not have", id)
			continue
		}
		if r.Shared || r.Type == "internal" || r.Type == "frontend" {
			t.Errorf("prune without all deleted %s (type %s, shared %t, %q)", id, r.Type, r.Shared, r.Description)
		}
	}

	now := time.Now()
	r2, err := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		All:     true,
		Filters: client.Filters{}.Add("until", apiTime(now))})
	if err != nil {
		t.Fatalf("pruning all build cache until %s: %v", apiTime(now), err)
	}
	t.Logf("prune all until %s deleted %v, reclaimed %d bytes", apiTime(now), r2.Report.CachesDeleted, r2.Report.SpaceReclaimed)
	left := p.BuildCache()
	logBuildCache(t, "after pruning all", left)
	for _, r := range left {
		if !r.InUse {
			t.Errorf("prune all until %s left unused record %s (type %s, shared %t, %q)", apiTime(now), r.ID, r.Type, r.Shared, r.Description)
		}
	}
}

// TestFactBuildCacheChain checks what tier 1 assumes about a chain of build
// steps: a record listed as an unused, unshared regular record last used
// before a bound is deleted by a prune with that bound, also when a later
// build used only the end of its chain.
func TestFactBuildCacheChain(t *testing.T) {
	p, busybox := startFactPod(t)
	ctx := t.Context()
	chain := func(steps int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "FROM %s\n", busybox)
		for n := 1; n <= steps; n++ {
			fmt.Fprintf(&b, "RUN echo chain-%d > /chain-%d\n", n, n)
		}
		return b.String()
	}
	p.BuildKit(chain(3), "--output", "type=cacheonly")
	time.Sleep(3 * time.Second)
	bound := time.Now()
	time.Sleep(3 * time.Second)
	p.BuildKit(chain(4), "--output", "type=cacheonly")

	before := p.BuildCache()
	logBuildCache(t, "after the second build", before)
	var steps, old []build.CacheRecord
	for _, r := range before {
		if !strings.Contains(r.Description, "chain-") {
			continue
		}
		steps = append(steps, r)
		t.Logf("chain record %s parents=%v %q", r.ID, r.Parents, r.Description)
		if r.Type == "regular" && !r.InUse && !r.Shared && r.LastUsedAt != nil && r.LastUsedAt.Before(bound) {
			old = append(old, r)
		}
	}
	if len(steps) < 4 {
		t.Fatalf("found %d build cache records for the chain steps, want at least 4", len(steps))
	}
	if len(old) == 0 {
		t.Logf("no chain record kept a last use before %s: using the end of a chain renews the whole chain", apiTime(bound))
	}

	res, err := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		Filters: client.Filters{}.Add("until", apiTime(bound))})
	if err != nil {
		t.Fatalf("pruning build cache until %s: %v", apiTime(bound), err)
	}
	t.Logf("prune until %s deleted %v", apiTime(bound), res.Report.CachesDeleted)
	for _, r := range old {
		if !contains(res.Report.CachesDeleted, r.ID) {
			t.Errorf("record %s (%q, parents %v) is listed as unused and last used at %s, before the bound, but the prune kept it: "+
				"tier 1 queues it by that time and its prune deletes nothing until the records built on it are gone",
				r.ID, r.Description, r.Parents, r.LastUsedAt.Format(time.RFC3339Nano))
		}
	}
	for _, r := range steps {
		if r.LastUsedAt != nil && r.LastUsedAt.After(bound) && contains(res.Report.CachesDeleted, r.ID) {
			t.Errorf("prune until %s deleted %s (%q), used after the bound", apiTime(bound), r.ID, r.Description)
		}
	}
}

func TestFactBuildCachePruneBound(t *testing.T) {
	p, busybox := startFactPod(t)
	ctx := t.Context()
	for n := 1; n <= 6; n++ {
		if n > 1 {
			time.Sleep(time.Second)
		}
		p.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}

	before := p.BuildCache()
	logBuildCache(t, "before pruning", before)
	var total int64
	for _, r := range before {
		if !r.Shared {
			total += r.Size
		}
	}
	b1, b6 := blobRecord(t, before, 1), blobRecord(t, before, 6)

	now := time.Now()
	bound := total - 45<<20
	r, err := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		MaxUsedSpace: bound,
		Filters:      client.Filters{}.Add("until", apiTime(now))})
	if err != nil {
		t.Fatalf("pruning build cache to %d bytes: %v", bound, err)
	}
	t.Logf("unshared total %d bytes; prune to %d bytes until %s deleted %v, reclaimed %d bytes",
		total, bound, apiTime(now), r.Report.CachesDeleted, r.Report.SpaceReclaimed)
	if !contains(r.Report.CachesDeleted, b1.ID) {
		t.Errorf("prune to %d bytes did not delete the oldest record blob-1 (%s)", bound, b1.ID)
	}
	if !ids(p.BuildCache())[b6.ID] {
		t.Errorf("prune to %d bytes removed the newest record blob-6 (%s); it did not stop at the bound", bound, b6.ID)
	}
	if r.Report.SpaceReclaimed < 40<<20 {
		t.Errorf("prune to %d bytes reclaimed %d bytes, want at least %d", bound, r.Report.SpaceReclaimed, 40<<20)
	}
}

func TestFactBackstopInert(t *testing.T) {
	env := NewEnv(t)
	probe := env.StartPod(t, PodOptions{Env: cleanerOff})
	_, total := probe.Disk()
	reserve := probe.Reserved()
	probe.Stop(30 * time.Second)

	level := total/20 + reserve
	t.Logf("data root total %d bytes, root reserve %d bytes, minFreeSpace %d bytes", total, reserve, level)
	daemonJSON := strings.TrimSuffix(DefaultDaemonJSON, "}") +
		fmt.Sprintf(`,"builder":{"gc":{"enabled":true,"policy":[{"all":true,"minFreeSpace":"%d","maxUsedSpace":"%d"}]}}}`, level, total)
	p := env.StartPod(t, PodOptions{Env: cleanerOff, DaemonJSON: daemonJSON})
	busybox := p.SeedBusybox()

	for n := 1; n <= 4; n++ {
		p.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	records := p.BuildCache()
	logBuildCache(t, "phase A", records)
	var unused []string
	for _, r := range records {
		if !r.InUse {
			unused = append(unused, r.ID)
		}
	}
	time.Sleep(90 * time.Second)
	listed := ids(p.BuildCache())
	var removed []string
	for _, id := range unused {
		if !listed[id] {
			removed = append(removed, id)
		}
	}
	if len(removed) > 0 {
		t.Errorf("phase A: free space above minFreeSpace %d, yet BuildKit's collector removed %v\n%s", level, removed, p.Logs())
	}

	free, total := p.Disk()
	ballastMiB := (free - total*3/100) >> 20
	if ballastMiB <= 0 {
		t.Fatalf("phase B: only %d bytes free of %d, cannot leave 3%% free", free, total)
	}
	p.Exec("dd", "if=/dev/zero", "of=/var/lib/docker/it-ballast", "bs=1M", fmt.Sprintf("count=%d", ballastMiB))
	freeAfter, _ := p.Disk()
	t.Logf("phase B: wrote %d MiB of ballast; available %d of %d bytes, free including the root reserve %d, minFreeSpace %d",
		ballastMiB, freeAfter, total, freeAfter+p.Reserved(), level)
	p.BuildKit(blobDockerfile(busybox, 5, 1), "--output", "type=cacheonly")
	built := time.Now()
	Eventually(t, 150*time.Second, "backstop removes build cache", func() bool {
		listed := ids(p.BuildCache())
		for _, id := range unused {
			if !listed[id] {
				return true
			}
		}
		return false
	})
	freeFinal, _ := p.Disk()
	t.Logf("phase B: BuildKit's collector removed build cache %s after the build; free now %d bytes", time.Since(built).Round(time.Second), freeFinal)
}

func blobRecord(t *testing.T, records []build.CacheRecord, n int) build.CacheRecord {
	t.Helper()
	marker := fmt.Sprintf("blob-%d", n)
	var found []build.CacheRecord
	for _, r := range records {
		if strings.Contains(r.Description, marker) {
			found = append(found, r)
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
	for _, r := range records {
		lastUsed := "nil"
		if r.LastUsedAt != nil {
			lastUsed = r.LastUsedAt.Format(time.RFC3339Nano)
		} else {
			noLastUse++
		}
		t.Logf("%s: %s type=%s inUse=%t shared=%t size=%d lastUsed=%s %q", label, r.ID, r.Type, r.InUse, r.Shared, r.Size, lastUsed, r.Description)
	}
	t.Logf("%s: %d build cache records, %d with nil LastUsedAt", label, len(records), noLastUse)
}

func ids(records []build.CacheRecord) map[string]bool {
	out := make(map[string]bool, len(records))
	for _, r := range records {
		out[r.ID] = true
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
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

func watchEvents(t *testing.T, p *Pod, opts client.EventsListOptions) *eventLog {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	res := p.API.Events(ctx, opts)
	l := &eventLog{last: time.Now()}
	go func() {
		for {
			select {
			case m := <-res.Messages:
				l.mu.Lock()
				l.msgs = append(l.msgs, m)
				l.last = time.Now()
				l.mu.Unlock()
			case err := <-res.Err:
				l.mu.Lock()
				l.err = err
				l.mu.Unlock()
				return
			}
		}
	}()
	return l
}

func (l *eventLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.msgs)
}

func (l *eventLog) await(from int, match func(events.Message) bool) (events.Message, bool) {
	deadline := time.Now().Add(eventWait)
	for next := from; ; {
		l.mu.Lock()
		msgs, err := l.msgs[next:], l.err
		l.mu.Unlock()
		for _, m := range msgs {
			if match(m) {
				return m, true
			}
		}
		next += len(msgs)
		if err != nil || time.Now().After(deadline) {
			return events.Message{}, false
		}
		time.Sleep(pollInterval)
	}
}

func (l *eventLog) quiet(d time.Duration) []events.Message {
	for {
		l.mu.Lock()
		idle, err := time.Since(l.last), l.err
		l.mu.Unlock()
		if idle >= d || err != nil {
			break
		}
		time.Sleep(pollInterval)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]events.Message(nil), l.msgs...)
}

func (l *eventLog) dump(from int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var b strings.Builder
	for _, m := range l.msgs[from:] {
		fmt.Fprintf(&b, "  %s %s %q %v\n", m.Type, m.Action, m.Actor.ID, m.Actor.Attributes)
	}
	if l.err != nil {
		fmt.Fprintf(&b, "  stream error: %v\n", l.err)
	}
	return b.String()
}

// TestFactBuildKitBaseImage pins what the usage log can see of an image used
// only as the FROM base of a BuildKit build, and what evicting it costs.
func TestFactBuildKitBaseImage(t *testing.T) {
	p, busybox := startFactPod(t)
	ctx := t.Context()
	p.MustDocker("rmi", busyboxImage, busybox)
	p.MustDocker("pull", busybox)
	base, err := p.API.ImageInspect(ctx, busybox)
	if err != nil {
		t.Fatalf("inspecting %s: %v", busybox, err)
	}
	baseID := base.ID
	dockerfile := blobDockerfile(busybox, 1, 1)

	typeFilter := client.Filters{}.Add("type", "container", "image", "volume")
	seen := watchEvents(t, p, client.EventsListOptions{Filters: typeFilter})
	before := seen.len()
	p.BuildKit(dockerfile, "--output", "type=cacheonly")
	during := seen.quiet(5 * time.Second)[before:]
	for _, m := range during {
		t.Logf("event during the first build: %s %s %q %v", m.Type, m.Action, m.Actor.ID, m.Actor.Attributes)
		if m.Type == events.ContainerEventType {
			t.Errorf("the BuildKit build emitted container event %s %q", m.Action, m.Actor.ID)
		}
		if m.Type == events.ImageEventType && (m.Actor.ID == baseID || m.Actor.ID == busybox || m.Actor.Attributes["name"] == busybox) {
			t.Errorf("the BuildKit build emitted image event %s for its base %s", m.Action, busybox)
		}
	}
	probe := seen.len()
	p.MustDocker("volume", "create", "probe")
	if _, ok := seen.await(probe, func(m events.Message) bool { return m.Type == events.VolumeEventType && m.Actor.ID == "probe" }); !ok {
		t.Fatalf("the event stream did not see volume probe being created, so its silence during the build proves nothing:\n%s", seen.dump(before))
	}

	if _, err := p.API.ImageRemove(ctx, baseID, client.ImageRemoveOptions{Force: true, PruneChildren: true}); err != nil {
		t.Fatalf("removing the base image %s by ID with force: %v", baseID, err)
	}
	if _, err := p.API.ImageInspect(ctx, baseID); err == nil {
		t.Fatalf("the base image %s is still there after its removal", baseID)
	}
	before = seen.len()
	p.BuildKit(dockerfile, "--output", "type=cacheonly")
	for _, m := range seen.quiet(5 * time.Second)[before:] {
		t.Logf("event during the build after the removal: %s %s %q %v", m.Type, m.Action, m.Actor.ID, m.Actor.Attributes)
	}
	_, err = p.API.ImageInspect(ctx, baseID)
	t.Logf("after the second build the base image is listed again: %t", err == nil)
}
