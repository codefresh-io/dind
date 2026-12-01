//go:build integration

// Eviction scenarios in a dind container that runs the image as shipped: what the cleaner
// removes as the disk fills, in which order, and what it keeps.

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	mib         = 1 << 20
	cleanerWait = 90 * time.Second
	settleQuiet = 5 * time.Second
)

type levels struct{ total, min, target, emergency int64 }

func levelsOf(dind *DindContainer) levels {
	dind.t.Helper()
	_, total := dind.Disk()
	return levels{total: total, min: total * 20 / 100, target: total * 25 / 100, emergency: total * 10 / 100}
}

func free(dind *DindContainer) int64 {
	dind.t.Helper()
	freeBytes, _ := dind.Disk()
	return freeBytes
}

// fill imports img-01, img-02, ... until free space is below the given
// level and returns their IDs in import order. Docker dates an import to the
// second, and with no usage log that date is the only order between them, so
// each import waits a second after the previous one.
func fill(dind *DindContainer, below int64) []string {
	dind.t.Helper()
	var ids []string
	for free(dind) >= below {
		if len(ids) > 0 {
			time.Sleep(time.Second)
		}
		ids = append(ids, dind.ImportImage(fmt.Sprintf("img-%02d", len(ids)+1), fillerMiB))
	}
	dind.t.Logf("dind container %s: imported img-01..img-%02d, %d bytes free", dind.Name, len(ids), free(dind))
	return ids
}

// absent runs an inspect command and reports whether the object does not
// exist. Any other error fails the test, so a daemon or transport error never
// passes for an eviction.
func isAbsent(dind *DindContainer, args ...string) bool {
	dind.t.Helper()
	_, err := dind.Docker(args...)
	if err == nil {
		return false
	}
	if strings.Contains(strings.ToLower(err.Error()), "no such") {
		return true
	}
	dind.t.Fatalf("dind container %s: %v", dind.Name, err)
	return false
}

func has(dind *DindContainer, ref string) bool {
	dind.t.Helper()
	return !isAbsent(dind, "image", "inspect", ref)
}

func imageIDOf(dind *DindContainer, ref string) string {
	dind.t.Helper()
	return dind.MustDocker("image", "inspect", "-f", "{{.Id}}", ref)
}

func createdOf(dind *DindContainer, ref string) time.Time {
	dind.t.Helper()
	out := dind.MustDocker("image", "inspect", "-f", "{{.Created}}", ref)
	created, err := time.Parse(time.RFC3339Nano, out)
	if err != nil {
		dind.t.Fatalf("dind container %s: image %s has Created %q: %v", dind.Name, ref, out, err)
	}
	return created
}

// settle waits until no eviction has been logged for settleQuiet, so a pass
// that has met the level being waited for has also reached its target.
func settle(t *testing.T, dind *DindContainer) []Eviction {
	t.Helper()
	evictions := dind.Evictions()
	quietSince := time.Now()
	Eventually(t, cleanerWait, "the cleaner to stop evicting", func() bool {
		now := dind.Evictions()
		if len(now) != len(evictions) {
			evictions, quietSince = now, time.Now()
		}
		return time.Since(quietSince) >= settleQuiet
	})
	return evictions
}

func saveLogsOnFailure(t *testing.T, dindContainers ...*DindContainer) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, dind := range dindContainers {
			path := filepath.Join(os.TempDir(), dind.Name+".log")
			if err := os.WriteFile(path, []byte(dind.Logs()), 0o644); err != nil {
				t.Logf("writing the log of dind container %s: %v", dind.Name, err)
				continue
			}
			t.Logf("log of dind container %s: %s", dind.Name, path)
		}
	})
}

func checkLastUsedNonDecreasing(t *testing.T, evictions []Eviction) {
	t.Helper()
	for i := 1; i < len(evictions); i++ {
		if evictions[i].LastUsed.Before(evictions[i-1].LastUsed) {
			t.Errorf("eviction %d (%s %s, last used %s) is older than eviction %d (%s %s, last used %s)",
				i, evictions[i].Kind, evictions[i].ID, evictions[i].LastUsed, i-1, evictions[i-1].Kind, evictions[i-1].ID, evictions[i-1].LastUsed)
		}
	}
}

func indexOf(evictions []Eviction, match func(Eviction) bool) int {
	return slices.IndexFunc(evictions, match)
}

func evictionOf(id string) func(Eviction) bool {
	return func(eviction Eviction) bool { return eviction.ID == id }
}

func logEvictions(t *testing.T, evictions []Eviction) {
	t.Helper()
	for i, eviction := range evictions {
		t.Logf("eviction %d: kind=%s id=%s tier=%d reason=%s last_used=%s dry_run=%t",
			i, eviction.Kind, eviction.ID, eviction.Tier, eviction.Reason, eviction.LastUsed.Format(time.RFC3339Nano), eviction.DryRun)
	}
}

// fillerContainer starts a container that writes to the volume work until
// free space would be endBelow bytes under the emergency level, then sleeps.
func fillerContainer(dind *DindContainer, busybox string, levels levels, endBelow int64) {
	dind.t.Helper()
	megabytes := (free(dind) - levels.emergency + endBelow) / mib
	dind.t.Logf("dind container %s: filler writes %d MiB to volume work", dind.Name, megabytes)
	dind.MustDocker("run", "-d", "--name", "filler", "-v", "work:/work", busybox,
		"sh", "-c", fmt.Sprintf("dd if=/dev/zero of=/work/fill bs=1M count=%d; sleep 3600", megabytes))
}

func TestScenarioEvictsLeastRecentlyUsed(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, first)
	busybox := first.SeedBusybox()
	first.MustDocker("volume", "create", "old-vol")
	first.MustDocker("run", "--name", "writer", "-v", "old-vol:/data", busybox,
		"dd", "if=/dev/urandom", "of=/data/blob", "bs=1M", fmt.Sprintf("count=%d", fillerMiB))
	first.MustDocker("rm", "writer")
	first.ImportImage("pinned:1", fillerMiB)
	levels := levelsOf(first)
	imgs := fill(first, levels.min+80*mib)
	last := fmt.Sprintf("img-%02d", len(imgs))
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_KEEP_IMAGES": "pinned:*"}})
	saveLogsOnFailure(t, second)
	second.MustDocker("tag", "img-01", "keep:1")
	for n := 1; n <= 3; n++ {
		second.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(second) >= levels.min })
	evictions := settle(t, second)
	logEvictions(t, evictions)

	for _, ref := range []string{"img-01", "pinned:1", last, "new-1", "new-2", "new-3"} {
		if !has(second, ref) {
			t.Errorf("%s was evicted", ref)
		}
	}
	if has(second, "img-02") {
		t.Error("img-02, the least recently used unpinned image, is still there")
	}
	if !isAbsent(second, "volume", "inspect", "old-vol") {
		t.Error("volume old-vol is still there")
	}
	for i, eviction := range evictions {
		if eviction.Tier != 1 || eviction.Reason != "below-min-free" {
			t.Errorf("eviction %d (%s %s) has tier %d and reason %s, want tier 1 and below-min-free", i, eviction.Kind, eviction.ID, eviction.Tier, eviction.Reason)
		}
	}
	if indexOf(evictions, func(eviction Eviction) bool { return eviction.Kind == "volume" && eviction.ID == "old-vol" }) < 0 {
		t.Error("no eviction of volume old-vol")
	}
	checkLastUsedNonDecreasing(t, evictions)
}

func TestScenarioFullVolumeAtStart(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_DISABLED": "true"}})
	levels := levelsOf(first)
	imgs := fill(first, levels.emergency+20*mib)
	last := fmt.Sprintf("img-%02d", len(imgs))
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, second)
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(second) >= levels.min })
	logEvictions(t, settle(t, second))

	if has(second, "img-01") {
		t.Error("img-01, the oldest image, is still there")
	}
	if !has(second, last) {
		t.Errorf("%s, the newest image, was evicted", last)
	}
	logs := second.Logs()
	started := strings.Index(logs, "dockerd has been started")
	evicted := strings.Index(logs, "msg=evicted")
	if started < 0 || evicted < 0 || evicted < started {
		t.Errorf("\"dockerd has been started\" (at %d) does not come before the first msg=evicted (at %d)", started, evicted)
	}
}

func TestScenarioMountedVolumeFillsMidRun(t *testing.T) {
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, dind)
	busybox := dind.SeedBusybox()
	for n := 1; n <= 6; n++ {
		ref := fmt.Sprintf("p-%d", n)
		dind.ImportImage(ref, fillerMiB)
		dind.PushPull(ref)
	}
	levels := levelsOf(dind)
	fillerContainer(dind, busybox, levels, 30*mib)

	Eventually(t, cleanerWait, "a tier-2 emergency eviction", func() bool {
		return indexOf(dind.Evictions(), func(eviction Eviction) bool { return eviction.Tier == 2 && eviction.Reason == "emergency" }) >= 0
	})
	evictions := settle(t, dind)
	logEvictions(t, evictions)

	if _, err := dind.Docker("volume", "inspect", "work"); err != nil {
		t.Errorf("volume work is gone: %v", err)
	}
	if running, err := dind.Docker("inspect", "-f", "{{.State.Running}}", "filler"); err != nil || running != "true" {
		t.Errorf("container filler is not running: %q, %v", running, err)
	}
	if !has(dind, busybox) {
		t.Errorf("%s, the image of the running filler, was evicted", busybox)
	}
	for i, eviction := range evictions {
		if eviction.ID == "work" {
			t.Errorf("eviction %d removed volume work", i)
		}
		if eviction.Tier != 2 || (eviction.Kind != "image" && eviction.Kind != "build-cache") {
			t.Errorf("eviction %d (%s %s) has tier %d, want tier 2 and kind image or build-cache", i, eviction.Kind, eviction.ID, eviction.Tier)
		}
	}
}

func TestScenarioBuildCacheInQueue(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, first)
	busybox := first.SeedBusybox()
	old1 := first.ImportImage("old-1", fillerMiB)
	first.BuildKit(blobDockerfile(busybox, 1, 40), "--output", "type=cacheonly")
	first.ClassicBuild(fmt.Sprintf("FROM %s\nRUN dd if=/dev/urandom of=/a bs=1M count=40\nRUN dd if=/dev/urandom of=/b bs=1M count=40\n", busybox), "-t", "cl:1")
	busyboxID := imageIDOf(first, busybox)
	var clLayers []string
	for _, id := range strings.Fields(first.MustDocker("history", "-q", "--no-trunc", "cl:1")) {
		if id != "<missing>" && id != busyboxID {
			clLayers = append(clLayers, id)
		}
	}
	if len(clLayers) != 2 {
		t.Fatalf("cl:1 has layer images %v, want its leaf and the image of its first RUN", clLayers)
	}
	levels := levelsOf(first)
	imgs := fill(first, levels.min+80*mib)
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, second)
	for n := 1; n <= 3; n++ {
		second.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(second) >= levels.min })
	evictions := settle(t, second)
	logEvictions(t, evictions)

	isCache := func(eviction Eviction) bool { return eviction.Kind == "build-cache" }
	firstCache := indexOf(evictions, isCache)
	if i := indexOf(evictions, evictionOf(old1)); i < 0 || firstCache >= 0 && i > firstCache {
		t.Errorf("old-1 (%s) is eviction %d, want it evicted before the first build-cache eviction (%d)", old1, i, firstCache)
	}
	firstTier1Cache := indexOf(evictions, func(eviction Eviction) bool { return isCache(eviction) && eviction.Tier == 1 })
	firstFiller := indexOf(evictions, func(eviction Eviction) bool { return slices.Contains(imgs, eviction.ID) })
	if firstTier1Cache < 0 {
		t.Error("no tier-1 build-cache eviction")
	} else if firstFiller >= 0 && firstFiller < firstTier1Cache {
		t.Errorf("an img-NN eviction (%d) comes before the first tier-1 build-cache eviction (%d)", firstFiller, firstTier1Cache)
	}
	checkLastUsedNonDecreasing(t, evictions)

	if !has(second, "cl:1") {
		listed := strings.Fields(second.MustDocker("images", "-a", "-q", "--no-trunc"))
		for _, id := range clLayers {
			if slices.Contains(listed, id) {
				t.Errorf("cl:1 was evicted, but its layer image %s is still listed", id)
			}
		}
	}
}

func TestScenarioSecondPodSeesUsageLog(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, first)
	var imported []string
	for n := 1; n <= 3; n++ {
		if n > 1 {
			time.Sleep(time.Second)
		}
		imported = append(imported, first.ImportImage(fmt.Sprintf("a-%d", n), fillerMiB))
	}
	a2 := imported[1]
	if c1, c2 := createdOf(first, "a-1"), createdOf(first, "a-2"); !c1.Before(c2) {
		t.Fatalf("a-1 was created at %s, not before a-2 at %s", c1, c2)
	}
	first.MustDocker("tag", "a-1", "again:1")
	levels := levelsOf(first)
	fill(first, levels.min+80*mib)
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, second)
	for n := 1; n <= 3; n++ {
		second.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(second) >= levels.min })
	evictions := settle(t, second)
	logEvictions(t, evictions)

	if len(evictions) == 0 {
		t.Fatal("no evictions")
	}
	if evictions[0].ID != a2 {
		t.Errorf("the first eviction is %s %s, want a-2 (%s)", evictions[0].Kind, evictions[0].ID, a2)
	}
}

// The startup sweep must see every use since the pod start: volume work is
// old in the state file but was mounted in this dind container, and the
// cleaner starts after that mount, so only the replay of the events since the
// pod start protects it.
func TestScenarioStartupSweepSeesThisPodsUses(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff})
	busybox := first.SeedBusybox()
	var old []string
	for n := 1; n <= 3; n++ {
		old = append(old, first.ImportImage(fmt.Sprintf("old-%d", n), 1))
	}
	first.MustDocker("volume", "create", "work")
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff})
	saveLogsOnFailure(t, second)
	longAgo := time.Now().Add(-1000 * time.Hour).UTC()
	state := struct {
		Version  int                  `json:"version"`
		PodStart time.Time            `json:"podStart"`
		Images   map[string]time.Time `json:"images"`
		Volumes  map[string]time.Time `json:"volumes"`
	}{Version: 1, PodStart: longAgo, Images: map[string]time.Time{}, Volumes: map[string]time.Time{"work": longAgo}}
	for _, id := range old {
		state.Images[id] = longAgo
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hostDocker(bytes.NewReader(data), "exec", "-i", second.Name, "sh", "-c",
		"mkdir -p "+filepath.Dir(binaryStatePath)+" && cat > "+binaryStatePath); err != nil {
		t.Fatalf("dind container %s: writing %s: %v", second.Name, binaryStatePath, err)
	}
	second.MustDocker("run", "--rm", "-v", "work:/work", busybox, "true")

	run := startBinary(t, second, "CLEANER_MAX_UNUSED_AGE_HOURS=24", podStartOf(t, second))
	run.waitLog(cleanerStartedMsg, func(log string) bool { return strings.Contains(log, cleanerStartedMsg) })
	log := run.log()
	t.Logf("cleaner log:\n%s", log)
	evictions := parseEvictions(t, log)

	for n, id := range old {
		if has(second, id) {
			t.Errorf("old-%d (%s), unused for 1000 hours, was not removed by the startup sweep", n+1, id)
		}
		if i := indexOf(evictions, evictionOf(id)); i < 0 || evictions[i].Reason != "age-limit" {
			t.Errorf("old-%d (%s) has no eviction with reason age-limit", n+1, id)
		}
	}
	if isAbsent(second, "volume", "inspect", "work") {
		t.Error("volume work, mounted in this dind container before the cleaner started, was removed")
	}
	if i := indexOf(evictions, evictionOf("work")); i >= 0 {
		t.Errorf("eviction %d removed volume work", i)
	}
}

func TestScenarioDryRun(t *testing.T) {
	env := NewEnv(t)
	first := env.StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_DISABLED": "true"}})
	levels := levelsOf(first)
	fill(first, levels.min-40*mib)
	images := strings.Fields(first.MustDocker("images", "-q"))
	slices.Sort(images)
	oldFile := statDir + "/last_cleaned_ts"
	first.Exec("touch", oldFile)
	freeA := free(first)
	first.Stop(30 * time.Second)

	second := env.StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_DRY_RUN": "1"}})
	saveLogsOnFailure(t, second)
	Eventually(t, cleanerWait, "a dry-run eviction", func() bool { return len(second.Evictions()) > 0 })
	time.Sleep(15 * time.Second)
	evictions := second.Evictions()
	for i, eviction := range evictions {
		if !eviction.DryRun {
			t.Errorf("eviction %d (%s %s) is not a dry run", i, eviction.Kind, eviction.ID)
		}
	}
	imagesB := strings.Fields(second.MustDocker("images", "-q"))
	slices.Sort(imagesB)
	if !slices.Equal(images, imagesB) {
		t.Errorf("images changed under dry run:\n before %v\n after  %v", images, imagesB)
	}
	if drift := free(second) - freeA; drift < -5*mib || drift > 5*mib {
		t.Errorf("free space changed by %d bytes under dry run, want within 5 MiB", drift)
	}
	if args := dockerdArgs(t, second); !strings.Contains(args, "--config-file "+mountedDaemonJSON) {
		t.Errorf("dockerd does not use %s under dry run: %s", mountedDaemonJSON, args)
	}
	if second.Exists(generatedDaemonJSON) {
		t.Errorf("%s exists under dry run:\n%s", generatedDaemonJSON, second.Exec("cat", generatedDaemonJSON))
	}
	if logs := second.Logs(); !strings.Contains(logs, "would add the BuildKit low-space GC rule") || !strings.Contains(logs, "minFreeSpace") {
		t.Errorf("the log does not show the builder.gc section a real run would add:\n%s", logs)
	}
	if !second.Exists(oldFile) {
		t.Errorf("%s was deleted under dry run", oldFile)
	}
}

func TestScenarioLowSpaceRuleStaysInert(t *testing.T) {
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, dind)
	busybox := dind.SeedBusybox()
	for n := 1; n <= 4; n++ {
		dind.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	var unused []string
	for _, record := range dind.BuildCache() {
		if !record.InUse {
			unused = append(unused, record.ID)
		}
	}
	if len(unused) == 0 {
		t.Fatal("the builds left no build cache record that is not in use")
	}
	time.Sleep(90 * time.Second)
	listed := ids(dind.BuildCache())
	for _, id := range unused {
		if !listed[id] {
			t.Errorf("build cache record %s was removed", id)
		}
	}
	if evictions := dind.Evictions(); len(evictions) != 0 {
		logEvictions(t, evictions)
		t.Errorf("the cleaner evicted %d items, want none", len(evictions))
	}
}

func TestScenarioUnpushedImageOutlives(t *testing.T) {
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{})
	saveLogsOnFailure(t, dind)
	busybox := dind.SeedBusybox()
	// l-1 is the least recently used item and held is older than the pulled
	// images, so a plain oldest-first queue would fail this test.
	dind.ClassicBuild(blobDockerfile(busybox, 2, fillerMiB), "-t", "l-1")
	l1ID := imageIDOf(dind, "l-1")
	dind.ClassicBuild(blobDockerfile(busybox, 1, fillerMiB), "-t", "h-1")
	h1 := dind.PushPull("h-1")
	h1ID := imageIDOf(dind, h1)
	dind.MustDocker("run", "--name", "held", h1, "true")
	heldID := dind.MustDocker("inspect", "-f", "{{.Id}}", "held")
	var pulled, pulledIDs []string
	for n := 1; n <= 2; n++ {
		ref := fmt.Sprintf("p-%d", n)
		dind.ImportImage(ref, fillerMiB)
		remote := dind.PushPull(ref)
		pulled = append(pulled, remote)
		pulledIDs = append(pulledIDs, imageIDOf(dind, remote))
	}
	levels := levelsOf(dind)
	fillerContainer(dind, busybox, levels, 50*mib)

	Eventually(t, cleanerWait, "p-1, p-2, container held and h-1 to be evicted", func() bool {
		if has(dind, pulled[0]) || has(dind, pulled[1]) || has(dind, h1) {
			return false
		}
		return isAbsent(dind, "container", "inspect", "held")
	})
	if !has(dind, "l-1") {
		t.Error("l-1, built in this build and not pushed, was evicted")
	}
	evictions := settle(t, dind)
	logEvictions(t, evictions)

	held, image := indexOf(evictions, evictionOf(heldID)), indexOf(evictions, evictionOf(h1ID))
	for n, id := range pulledIDs {
		if i := indexOf(evictions, evictionOf(id)); i < 0 || held >= 0 && i > held {
			t.Errorf("p-%d (%s) is eviction %d, want it evicted before container held (%d)", n+1, id, i, held)
		}
	}
	if held < 0 || image < 0 || held > image {
		t.Errorf("container held is eviction %d and its image h-1 is eviction %d, want the container first", held, image)
	}
	if i := indexOf(evictions, evictionOf(l1ID)); i >= 0 {
		t.Errorf("eviction %d removed l-1 (%s)", i, l1ID)
	}
}
