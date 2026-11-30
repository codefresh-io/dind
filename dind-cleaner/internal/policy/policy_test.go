package policy

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/inventory"
	"github.com/codefresh-io/dind-cleaner/internal/usage"
)

var (
	T0      = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	created = T0.Add(-1000 * time.Hour)
	noEntry = time.Time{}
)

func at(minutes int) time.Time { return T0.Add(time.Duration(minutes) * time.Minute) }

type part func(*Input)

func build(parts ...part) Input {
	input := Input{
		PodStart: T0,
		Usage:    usage.View{Images: map[string]time.Time{}, Volumes: map[string]time.Time{}},
	}
	for _, apply := range parts {
		apply(&input)
	}
	return input
}

func image(i inventory.Image, used time.Time) part {
	return func(input *Input) {
		input.Snapshot.Images = append(input.Snapshot.Images, i)
		if !used.IsZero() {
			input.Usage.Images[i.ID] = used
		}
	}
}

func img(id string, used time.Time, tags ...string) part {
	return image(inventory.Image{ID: id, Tags: tags, Created: created}, used)
}

func pulled(id string, used time.Time) part {
	return image(inventory.Image{ID: id, Digests: []string{"repo/" + id + "@sha256:0"}, Created: created}, used)
}

func volume(volume inventory.Volume, used time.Time) part {
	return func(input *Input) {
		input.Snapshot.Volumes = append(input.Snapshot.Volumes, volume)
		if !used.IsZero() {
			input.Usage.Volumes[volume.Name] = used
		}
	}
}

func vol(name string, used time.Time) part {
	return volume(inventory.Volume{Name: name, Created: created}, used)
}

func anon(name string, used time.Time) part {
	return volume(inventory.Volume{Name: name, Created: created, IsAnonymous: true}, used)
}

func rec(id string, used time.Time, mods ...func(*inventory.CacheRecord)) part {
	record := inventory.CacheRecord{ID: id, Type: "regular", Size: 1, Created: created, LastUsed: used}
	for _, modify := range mods {
		modify(&record)
	}
	return func(input *Input) { input.Snapshot.BuildCache = append(input.Snapshot.BuildCache, record) }
}

func inUse(record *inventory.CacheRecord)    { record.IsInUse = true }
func shared(record *inventory.CacheRecord)   { record.IsShared = true }
func internal(record *inventory.CacheRecord) { record.Type = "internal" }
func frontend(record *inventory.CacheRecord) { record.Type = "frontend" }

func ctrAt(id, imageID, state string, createdAt time.Time, vols ...string) part {
	return func(input *Input) {
		input.Snapshot.Containers = append(input.Snapshot.Containers, inventory.Container{
			ID: id, ImageID: imageID, State: state, Created: createdAt, Volumes: vols,
		})
	}
}

func ctr(id, imageID, state string, vols ...string) part {
	return ctrAt(id, imageID, state, at(1), vols...)
}

func keepImages(patterns ...string) part {
	return func(input *Input) { input.KeepImages = config.Patterns(patterns) }
}
func keepVolumes(patterns ...string) part {
	return func(input *Input) { input.KeepVolumes = config.Patterns(patterns) }
}

func label(t, now time.Time) string {
	switch {
	case t.Equal(T0):
		return "T0"
	case !now.IsZero() && t.Equal(now):
		return "now"
	}
	return fmt.Sprintf("%+d", int(t.Sub(T0)/time.Minute))
}

func keys(queue []Candidate, now time.Time) []string {
	out := []string{}
	for _, candidate := range queue {
		if candidate.Kind != BuildCache {
			out = append(out, string(candidate.Kind)+":"+candidate.ID)
			continue
		}
		text := "build-cache<" + label(candidate.Until, now)
		if candidate.IncludesShared {
			text += ", shared"
		}
		out = append(out, text+">")
	}
	return out
}

func TestKey(t *testing.T) {
	batch := Candidate{Kind: BuildCache, Until: T0, LastUsed: at(-5), MaxUsedBytes: 100}
	sameBatch := Candidate{Kind: BuildCache, Until: T0.In(time.FixedZone("X", 3600)), LastUsed: at(-9), MaxUsedBytes: 7}
	cases := []struct {
		name   string
		a, b   Candidate
		isSame bool
	}{
		{"same image", Candidate{Kind: Image, ID: "x", Tags: []string{"a:1"}}, Candidate{Kind: Image, ID: "x"}, true},
		{"image and volume of one name", Candidate{Kind: Image, ID: "x"}, Candidate{Kind: Volume, ID: "x"}, false},
		{"two containers", Candidate{Kind: Container, ID: "c1"}, Candidate{Kind: Container, ID: "c2"}, false},
		{"one batch, other zone, bound and oldest record", batch, sameBatch, true},
		{"batches with another until", batch, Candidate{Kind: BuildCache, Until: T0.Add(time.Nanosecond)}, false},
		{"batches with and without All", batch, Candidate{Kind: BuildCache, Until: T0, IncludesShared: true}, false},
	}
	for _, tc := range cases {
		if got := tc.a.Key() == tc.b.Key(); got != tc.isSame {
			t.Errorf("%s: keys equal = %t, want %t", tc.name, got, tc.isSame)
		}
	}
}

func TestLeftovers(t *testing.T) {
	input := build(
		ctrAt("new", "A", "running", at(1), "v1"),
		ctrAt("old-running", "A", "running", at(-10), "v2", "v3"),
		ctrAt("at-pod-start", "A", "exited", T0),
		ctrAt("old-exited", "B", "exited", at(-20)),
	)
	want := []Candidate{
		{Kind: Container, ID: "old-running", LastUsed: at(-10), Volumes: []string{"v2", "v3"}, IsForced: true},
		{Kind: Container, ID: "old-exited", LastUsed: at(-20), IsForced: true},
	}
	if got := Leftovers(input); !reflect.DeepEqual(got, want) {
		t.Errorf("Leftovers = %+v, want %+v", got, want)
	}
}

func TestPruneBoundOnCandidates(t *testing.T) {
	now := at(30)
	input := build(img("A", at(-50)), rec("old", at(-40)), rec("new", at(5)), rec("held", at(-45), shared),
		ctr("c", "X", "exited", "v1"))
	input.Snapshot.BuildCache[0].Size = 300
	input.Snapshot.BuildCache[1].Size = 200
	input.Snapshot.BuildCache[2].Size = 1000

	batches := func(queue []Candidate) []int64 {
		var bounds []int64
		for _, candidate := range queue {
			if candidate.Kind == BuildCache {
				bounds = append(bounds, candidate.MaxUsedBytes)
			}
		}
		return bounds
	}
	if got, want := batches(Tier1(input, 150)), []int64{350}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier1 bounds = %v, want %v", got, want)
	}
	if got, want := batches(Tier1(input, 0)), []int64{0}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier1 bounds with nothing to free = %v, want %v", got, want)
	}
	emergency := Tier2(input, now, 120)
	if got, want := batches(emergency), []int64{380}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier2 bounds = %v, want %v", got, want)
	}
	if got, want := batches(Expired(input, now, time.Minute)), []int64{0}; !reflect.DeepEqual(got, want) {
		t.Errorf("Expired bounds = %v, want %v", got, want)
	}
	exited := emergency[len(emergency)-1]
	if want := []string{"v1"}; exited.Kind != Container || !reflect.DeepEqual(exited.Volumes, want) {
		t.Errorf("Tier2 ends with %+v, want the exited container with volumes %v", exited, want)
	}
}

func TestTier1(t *testing.T) {
	cases := []struct {
		name  string
		input Input
		want  []string
		check func(t *testing.T, queue []Candidate)
	}{
		{
			name: "one queue across kinds",
			input: build(img("A", at(-50), "a:1"), img("B", at(-10)), vol("V", at(-30)),
				rec("r1", at(-40)), rec("r2", at(-35)), rec("r3", at(-20))),
			want: []string{"image:A", "build-cache<-30>", "volume:V", "build-cache<-10>", "image:B"},
			check: func(t *testing.T, queue []Candidate) {
				if !queue[1].LastUsed.Equal(at(-40)) || !queue[3].LastUsed.Equal(at(-20)) {
					t.Errorf("batch LastUsed = %v, %v; want %v, %v", queue[1].LastUsed, queue[3].LastUsed, at(-40), at(-20))
				}
				if queue[1].IncludesShared || queue[3].IncludesShared {
					t.Errorf("tier 1 batch has IncludesShared set")
				}
				if queue[1].ID != "" {
					t.Errorf("build-cache ID = %q, want empty", queue[1].ID)
				}
				if !queue[0].LastUsed.Equal(at(-50)) || !reflect.DeepEqual(queue[0].Tags, []string{"a:1"}) {
					t.Errorf("image A = %+v, want LastUsed %v and tags [a:1]", queue[0], at(-50))
				}
			},
		},
		{
			name:  "trailing cache batch",
			input: build(img("A", at(-50)), rec("r", at(-5))),
			want:  []string{"image:A", "build-cache<T0>"},
		},
		{
			name:  "this build is skipped",
			input: build(img("C", at(1)), vol("W", at(2)), anon("X", at(2)), rec("r", at(3))),
			want:  []string{},
		},
		{
			name:  "pod start counts as this build",
			input: build(img("C", T0), vol("W", T0), rec("r", T0)),
			want:  []string{},
		},
		{
			name:  "image held by created container",
			input: build(img("A", at(-50)), ctr("c", "A", "created")),
			want:  []string{},
		},
		{
			name:  "image held by exited container",
			input: build(img("A", at(-50)), ctr("c", "A", "exited")),
			want:  []string{},
		},
		{
			name:  "image held by running container",
			input: build(img("A", at(-50)), ctr("c", "A", "running")),
			want:  []string{},
		},
		{
			name:  "volume named by a container",
			input: build(vol("V", at(-30)), ctr("c", "other", "exited", "V")),
			want:  []string{},
		},
		{
			name:  "anonymous volume named by a container",
			input: build(anon("X", at(-30)), ctr("c", "other", "created", "X")),
			want:  []string{},
		},
		{
			name:  "record in use",
			input: build(rec("r", at(-40), inUse)),
			want:  []string{},
		},
		{
			name:  "pinned image by tag",
			input: build(keepImages("quay.io/codefresh/*"), img("A", at(-50), "quay.io/codefresh/fs-ops:1")),
			want:  []string{},
		},
		{
			name:  "pinned image by digest",
			input: build(keepImages("repo/A@*"), pulled("A", at(-50))),
			want:  []string{},
		},
		{
			name:  "pinned volume",
			input: build(keepVolumes("cache-*"), vol("cache-go", at(-30))),
			want:  []string{},
		},
		{
			name:  "shared record",
			input: build(rec("r", at(-40), shared)),
			want:  []string{},
		},
		{
			name:  "internal record",
			input: build(rec("r", at(-40), internal)),
			want:  []string{},
		},
		{
			name:  "frontend record",
			input: build(rec("r", at(-40), frontend)),
			want:  []string{},
		},
		{
			name:  "anonymous first",
			input: build(img("A", at(-50)), anon("X", at(-5))),
			want:  []string{"volume:X", "image:A"},
		},
		{
			name: "anonymous volumes ordered among themselves, batches formed after them",
			input: build(anon("Y", at(-5)), anon("X", at(-8)), rec("r", at(-60)), img("A", at(-50)),
				vol("V", at(-1))),
			want: []string{"volume:X", "volume:Y", "build-cache<-50>", "image:A", "volume:V"},
		},
		{
			name: "tie-break by creation",
			input: build(
				image(inventory.Image{ID: "A", Created: at(-200)}, at(-30)),
				image(inventory.Image{ID: "B", Created: at(-300)}, at(-30)),
			),
			want: []string{"image:B", "image:A"},
		},
		{
			name:  "tie-break by ID",
			input: build(img("B", at(-30)), img("A", at(-30))),
			want:  []string{"image:A", "image:B"},
		},
		{
			name:  "no usage entry",
			input: build(img("N", noEntry), vol("M", noEntry), anon("Z", noEntry)),
			want:  []string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queue := Tier1(tc.input, 0)
			if got := keys(queue, time.Time{}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tier1 = %v, want %v", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, queue)
			}
		})
	}
}

func TestTier2(t *testing.T) {
	now := at(30)
	cases := []struct {
		name  string
		input Input
		want  []string
		check func(t *testing.T, queue []Candidate)
	}{
		{
			name: "step 1",
			input: build(pulled("P", at(5)), anon("X", at(8)),
				rec("r1", at(-40), shared), rec("r2", at(6), internal), rec("r3", at(20))),
			want: []string{"build-cache<+5, shared>", "image:P", "build-cache<+8, shared>", "volume:X", "build-cache<now, shared>"},
			check: func(t *testing.T, queue []Candidate) {
				for i, want := range []time.Time{at(-40), at(6), at(20)} {
					candidate := queue[2*i]
					if !candidate.LastUsed.Equal(want) {
						t.Errorf("batch %d LastUsed = %v, want %v", i, candidate.LastUsed, want)
					}
				}
			},
		},
		{
			name: "step 2",
			input: build(ctrAt("E1", "x", "exited", at(2)), ctrAt("E2", "x", "exited", at(1)),
				ctrAt("C", "x", "created", at(-10)), ctrAt("R", "x", "running", at(-20))),
			want: []string{"container:E2", "container:E1"},
			check: func(t *testing.T, queue []Candidate) {
				if !queue[0].LastUsed.Equal(at(1)) {
					t.Errorf("container LastUsed = %v, want creation time %v", queue[0].LastUsed, at(1))
				}
			},
		},
		{
			name:  "step 3",
			input: build(img("L", at(5))),
			want:  []string{"image:L"},
		},
		{
			name:  "steps in order of harm, not of last use",
			input: build(img("L", at(1)), ctrAt("E", "x", "exited", at(2)), pulled("P", at(20)), rec("r", at(25))),
			want:  []string{"image:P", "build-cache<now, shared>", "container:E", "image:L"},
		},
		{
			name:  "held image",
			input: build(pulled("H", at(5)), ctr("E", "H", "exited")),
			want:  []string{"container:E"},
		},
		{
			name:  "held local image",
			input: build(img("H", at(5)), ctr("E", "H", "created")),
			want:  []string{},
		},
		{
			name:  "named volume of this build",
			input: build(vol("W", at(2))),
			want:  []string{},
		},
		{
			name:  "pinned image",
			input: build(keepImages("repo/*"), pulled("P", at(5)), image(inventory.Image{ID: "L", Tags: []string{"repo/l:1"}}, at(5))),
			want:  []string{},
		},
		{
			name:  "pinned anonymous volume",
			input: build(keepVolumes("X"), anon("X", at(8))),
			want:  []string{},
		},
		{
			name:  "referenced anonymous volume",
			input: build(anon("X", at(8)), ctr("C", "x", "created", "X")),
			want:  []string{},
		},
		{
			name:  "before-build image",
			input: build(pulled("A", at(-50)), img("B", at(-50))),
			want:  []string{},
		},
		{
			name:  "record in use",
			input: build(rec("r", at(5), inUse)),
			want:  []string{},
		},
		{
			name:  "no usage entry counts as this build at now",
			input: build(pulled("N", noEntry), rec("r", at(20)), pulled("P", at(10))),
			want:  []string{"image:P", "build-cache<now, shared>", "image:N"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queue := Tier2(tc.input, now, 0)
			if got := keys(queue, now); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tier2 = %v, want %v", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, queue)
			}
		})
	}
}

func TestExpired(t *testing.T) {
	maxAge := 72 * time.Hour
	hoursAgo := func(hours int) time.Time { return T0.Add(-time.Duration(hours) * time.Hour) }
	cases := []struct {
		name      string
		input     Input
		now       time.Time
		want      []string
		cacheFrom time.Time
		until     time.Time
	}{
		{
			name:  "old items",
			input: build(img("A", hoursAgo(80)), img("B", hoursAgo(10)), rec("r", hoursAgo(100))),
			want:  []string{"build-cache<-4320>", "image:A"},
		},
		{
			name: "several old records give one candidate",
			input: build(rec("r1", hoursAgo(100)), anon("X", hoursAgo(90)), rec("r2", hoursAgo(80)),
				vol("V", hoursAgo(75)), rec("r3", hoursAgo(1))),
			want: []string{"build-cache<-4320>", "volume:X", "volume:V"},
		},
		{
			name: "pinned items",
			input: build(keepImages("keep/*"), keepVolumes("keep-*"),
				img("A", hoursAgo(80), "keep/a:1"), vol("keep-v", hoursAgo(80))),
			want: []string{},
		},
		{
			name: "in-use items",
			input: build(img("A", hoursAgo(80)), vol("V", hoursAgo(80)), rec("r", hoursAgo(100), inUse),
				ctr("c", "A", "created", "V")),
			want: []string{},
		},
		{
			name:  "records not eligible for tier 1",
			input: build(rec("r1", hoursAgo(100), shared), rec("r2", hoursAgo(100), internal), rec("r3", hoursAgo(100), frontend)),
			want:  []string{},
		},
		{
			name:  "no usage entry counts as this build",
			input: build(img("N", noEntry), vol("M", noEntry)),
			want:  []string{},
		},
		{
			name:  "this build in a long-lived pod",
			input: build(img("C", at(1)), vol("W", at(1)), anon("X", at(1)), rec("r", at(1))),
			now:   T0.Add(100 * time.Hour),
			want:  []string{},
		},
		{
			name:      "long-lived pod prunes no later than the pod start",
			input:     build(rec("old", hoursAgo(100)), rec("r", at(1))),
			now:       T0.Add(100 * time.Hour),
			want:      []string{"build-cache<T0>"},
			cacheFrom: hoursAgo(100),
			until:     T0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			if now.IsZero() {
				now = at(0)
			}
			queue := Expired(tc.input, now, maxAge)
			if got := keys(queue, time.Time{}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Expired = %v, want %v", got, tc.want)
			}
			for _, candidate := range queue {
				if candidate.Kind != BuildCache {
					continue
				}
				until, from := tc.until, tc.cacheFrom
				if until.IsZero() {
					until = now.Add(-maxAge)
				}
				if from.IsZero() {
					from = hoursAgo(100)
				}
				if !candidate.Until.Equal(until) || candidate.IncludesShared {
					t.Errorf("build-cache candidate = %+v, want Until %v and IncludesShared false", candidate, until)
				}
				if !candidate.LastUsed.Equal(from) {
					t.Errorf("build-cache LastUsed = %v, want oldest record %v", candidate.LastUsed, from)
				}
			}
		})
	}
}

func TestPruneBound(t *testing.T) {
	records := []inventory.CacheRecord{{Size: 100}, {Size: 200}, {Size: 300}, {Size: 500, IsShared: true}}
	cases := []struct{ short, want int64 }{
		{150, 450},
		{0, 0},
		{-10, 0},
		{599, 1},
		{600, 0},
		{700, 0},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.short), func(t *testing.T) {
			if got := pruneBound(records, tc.short); got != tc.want {
				t.Errorf("pruneBound(short %d) = %d, want %d", tc.short, got, tc.want)
			}
		})
	}
}

func TestProtected(t *testing.T) {
	input := build(
		keepImages("keep/*"),
		img("H", at(-50)), ctr("c1", "H", "running"),
		vol("M", at(-50)), ctr("c2", "H", "exited", "M"),
		rec("r", at(-50), inUse), rec("idle", at(-50)),
		img("P", at(-50), "keep/p:1"),
		img("T", at(1)),
		img("O", at(-50)),
	)
	want := Counts{ImagesInUse: 1, VolumesInUse: 1, BuildCacheInUse: 1, Containers: 2, Pinned: 1, ThisBuild: 1}
	if got := Protected(input); got != want {
		t.Errorf("Protected = %+v, want %+v", got, want)
	}
}
