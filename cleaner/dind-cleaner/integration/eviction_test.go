//go:build integration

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

func levelsOf(p *Pod) levels {
	p.t.Helper()
	_, total := p.Disk()
	return levels{total: total, min: total * 20 / 100, target: total * 25 / 100, emergency: total * 10 / 100}
}

func free(p *Pod) int64 {
	p.t.Helper()
	f, _ := p.Disk()
	return f
}

// fill imports img-01, img-02, ... until free space is below the given
// level and returns their IDs in import order. Docker dates an import to the
// second, and with no usage log that date is the only order between them, so
// each import waits a second after the previous one.
func fill(p *Pod, below int64) []string {
	p.t.Helper()
	var ids []string
	for free(p) >= below {
		if len(ids) > 0 {
			time.Sleep(time.Second)
		}
		ids = append(ids, p.ImportImage(fmt.Sprintf("img-%02d", len(ids)+1), fillerMiB))
	}
	p.t.Logf("pod %s: imported img-01..img-%02d, %d bytes free", p.Name, len(ids), free(p))
	return ids
}

// absent runs an inspect command and reports whether the object does not
// exist. Any other error fails the test, so a daemon or transport error never
// passes for an eviction.
func absent(p *Pod, args ...string) bool {
	p.t.Helper()
	_, err := p.Docker(args...)
	if err == nil {
		return false
	}
	if strings.Contains(strings.ToLower(err.Error()), "no such") {
		return true
	}
	p.t.Fatalf("pod %s: %v", p.Name, err)
	return false
}

func has(p *Pod, ref string) bool {
	p.t.Helper()
	return !absent(p, "image", "inspect", ref)
}

func imageIDOf(p *Pod, ref string) string {
	p.t.Helper()
	return p.MustDocker("image", "inspect", "-f", "{{.Id}}", ref)
}

func createdOf(p *Pod, ref string) time.Time {
	p.t.Helper()
	out := p.MustDocker("image", "inspect", "-f", "{{.Created}}", ref)
	created, err := time.Parse(time.RFC3339Nano, out)
	if err != nil {
		p.t.Fatalf("pod %s: image %s has Created %q: %v", p.Name, ref, out, err)
	}
	return created
}

// settle waits until no eviction has been logged for settleQuiet, so a pass
// that has met the level being waited for has also reached its target.
func settle(t *testing.T, p *Pod) []Eviction {
	t.Helper()
	evs := p.Evictions()
	quietSince := time.Now()
	Eventually(t, cleanerWait, "the cleaner to stop evicting", func() bool {
		now := p.Evictions()
		if len(now) != len(evs) {
			evs, quietSince = now, time.Now()
		}
		return time.Since(quietSince) >= settleQuiet
	})
	return evs
}

func saveLogsOnFailure(t *testing.T, pods ...*Pod) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, p := range pods {
			path := filepath.Join(os.TempDir(), p.Name+".log")
			if err := os.WriteFile(path, []byte(p.Logs()), 0o644); err != nil {
				t.Logf("writing the log of pod %s: %v", p.Name, err)
				continue
			}
			t.Logf("log of pod %s: %s", p.Name, path)
		}
	})
}

func checkLastUsedNonDecreasing(t *testing.T, evs []Eviction) {
	t.Helper()
	for i := 1; i < len(evs); i++ {
		if evs[i].LastUsed.Before(evs[i-1].LastUsed) {
			t.Errorf("eviction %d (%s %s, last used %s) is older than eviction %d (%s %s, last used %s)",
				i, evs[i].Kind, evs[i].ID, evs[i].LastUsed, i-1, evs[i-1].Kind, evs[i-1].ID, evs[i-1].LastUsed)
		}
	}
}

func indexOf(evs []Eviction, match func(Eviction) bool) int {
	return slices.IndexFunc(evs, match)
}

func evictionOf(id string) func(Eviction) bool {
	return func(e Eviction) bool { return e.ID == id }
}

func logEvictions(t *testing.T, evs []Eviction) {
	t.Helper()
	for i, e := range evs {
		t.Logf("eviction %d: kind=%s id=%s tier=%d reason=%s last_used=%s dry_run=%t",
			i, e.Kind, e.ID, e.Tier, e.Reason, e.LastUsed.Format(time.RFC3339Nano), e.DryRun)
	}
}

// fillerContainer starts a container that writes to the volume work until
// free space would be endBelow bytes under the emergency level, then sleeps.
func fillerContainer(p *Pod, busybox string, lv levels, endBelow int64) {
	p.t.Helper()
	n := (free(p) - lv.emergency + endBelow) / mib
	p.t.Logf("pod %s: filler writes %d MiB to volume work", p.Name, n)
	p.MustDocker("run", "-d", "--name", "filler", "-v", "work:/work", busybox,
		"sh", "-c", fmt.Sprintf("dd if=/dev/zero of=/work/fill bs=1M count=%d; sleep 3600", n))
}

func TestScenarioEvictsLeastRecentlyUsed(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, a)
	busybox := a.SeedBusybox()
	a.MustDocker("volume", "create", "old-vol")
	a.MustDocker("run", "--name", "writer", "-v", "old-vol:/data", busybox,
		"dd", "if=/dev/urandom", "of=/data/blob", "bs=1M", fmt.Sprintf("count=%d", fillerMiB))
	a.MustDocker("rm", "writer")
	a.ImportImage("pinned:1", fillerMiB)
	lv := levelsOf(a)
	imgs := fill(a, lv.min+80*mib)
	last := fmt.Sprintf("img-%02d", len(imgs))
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{Env: map[string]string{"CLEANER_KEEP_IMAGES": "pinned:*"}})
	saveLogsOnFailure(t, b)
	b.MustDocker("tag", "img-01", "keep:1")
	for n := 1; n <= 3; n++ {
		b.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(b) >= lv.min })
	evs := settle(t, b)
	logEvictions(t, evs)

	for _, ref := range []string{"img-01", "pinned:1", last, "new-1", "new-2", "new-3"} {
		if !has(b, ref) {
			t.Errorf("%s was evicted", ref)
		}
	}
	if has(b, "img-02") {
		t.Error("img-02, the least recently used unpinned image, is still there")
	}
	if !absent(b, "volume", "inspect", "old-vol") {
		t.Error("volume old-vol is still there")
	}
	for i, e := range evs {
		if e.Tier != 1 || e.Reason != "below-min-free" {
			t.Errorf("eviction %d (%s %s) has tier %d and reason %s, want tier 1 and below-min-free", i, e.Kind, e.ID, e.Tier, e.Reason)
		}
	}
	if indexOf(evs, func(e Eviction) bool { return e.Kind == "volume" && e.ID == "old-vol" }) < 0 {
		t.Error("no eviction of volume old-vol")
	}
	checkLastUsedNonDecreasing(t, evs)
}

func TestScenarioFullVolumeAtStart(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{Env: map[string]string{"CLEANER_ENABLED": "false"}})
	lv := levelsOf(a)
	imgs := fill(a, lv.emergency+20*mib)
	last := fmt.Sprintf("img-%02d", len(imgs))
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, b)
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(b) >= lv.min })
	logEvictions(t, settle(t, b))

	if has(b, "img-01") {
		t.Error("img-01, the oldest image, is still there")
	}
	if !has(b, last) {
		t.Errorf("%s, the newest image, was evicted", last)
	}
	logs := b.Logs()
	started := strings.Index(logs, "dockerd has been started")
	evicted := strings.Index(logs, "msg=evicted")
	if started < 0 || evicted < 0 || evicted < started {
		t.Errorf("\"dockerd has been started\" (at %d) does not come before the first msg=evicted (at %d)", started, evicted)
	}
}

func TestScenarioMountedVolumeFillsMidRun(t *testing.T) {
	p := NewEnv(t).StartPod(t, PodOptions{})
	saveLogsOnFailure(t, p)
	busybox := p.SeedBusybox()
	for n := 1; n <= 6; n++ {
		ref := fmt.Sprintf("p-%d", n)
		p.ImportImage(ref, fillerMiB)
		p.PushPull(ref)
	}
	lv := levelsOf(p)
	fillerContainer(p, busybox, lv, 30*mib)

	Eventually(t, cleanerWait, "a tier-2 emergency eviction", func() bool {
		return indexOf(p.Evictions(), func(e Eviction) bool { return e.Tier == 2 && e.Reason == "emergency" }) >= 0
	})
	evs := settle(t, p)
	logEvictions(t, evs)

	if _, err := p.Docker("volume", "inspect", "work"); err != nil {
		t.Errorf("volume work is gone: %v", err)
	}
	if running, err := p.Docker("inspect", "-f", "{{.State.Running}}", "filler"); err != nil || running != "true" {
		t.Errorf("container filler is not running: %q, %v", running, err)
	}
	if !has(p, busybox) {
		t.Errorf("%s, the image of the running filler, was evicted", busybox)
	}
	for i, e := range evs {
		if e.ID == "work" {
			t.Errorf("eviction %d removed volume work", i)
		}
		if e.Tier != 2 || (e.Kind != "image" && e.Kind != "build-cache") {
			t.Errorf("eviction %d (%s %s) has tier %d, want tier 2 and kind image or build-cache", i, e.Kind, e.ID, e.Tier)
		}
	}
}

func TestScenarioBuildCacheInQueue(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, a)
	busybox := a.SeedBusybox()
	old1 := a.ImportImage("old-1", fillerMiB)
	a.BuildKit(blobDockerfile(busybox, 1, 40), "--output", "type=cacheonly")
	a.ClassicBuild(fmt.Sprintf("FROM %s\nRUN dd if=/dev/urandom of=/a bs=1M count=40\nRUN dd if=/dev/urandom of=/b bs=1M count=40\n", busybox), "-t", "cl:1")
	busyboxID := imageIDOf(a, busybox)
	var clLayers []string
	for _, id := range strings.Fields(a.MustDocker("history", "-q", "--no-trunc", "cl:1")) {
		if id != "<missing>" && id != busyboxID {
			clLayers = append(clLayers, id)
		}
	}
	if len(clLayers) != 2 {
		t.Fatalf("cl:1 has layer images %v, want its leaf and the image of its first RUN", clLayers)
	}
	lv := levelsOf(a)
	imgs := fill(a, lv.min+80*mib)
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, b)
	for n := 1; n <= 3; n++ {
		b.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(b) >= lv.min })
	evs := settle(t, b)
	logEvictions(t, evs)

	isCache := func(e Eviction) bool { return e.Kind == "build-cache" }
	firstCache := indexOf(evs, isCache)
	if i := indexOf(evs, evictionOf(old1)); i < 0 || firstCache >= 0 && i > firstCache {
		t.Errorf("old-1 (%s) is eviction %d, want it evicted before the first build-cache eviction (%d)", old1, i, firstCache)
	}
	firstTier1Cache := indexOf(evs, func(e Eviction) bool { return isCache(e) && e.Tier == 1 })
	firstFiller := indexOf(evs, func(e Eviction) bool { return slices.Contains(imgs, e.ID) })
	if firstTier1Cache < 0 {
		t.Error("no tier-1 build-cache eviction")
	} else if firstFiller >= 0 && firstFiller < firstTier1Cache {
		t.Errorf("an img-NN eviction (%d) comes before the first tier-1 build-cache eviction (%d)", firstFiller, firstTier1Cache)
	}
	checkLastUsedNonDecreasing(t, evs)

	if !has(b, "cl:1") {
		listed := strings.Fields(b.MustDocker("images", "-a", "-q", "--no-trunc"))
		for _, id := range clLayers {
			if slices.Contains(listed, id) {
				t.Errorf("cl:1 was evicted, but its layer image %s is still listed", id)
			}
		}
	}
}

func TestScenarioSecondPodSeesUsageLog(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, a)
	var imported []string
	for n := 1; n <= 3; n++ {
		if n > 1 {
			time.Sleep(time.Second)
		}
		imported = append(imported, a.ImportImage(fmt.Sprintf("a-%d", n), fillerMiB))
	}
	a2 := imported[1]
	if c1, c2 := createdOf(a, "a-1"), createdOf(a, "a-2"); !c1.Before(c2) {
		t.Fatalf("a-1 was created at %s, not before a-2 at %s", c1, c2)
	}
	a.MustDocker("tag", "a-1", "again:1")
	lv := levelsOf(a)
	fill(a, lv.min+80*mib)
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{})
	saveLogsOnFailure(t, b)
	for n := 1; n <= 3; n++ {
		b.ImportImage(fmt.Sprintf("new-%d", n), fillerMiB)
	}
	Eventually(t, cleanerWait, "free space at or above min", func() bool { return free(b) >= lv.min })
	evs := settle(t, b)
	logEvictions(t, evs)

	if len(evs) == 0 {
		t.Fatal("no evictions")
	}
	if evs[0].ID != a2 {
		t.Errorf("the first eviction is %s %s, want a-2 (%s)", evs[0].Kind, evs[0].ID, a2)
	}
}

// The startup sweep must see every use since the pod start: volume work is
// old in the state file but was mounted in this pod, and the cleaner starts
// after that mount, so only the replay of the pod's events protects it.
func TestScenarioStartupSweepSeesThisPodsUses(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{Env: cleanerOff})
	busybox := a.SeedBusybox()
	var old []string
	for n := 1; n <= 3; n++ {
		old = append(old, a.ImportImage(fmt.Sprintf("old-%d", n), 1))
	}
	a.MustDocker("volume", "create", "work")
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{Env: map[string]string{"DISABLE_CLEANER_AGENT": "1"}})
	saveLogsOnFailure(t, b)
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
	if _, err := hostDocker(bytes.NewReader(data), "exec", "-i", b.Name, "sh", "-c",
		"mkdir -p "+filepath.Dir(binaryStatePath)+" && cat > "+binaryStatePath); err != nil {
		t.Fatalf("pod %s: writing %s: %v", b.Name, binaryStatePath, err)
	}
	b.MustDocker("run", "--rm", "-v", "work:/work", busybox, "true")

	run := startBinary(t, b, "CLEANER_MAX_UNUSED_AGE_HOURS=24", podStartOf(t, b))
	run.waitLog(cleanerStartedMsg, func(log string) bool { return strings.Contains(log, cleanerStartedMsg) })
	log := run.log()
	t.Logf("cleaner log:\n%s", log)
	evs := parseEvictions(t, log)

	for n, id := range old {
		if has(b, id) {
			t.Errorf("old-%d (%s), unused for 1000 hours, was not removed by the startup sweep", n+1, id)
		}
		if i := indexOf(evs, evictionOf(id)); i < 0 || evs[i].Reason != "age-limit" {
			t.Errorf("old-%d (%s) has no eviction with reason age-limit", n+1, id)
		}
	}
	if absent(b, "volume", "inspect", "work") {
		t.Error("volume work, mounted in this pod before the cleaner started, was removed")
	}
	if i := indexOf(evs, evictionOf("work")); i >= 0 {
		t.Errorf("eviction %d removed volume work", i)
	}
}

func TestScenarioDryRun(t *testing.T) {
	env := NewEnv(t)
	a := env.StartPod(t, PodOptions{Env: map[string]string{"CLEANER_ENABLED": "false"}})
	lv := levelsOf(a)
	fill(a, lv.min-40*mib)
	images := strings.Fields(a.MustDocker("images", "-q"))
	slices.Sort(images)
	oldFile := statDir + "/last_cleaned_ts"
	a.Exec("touch", oldFile)
	freeA := free(a)
	a.Stop(30 * time.Second)

	b := env.StartPod(t, PodOptions{Env: map[string]string{"CLEANER_DRY_RUN": "1"}})
	saveLogsOnFailure(t, b)
	Eventually(t, cleanerWait, "a dry-run eviction", func() bool { return len(b.Evictions()) > 0 })
	time.Sleep(15 * time.Second)
	evs := b.Evictions()
	for i, e := range evs {
		if !e.DryRun {
			t.Errorf("eviction %d (%s %s) is not a dry run", i, e.Kind, e.ID)
		}
	}
	imagesB := strings.Fields(b.MustDocker("images", "-q"))
	slices.Sort(imagesB)
	if !slices.Equal(images, imagesB) {
		t.Errorf("images changed under dry run:\n before %v\n after  %v", images, imagesB)
	}
	if d := free(b) - freeA; d < -5*mib || d > 5*mib {
		t.Errorf("free space changed by %d bytes under dry run, want within 5 MiB", d)
	}
	if args := dockerdArgs(t, b); !strings.Contains(args, "--config-file "+mountedDaemonJSON) {
		t.Errorf("dockerd does not use %s under dry run: %s", mountedDaemonJSON, args)
	}
	if b.Exists(effectiveDaemonJSON) {
		t.Errorf("%s exists under dry run:\n%s", effectiveDaemonJSON, b.Exec("cat", effectiveDaemonJSON))
	}
	if logs := b.Logs(); !strings.Contains(logs, "would add the BuildKit GC backstop") || !strings.Contains(logs, "minFreeSpace") {
		t.Errorf("the log does not show the builder.gc section a real run would add:\n%s", logs)
	}
	if !b.Exists(oldFile) {
		t.Errorf("%s was deleted under dry run", oldFile)
	}
}

func TestScenarioBackstopStaysInert(t *testing.T) {
	p := NewEnv(t).StartPod(t, PodOptions{})
	saveLogsOnFailure(t, p)
	busybox := p.SeedBusybox()
	for n := 1; n <= 4; n++ {
		p.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")
	}
	var unused []string
	for _, r := range p.BuildCache() {
		if !r.InUse {
			unused = append(unused, r.ID)
		}
	}
	if len(unused) == 0 {
		t.Fatal("the builds left no build cache record that is not in use")
	}
	time.Sleep(90 * time.Second)
	listed := ids(p.BuildCache())
	for _, id := range unused {
		if !listed[id] {
			t.Errorf("build cache record %s was removed", id)
		}
	}
	if evs := p.Evictions(); len(evs) != 0 {
		logEvictions(t, evs)
		t.Errorf("the cleaner evicted %d items, want none", len(evs))
	}
}

func TestScenarioUnpushedImageOutlives(t *testing.T) {
	p := NewEnv(t).StartPod(t, PodOptions{})
	saveLogsOnFailure(t, p)
	busybox := p.SeedBusybox()
	// l-1 is the least recently used item and held is older than the pulled
	// images, so a plain oldest-first queue would fail this test.
	p.ClassicBuild(blobDockerfile(busybox, 2, fillerMiB), "-t", "l-1")
	l1ID := imageIDOf(p, "l-1")
	p.ClassicBuild(blobDockerfile(busybox, 1, fillerMiB), "-t", "h-1")
	h1 := p.PushPull("h-1")
	h1ID := imageIDOf(p, h1)
	p.MustDocker("run", "--name", "held", h1, "true")
	heldID := p.MustDocker("inspect", "-f", "{{.Id}}", "held")
	var pulled, pulledIDs []string
	for n := 1; n <= 2; n++ {
		ref := fmt.Sprintf("p-%d", n)
		p.ImportImage(ref, fillerMiB)
		remote := p.PushPull(ref)
		pulled = append(pulled, remote)
		pulledIDs = append(pulledIDs, imageIDOf(p, remote))
	}
	lv := levelsOf(p)
	fillerContainer(p, busybox, lv, 50*mib)

	Eventually(t, cleanerWait, "p-1, p-2, container held and h-1 to be evicted", func() bool {
		if has(p, pulled[0]) || has(p, pulled[1]) || has(p, h1) {
			return false
		}
		return absent(p, "container", "inspect", "held")
	})
	if !has(p, "l-1") {
		t.Error("l-1, built in this build and not pushed, was evicted")
	}
	evs := settle(t, p)
	logEvictions(t, evs)

	held, image := indexOf(evs, evictionOf(heldID)), indexOf(evs, evictionOf(h1ID))
	for n, id := range pulledIDs {
		if i := indexOf(evs, evictionOf(id)); i < 0 || held >= 0 && i > held {
			t.Errorf("p-%d (%s) is eviction %d, want it evicted before container held (%d)", n+1, id, i, held)
		}
	}
	if held < 0 || image < 0 || held > image {
		t.Errorf("container held is eviction %d and its image h-1 is eviction %d, want the container first", held, image)
	}
	if i := indexOf(evs, evictionOf(l1ID)); i >= 0 {
		t.Errorf("eviction %d removed l-1 (%s)", i, l1ID)
	}
}
