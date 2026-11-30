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

func at(m int) time.Time { return T0.Add(time.Duration(m) * time.Minute) }

type part func(*Input)

func build(parts ...part) Input {
	in := Input{
		PodStart: T0,
		Usage:    usage.View{Images: map[string]time.Time{}, Volumes: map[string]time.Time{}},
	}
	for _, p := range parts {
		p(&in)
	}
	return in
}

func image(i inventory.Image, used time.Time) part {
	return func(in *Input) {
		in.Snapshot.Images = append(in.Snapshot.Images, i)
		if !used.IsZero() {
			in.Usage.Images[i.ID] = used
		}
	}
}

func img(id string, used time.Time, tags ...string) part {
	return image(inventory.Image{ID: id, Tags: tags, Created: created}, used)
}

func pulled(id string, used time.Time) part {
	return image(inventory.Image{ID: id, Digests: []string{"repo/" + id + "@sha256:0"}, Created: created}, used)
}

func volume(v inventory.Volume, used time.Time) part {
	return func(in *Input) {
		in.Snapshot.Volumes = append(in.Snapshot.Volumes, v)
		if !used.IsZero() {
			in.Usage.Volumes[v.Name] = used
		}
	}
}

func vol(name string, used time.Time) part {
	return volume(inventory.Volume{Name: name, Created: created}, used)
}

func anon(name string, used time.Time) part {
	return volume(inventory.Volume{Name: name, Created: created, Anonymous: true}, used)
}

func rec(id string, used time.Time, mods ...func(*inventory.CacheRecord)) part {
	r := inventory.CacheRecord{ID: id, Type: "regular", Size: 1, Created: created, LastUsed: used}
	for _, m := range mods {
		m(&r)
	}
	return func(in *Input) { in.Snapshot.BuildCache = append(in.Snapshot.BuildCache, r) }
}

func inUse(r *inventory.CacheRecord)    { r.InUse = true }
func shared(r *inventory.CacheRecord)   { r.Shared = true }
func internal(r *inventory.CacheRecord) { r.Type = "internal" }
func frontend(r *inventory.CacheRecord) { r.Type = "frontend" }

func ctrAt(id, imageID, state string, createdAt time.Time, vols ...string) part {
	return func(in *Input) {
		in.Snapshot.Containers = append(in.Snapshot.Containers, inventory.Container{
			ID: id, ImageID: imageID, State: state, Created: createdAt, Volumes: vols,
		})
	}
}

func ctr(id, imageID, state string, vols ...string) part {
	return ctrAt(id, imageID, state, at(1), vols...)
}

func keepImages(p ...string) part  { return func(in *Input) { in.KeepImages = config.Patterns(p) } }
func keepVolumes(p ...string) part { return func(in *Input) { in.KeepVolumes = config.Patterns(p) } }

func label(t, now time.Time) string {
	switch {
	case t.Equal(T0):
		return "T0"
	case !now.IsZero() && t.Equal(now):
		return "now"
	}
	return fmt.Sprintf("%+d", int(t.Sub(T0)/time.Minute))
}

func keys(q []Candidate, now time.Time) []string {
	out := []string{}
	for _, c := range q {
		if c.Kind != BuildCache {
			out = append(out, string(c.Kind)+":"+c.ID)
			continue
		}
		s := "build-cache<" + label(c.Until, now)
		if c.All {
			s += ", All"
		}
		out = append(out, s+">")
	}
	return out
}

func TestKey(t *testing.T) {
	batch := Candidate{Kind: BuildCache, Until: T0, LastUsed: at(-5), MaxUsedBytes: 100}
	sameBatch := Candidate{Kind: BuildCache, Until: T0.In(time.FixedZone("X", 3600)), LastUsed: at(-9), MaxUsedBytes: 7}
	cases := []struct {
		name string
		a, b Candidate
		same bool
	}{
		{"same image", Candidate{Kind: Image, ID: "x", Tags: []string{"a:1"}}, Candidate{Kind: Image, ID: "x"}, true},
		{"image and volume of one name", Candidate{Kind: Image, ID: "x"}, Candidate{Kind: Volume, ID: "x"}, false},
		{"two containers", Candidate{Kind: Container, ID: "c1"}, Candidate{Kind: Container, ID: "c2"}, false},
		{"one batch, other zone, bound and oldest record", batch, sameBatch, true},
		{"batches with another until", batch, Candidate{Kind: BuildCache, Until: T0.Add(time.Nanosecond)}, false},
		{"batches with and without All", batch, Candidate{Kind: BuildCache, Until: T0, All: true}, false},
	}
	for _, tc := range cases {
		if got := tc.a.Key() == tc.b.Key(); got != tc.same {
			t.Errorf("%s: keys equal = %t, want %t", tc.name, got, tc.same)
		}
	}
}

func TestLeftovers(t *testing.T) {
	in := build(
		ctrAt("new", "A", "running", at(1), "v1"),
		ctrAt("old-running", "A", "running", at(-10), "v2", "v3"),
		ctrAt("at-pod-start", "A", "exited", T0),
		ctrAt("old-exited", "B", "exited", at(-20)),
	)
	want := []Candidate{
		{Kind: Container, ID: "old-running", LastUsed: at(-10), Volumes: []string{"v2", "v3"}, IsForced: true},
		{Kind: Container, ID: "old-exited", LastUsed: at(-20), IsForced: true},
	}
	if got := Leftovers(in); !reflect.DeepEqual(got, want) {
		t.Errorf("Leftovers = %+v, want %+v", got, want)
	}
}

func TestPruneBoundOnCandidates(t *testing.T) {
	now := at(30)
	in := build(img("A", at(-50)), rec("old", at(-40)), rec("new", at(5)), rec("held", at(-45), shared),
		ctr("c", "X", "exited", "v1"))
	in.Snapshot.BuildCache[0].Size = 300
	in.Snapshot.BuildCache[1].Size = 200
	in.Snapshot.BuildCache[2].Size = 1000

	batches := func(q []Candidate) []int64 {
		var bounds []int64
		for _, c := range q {
			if c.Kind == BuildCache {
				bounds = append(bounds, c.MaxUsedBytes)
			}
		}
		return bounds
	}
	if got, want := batches(Tier1(in, 150)), []int64{350}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier1 bounds = %v, want %v", got, want)
	}
	if got, want := batches(Tier1(in, 0)), []int64{0}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier1 bounds with nothing to free = %v, want %v", got, want)
	}
	steps := Tier2(in, now, 120)
	if got, want := batches(steps[0]), []int64{380}; !reflect.DeepEqual(got, want) {
		t.Errorf("Tier2 bounds = %v, want %v", got, want)
	}
	if got, want := batches(Expired(in, now, time.Minute)), []int64{0}; !reflect.DeepEqual(got, want) {
		t.Errorf("Expired bounds = %v, want %v", got, want)
	}
	if got, want := steps[1], []string{"v1"}; len(got) != 1 || !reflect.DeepEqual(got[0].Volumes, want) {
		t.Errorf("Tier2 exited containers = %+v, want one with volumes %v", got, want)
	}
}

func TestTier1(t *testing.T) {
	cases := []struct {
		name  string
		in    Input
		want  []string
		check func(t *testing.T, q []Candidate)
	}{
		{
			name: "one queue across kinds",
			in: build(img("A", at(-50), "a:1"), img("B", at(-10)), vol("V", at(-30)),
				rec("r1", at(-40)), rec("r2", at(-35)), rec("r3", at(-20))),
			want: []string{"image:A", "build-cache<-30>", "volume:V", "build-cache<-10>", "image:B"},
			check: func(t *testing.T, q []Candidate) {
				if !q[1].LastUsed.Equal(at(-40)) || !q[3].LastUsed.Equal(at(-20)) {
					t.Errorf("batch LastUsed = %v, %v; want %v, %v", q[1].LastUsed, q[3].LastUsed, at(-40), at(-20))
				}
				if q[1].All || q[3].All {
					t.Errorf("tier 1 batch has All set")
				}
				if q[1].ID != "" {
					t.Errorf("build-cache ID = %q, want empty", q[1].ID)
				}
				if !q[0].LastUsed.Equal(at(-50)) || !reflect.DeepEqual(q[0].Tags, []string{"a:1"}) {
					t.Errorf("image A = %+v, want LastUsed %v and tags [a:1]", q[0], at(-50))
				}
			},
		},
		{
			name: "trailing cache batch",
			in:   build(img("A", at(-50)), rec("r", at(-5))),
			want: []string{"image:A", "build-cache<T0>"},
		},
		{
			name: "this build is skipped",
			in:   build(img("C", at(1)), vol("W", at(2)), anon("X", at(2)), rec("r", at(3))),
			want: []string{},
		},
		{
			name: "pod start counts as this build",
			in:   build(img("C", T0), vol("W", T0), rec("r", T0)),
			want: []string{},
		},
		{
			name: "image held by created container",
			in:   build(img("A", at(-50)), ctr("c", "A", "created")),
			want: []string{},
		},
		{
			name: "image held by exited container",
			in:   build(img("A", at(-50)), ctr("c", "A", "exited")),
			want: []string{},
		},
		{
			name: "image held by running container",
			in:   build(img("A", at(-50)), ctr("c", "A", "running")),
			want: []string{},
		},
		{
			name: "volume named by a container",
			in:   build(vol("V", at(-30)), ctr("c", "other", "exited", "V")),
			want: []string{},
		},
		{
			name: "anonymous volume named by a container",
			in:   build(anon("X", at(-30)), ctr("c", "other", "created", "X")),
			want: []string{},
		},
		{
			name: "record in use",
			in:   build(rec("r", at(-40), inUse)),
			want: []string{},
		},
		{
			name: "pinned image by tag",
			in:   build(keepImages("quay.io/codefresh/*"), img("A", at(-50), "quay.io/codefresh/fs-ops:1")),
			want: []string{},
		},
		{
			name: "pinned image by digest",
			in:   build(keepImages("repo/A@*"), pulled("A", at(-50))),
			want: []string{},
		},
		{
			name: "pinned volume",
			in:   build(keepVolumes("cache-*"), vol("cache-go", at(-30))),
			want: []string{},
		},
		{
			name: "shared record",
			in:   build(rec("r", at(-40), shared)),
			want: []string{},
		},
		{
			name: "internal record",
			in:   build(rec("r", at(-40), internal)),
			want: []string{},
		},
		{
			name: "frontend record",
			in:   build(rec("r", at(-40), frontend)),
			want: []string{},
		},
		{
			name: "anonymous first",
			in:   build(img("A", at(-50)), anon("X", at(-5))),
			want: []string{"volume:X", "image:A"},
		},
		{
			name: "anonymous volumes ordered among themselves, batches formed after them",
			in: build(anon("Y", at(-5)), anon("X", at(-8)), rec("r", at(-60)), img("A", at(-50)),
				vol("V", at(-1))),
			want: []string{"volume:X", "volume:Y", "build-cache<-50>", "image:A", "volume:V"},
		},
		{
			name: "tie-break by creation",
			in: build(
				image(inventory.Image{ID: "A", Created: at(-200)}, at(-30)),
				image(inventory.Image{ID: "B", Created: at(-300)}, at(-30)),
			),
			want: []string{"image:B", "image:A"},
		},
		{
			name: "tie-break by ID",
			in:   build(img("B", at(-30)), img("A", at(-30))),
			want: []string{"image:A", "image:B"},
		},
		{
			name: "no usage entry",
			in:   build(img("N", noEntry), vol("M", noEntry), anon("Z", noEntry)),
			want: []string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := Tier1(tc.in, 0)
			if got := keys(q, time.Time{}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tier1 = %v, want %v", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, q)
			}
		})
	}
}

func TestTier2(t *testing.T) {
	now := at(30)
	empty := []string{}
	cases := []struct {
		name  string
		in    Input
		want  [3][]string
		check func(t *testing.T, steps [3][]Candidate)
	}{
		{
			name: "step 1",
			in: build(pulled("P", at(5)), anon("X", at(8)),
				rec("r1", at(-40), shared), rec("r2", at(6), internal), rec("r3", at(20))),
			want: [3][]string{
				{"build-cache<+5, All>", "image:P", "build-cache<+8, All>", "volume:X", "build-cache<now, All>"},
				empty, empty,
			},
			check: func(t *testing.T, steps [3][]Candidate) {
				for i, want := range []time.Time{at(-40), at(6), at(20)} {
					c := steps[0][2*i]
					if !c.LastUsed.Equal(want) {
						t.Errorf("batch %d LastUsed = %v, want %v", i, c.LastUsed, want)
					}
				}
			},
		},
		{
			name: "step 2",
			in: build(ctrAt("E1", "x", "exited", at(2)), ctrAt("E2", "x", "exited", at(1)),
				ctrAt("C", "x", "created", at(-10)), ctrAt("R", "x", "running", at(-20))),
			want: [3][]string{empty, {"container:E2", "container:E1"}, empty},
			check: func(t *testing.T, steps [3][]Candidate) {
				if !steps[1][0].LastUsed.Equal(at(1)) {
					t.Errorf("container LastUsed = %v, want creation time %v", steps[1][0].LastUsed, at(1))
				}
			},
		},
		{
			name: "step 3",
			in:   build(img("L", at(5))),
			want: [3][]string{empty, empty, {"image:L"}},
		},
		{
			name: "held image",
			in:   build(pulled("H", at(5)), ctr("E", "H", "exited")),
			want: [3][]string{empty, {"container:E"}, empty},
		},
		{
			name: "held local image",
			in:   build(img("H", at(5)), ctr("E", "H", "created")),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "named volume of this build",
			in:   build(vol("W", at(2))),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "pinned image",
			in:   build(keepImages("repo/*"), pulled("P", at(5)), image(inventory.Image{ID: "L", Tags: []string{"repo/l:1"}}, at(5))),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "pinned anonymous volume",
			in:   build(keepVolumes("X"), anon("X", at(8))),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "referenced anonymous volume",
			in:   build(anon("X", at(8)), ctr("C", "x", "created", "X")),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "before-build image",
			in:   build(pulled("A", at(-50)), img("B", at(-50))),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "record in use",
			in:   build(rec("r", at(5), inUse)),
			want: [3][]string{empty, empty, empty},
		},
		{
			name: "no usage entry counts as this build at now",
			in:   build(pulled("N", noEntry), rec("r", at(20)), pulled("P", at(10))),
			want: [3][]string{{"image:P", "build-cache<now, All>", "image:N"}, empty, empty},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := Tier2(tc.in, now, 0)
			for i := range steps {
				if got := keys(steps[i], now); !reflect.DeepEqual(got, tc.want[i]) {
					t.Errorf("Tier2[%d] = %v, want %v", i, got, tc.want[i])
				}
			}
			if !t.Failed() && tc.check != nil {
				tc.check(t, steps)
			}
		})
	}
}

func TestExpired(t *testing.T) {
	maxAge := 72 * time.Hour
	hoursAgo := func(h int) time.Time { return T0.Add(-time.Duration(h) * time.Hour) }
	cases := []struct {
		name      string
		in        Input
		now       time.Time
		want      []string
		cacheFrom time.Time
		until     time.Time
	}{
		{
			name: "old items",
			in:   build(img("A", hoursAgo(80)), img("B", hoursAgo(10)), rec("r", hoursAgo(100))),
			want: []string{"build-cache<-4320>", "image:A"},
		},
		{
			name: "several old records give one candidate",
			in: build(rec("r1", hoursAgo(100)), anon("X", hoursAgo(90)), rec("r2", hoursAgo(80)),
				vol("V", hoursAgo(75)), rec("r3", hoursAgo(1))),
			want: []string{"build-cache<-4320>", "volume:X", "volume:V"},
		},
		{
			name: "pinned items",
			in: build(keepImages("keep/*"), keepVolumes("keep-*"),
				img("A", hoursAgo(80), "keep/a:1"), vol("keep-v", hoursAgo(80))),
			want: []string{},
		},
		{
			name: "in-use items",
			in: build(img("A", hoursAgo(80)), vol("V", hoursAgo(80)), rec("r", hoursAgo(100), inUse),
				ctr("c", "A", "created", "V")),
			want: []string{},
		},
		{
			name: "records not eligible for tier 1",
			in:   build(rec("r1", hoursAgo(100), shared), rec("r2", hoursAgo(100), internal), rec("r3", hoursAgo(100), frontend)),
			want: []string{},
		},
		{
			name: "no usage entry counts as this build",
			in:   build(img("N", noEntry), vol("M", noEntry)),
			want: []string{},
		},
		{
			name: "this build in a long-lived pod",
			in:   build(img("C", at(1)), vol("W", at(1)), anon("X", at(1)), rec("r", at(1))),
			now:  T0.Add(100 * time.Hour),
			want: []string{},
		},
		{
			name:      "long-lived pod prunes no later than the pod start",
			in:        build(rec("old", hoursAgo(100)), rec("r", at(1))),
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
			q := Expired(tc.in, now, maxAge)
			if got := keys(q, time.Time{}); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Expired = %v, want %v", got, tc.want)
			}
			for _, c := range q {
				if c.Kind != BuildCache {
					continue
				}
				until, from := tc.until, tc.cacheFrom
				if until.IsZero() {
					until = now.Add(-maxAge)
				}
				if from.IsZero() {
					from = hoursAgo(100)
				}
				if !c.Until.Equal(until) || c.All {
					t.Errorf("build-cache candidate = %+v, want Until %v and All false", c, until)
				}
				if !c.LastUsed.Equal(from) {
					t.Errorf("build-cache LastUsed = %v, want oldest record %v", c.LastUsed, from)
				}
			}
		})
	}
}

func TestPruneBound(t *testing.T) {
	records := []inventory.CacheRecord{{Size: 100}, {Size: 200}, {Size: 300}, {Size: 500, Shared: true}}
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
	in := build(
		keepImages("keep/*"),
		img("H", at(-50)), ctr("c1", "H", "running"),
		vol("M", at(-50)), ctr("c2", "H", "exited", "M"),
		rec("r", at(-50), inUse), rec("idle", at(-50)),
		img("P", at(-50), "keep/p:1"),
		img("T", at(1)),
		img("O", at(-50)),
	)
	want := Counts{ImagesInUse: 1, VolumesInUse: 1, BuildCacheInUse: 1, Containers: 2, Pinned: 1, ThisBuild: 1}
	if got := Protected(in); got != want {
		t.Errorf("Protected = %+v, want %+v", got, want)
	}
}
