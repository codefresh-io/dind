package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

var (
	t1 = time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 = t1.Add(time.Hour)
)

func TestTouchKeepsNewest(t *testing.T) {
	l := New()
	l.TouchImage("a", t2)
	l.TouchImage("a", t1)
	l.TouchVolume("v", t2)
	l.TouchVolume("v", t1)
	v := l.View()
	if !v.Images["a"].Equal(t2) {
		t.Errorf("image a = %v, want %v", v.Images["a"], t2)
	}
	if !v.Volumes["v"].Equal(t2) {
		t.Errorf("volume v = %v, want %v", v.Volumes["v"], t2)
	}
}

func TestDrop(t *testing.T) {
	l := New()
	l.TouchImage("a", t1)
	l.TouchVolume("v", t1)
	l.DropImage("a")
	l.DropVolume("v")
	v := l.View()
	if _, ok := v.Images["a"]; ok {
		t.Error("image a still present")
	}
	if _, ok := v.Volumes["v"]; ok {
		t.Error("volume v still present")
	}
}

func TestReconcile(t *testing.T) {
	l := New()
	l.TouchImage("a", t1)
	l.TouchImage("gone", t1)
	l.TouchVolume("oldv", t1)
	if err := l.Save(filepath.Join(t.TempDir(), "s.json"), t1); err != nil {
		t.Fatal(err)
	}
	if l.Dirty() {
		t.Fatal("dirty after Save")
	}
	l.Reconcile(inventory.Snapshot{
		Images:  []inventory.Image{{ID: "a"}, {ID: "b"}},
		Volumes: []inventory.Volume{{Name: "v"}},
	}, t2)
	v := l.View()
	wantImages := map[string]time.Time{"a": t1, "b": t2}
	wantVolumes := map[string]time.Time{"v": t2}
	if !reflect.DeepEqual(v.Images, wantImages) {
		t.Errorf("Images = %v, want %v", v.Images, wantImages)
	}
	if !reflect.DeepEqual(v.Volumes, wantVolumes) {
		t.Errorf("Volumes = %v, want %v", v.Volumes, wantVolumes)
	}
	if !l.Dirty() {
		t.Error("not dirty after Reconcile changed entries")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cleaner")
	path := filepath.Join(dir, "state.json")
	p := t1.Add(-time.Hour)
	l := New()
	l.TouchImage("a", t1)
	l.TouchVolume("v", t2)
	if !l.Dirty() {
		t.Fatal("not dirty after touch")
	}
	if err := l.Save(path, p); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if l.Dirty() {
		t.Error("dirty after successful Save")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Errorf("directory entries = %v, want only state.json", entries)
	}

	got, meta, err := Load(path, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got.View(), l.View()) {
		t.Errorf("View = %v, want %v", got.View(), l.View())
	}
	if !meta.Found || !meta.PodStart.Equal(p) {
		t.Errorf("Meta = %+v, want Found and PodStart %v", meta, p)
	}
	if meta.Age < 0 {
		t.Errorf("Age = %v, want >= 0", meta.Age)
	}
	if info, err := os.Stat(path); err != nil || !meta.Written.Equal(info.ModTime()) {
		t.Errorf("Written = %v, want the file's modification time (stat: %v, %v)", meta.Written, info, err)
	}
	if !meta.SamePod(p) || meta.SamePod(p.Add(time.Second)) || (Meta{PodStart: p}).SamePod(p) {
		t.Errorf("SamePod is not true only for a found file with pod start %v", p)
	}
	if got.Dirty() {
		t.Error("loaded log is dirty")
	}
}

func TestSaveReplacesALeftoverTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path+".tmp", []byte(`{"version":1,"images":{"half`), 0o600); err != nil {
		t.Fatal(err)
	}
	l := New()
	l.TouchImage("sha256:a", t1)
	if err := l.Save(path, t1); err != nil {
		t.Fatalf("Save: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Errorf("directory entries = %v, want only state.json: the temp file a killed cleaner left must not stay", entries)
	}
	got, _, err := Load(path, time.Now())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got.View(), l.View()) {
		t.Errorf("View = %v, want %v", got.View(), l.View())
	}
}

func TestLoadMissing(t *testing.T) {
	l, meta, err := Load(filepath.Join(t.TempDir(), "absent.json"), t1)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if l == nil {
		t.Fatal("nil Log")
	}
	if meta.Found {
		t.Errorf("Meta = %+v, want Found false", meta)
	}
	v := l.View()
	if len(v.Images) != 0 || len(v.Volumes) != 0 {
		t.Errorf("View = %v, want empty", v)
	}
}

func TestLoadUnusable(t *testing.T) {
	for _, content := range []string{``, `{`, `[]`, `{"version":2,"images":{}}`} {
		t.Run(content, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			l, meta, err := Load(path, t1)
			if err == nil {
				t.Error("err = nil, want error")
			}
			if l == nil {
				t.Fatal("nil Log")
			}
			if meta.Found {
				t.Errorf("Meta = %+v, want Found false", meta)
			}
			v := l.View()
			if len(v.Images) != 0 || len(v.Volumes) != 0 {
				t.Errorf("View = %v, want empty", v)
			}
		})
	}
}

func TestSaveFailureKeepsDirty(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	l := New()
	l.TouchImage("a", t1)
	if err := l.Save(filepath.Join(file, "state.json"), t1); err == nil {
		t.Error("Save err = nil, want error")
	}
	if !l.Dirty() {
		t.Error("Dirty() = false after failed Save")
	}
}

func TestConcurrentUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	l := New()
	const workers, perWorker = 8, 50
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := fmt.Sprintf("img-%d", i)
				l.TouchImage(id, t1.Add(time.Duration(w)*time.Minute))
				l.TouchVolume(id, t1.Add(time.Duration(w)*time.Minute))
				_ = l.View()
				_ = l.Dirty()
				if err := l.Save(path, t1); err != nil {
					t.Errorf("Save: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	want := t1.Add((workers - 1) * time.Minute)
	v := l.View()
	if len(v.Images) != perWorker || len(v.Volumes) != perWorker {
		t.Fatalf("got %d images, %d volumes, want %d each", len(v.Images), len(v.Volumes), perWorker)
	}
	for i := 0; i < perWorker; i++ {
		id := fmt.Sprintf("img-%d", i)
		if !v.Images[id].Equal(want) {
			t.Errorf("image %s = %v, want %v", id, v.Images[id], want)
		}
		if !v.Volumes[id].Equal(want) {
			t.Errorf("volume %s = %v, want %v", id, v.Volumes[id], want)
		}
	}
}

// Without the save mutex an older snapshot can be renamed over a newer one,
// so a worker's own use can be missing from the file after its Save returned.
func TestConcurrentSaveKeepsLatest(t *testing.T) {
	const workers, iterations = 8, 15
	path := filepath.Join(t.TempDir(), "state.json")
	l := New()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range iterations {
				id := fmt.Sprintf("img-%d-%d", w, i)
				l.TouchImage(id, t1.Add(time.Duration(i)*time.Second))
				if err := l.Save(path, t1); err != nil {
					t.Errorf("Save: %v", err)
					return
				}
				saved, _, err := Load(path, time.Now())
				if err != nil {
					t.Errorf("Load: %v", err)
					return
				}
				if _, ok := saved.View().Images[id]; !ok {
					t.Errorf("%s is missing from the file after its Save returned", id)
					return
				}
			}
		})
	}
	wg.Wait()
	if l.Dirty() {
		t.Error("dirty after every worker's last Save")
	}
	got, _, err := Load(path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.View(), l.View()) {
		t.Errorf("file view has %d images, memory has %d", len(got.View().Images), len(l.View().Images))
	}
}
