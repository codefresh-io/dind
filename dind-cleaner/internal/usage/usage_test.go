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
	log := New()
	log.TouchImage("a", t2)
	log.TouchImage("a", t1)
	log.TouchVolume("v", t2)
	log.TouchVolume("v", t1)
	view := log.View()
	if !view.Images["a"].Equal(t2) {
		t.Errorf("image a = %v, want %v", view.Images["a"], t2)
	}
	if !view.Volumes["v"].Equal(t2) {
		t.Errorf("volume v = %v, want %v", view.Volumes["v"], t2)
	}
}

func TestDrop(t *testing.T) {
	log := New()
	log.TouchImage("a", t1)
	log.TouchVolume("v", t1)
	log.DropImage("a")
	log.DropVolume("v")
	view := log.View()
	if _, ok := view.Images["a"]; ok {
		t.Error("image a still present")
	}
	if _, ok := view.Volumes["v"]; ok {
		t.Error("volume v still present")
	}
}

func TestReconcile(t *testing.T) {
	log := New()
	log.TouchImage("a", t1)
	log.TouchImage("gone", t1)
	log.TouchVolume("oldv", t1)
	if err := log.Save(filepath.Join(t.TempDir(), "s.json"), t1); err != nil {
		t.Fatal(err)
	}
	if log.IsDirty() {
		t.Fatal("dirty after Save")
	}
	log.Reconcile(inventory.Snapshot{
		Images:  []inventory.Image{{ID: "a"}, {ID: "b"}},
		Volumes: []inventory.Volume{{Name: "v"}},
	}, t2)
	view := log.View()
	wantImages := map[string]time.Time{"a": t1, "b": t2}
	wantVolumes := map[string]time.Time{"v": t2}
	if !reflect.DeepEqual(view.Images, wantImages) {
		t.Errorf("Images = %v, want %v", view.Images, wantImages)
	}
	if !reflect.DeepEqual(view.Volumes, wantVolumes) {
		t.Errorf("Volumes = %v, want %v", view.Volumes, wantVolumes)
	}
	if !log.IsDirty() {
		t.Error("not dirty after Reconcile changed entries")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cleaner")
	path := filepath.Join(dir, "state.json")
	podStart := t1.Add(-time.Hour)
	log := New()
	log.TouchImage("a", t1)
	log.TouchVolume("v", t2)
	if !log.IsDirty() {
		t.Fatal("not dirty after touch")
	}
	if err := log.Save(path, podStart); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if log.IsDirty() {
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
	if !reflect.DeepEqual(got.View(), log.View()) {
		t.Errorf("View = %v, want %v", got.View(), log.View())
	}
	if !meta.IsFound || !meta.PodStart.Equal(podStart) {
		t.Errorf("Meta = %+v, want Found and PodStart %v", meta, podStart)
	}
	if meta.Age < 0 {
		t.Errorf("Age = %v, want >= 0", meta.Age)
	}
	if info, err := os.Stat(path); err != nil || !meta.Written.Equal(info.ModTime()) {
		t.Errorf("Written = %v, want the file's modification time (stat: %v, %v)", meta.Written, info, err)
	}
	if !meta.IsSamePod(podStart) || meta.IsSamePod(podStart.Add(time.Second)) || (Meta{PodStart: podStart}).IsSamePod(podStart) {
		t.Errorf("IsSamePod is not true only for a found file with pod start %v", podStart)
	}
	if got.IsDirty() {
		t.Error("loaded log is dirty")
	}
}

func TestSaveReplacesALeftoverTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path+".tmp", []byte(`{"version":1,"images":{"half`), 0o600); err != nil {
		t.Fatal(err)
	}
	log := New()
	log.TouchImage("sha256:a", t1)
	if err := log.Save(path, t1); err != nil {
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
	if !reflect.DeepEqual(got.View(), log.View()) {
		t.Errorf("View = %v, want %v", got.View(), log.View())
	}
}

func TestLoadMissing(t *testing.T) {
	log, meta, err := Load(filepath.Join(t.TempDir(), "absent.json"), t1)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if log == nil {
		t.Fatal("nil Log")
	}
	if meta.IsFound {
		t.Errorf("Meta = %+v, want Found false", meta)
	}
	view := log.View()
	if len(view.Images) != 0 || len(view.Volumes) != 0 {
		t.Errorf("View = %v, want empty", view)
	}
}

func TestLoadUnusable(t *testing.T) {
	for _, content := range []string{``, `{`, `[]`, `{"version":2,"images":{}}`} {
		t.Run(content, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			log, meta, err := Load(path, t1)
			if err == nil {
				t.Error("err = nil, want error")
			}
			if log != nil {
				t.Errorf("Log = %+v, want nil with the error", log.View())
			}
			if meta.IsFound {
				t.Errorf("Meta = %+v, want Found false", meta)
			}
		})
	}
}

func TestSaveFailureKeepsDirty(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	log := New()
	log.TouchImage("a", t1)
	if err := log.Save(filepath.Join(file, "state.json"), t1); err == nil {
		t.Error("Save err = nil, want error")
	}
	if !log.IsDirty() {
		t.Error("Dirty() = false after failed Save")
	}
}

func TestConcurrentUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	log := New()
	const workers, perWorker = 8, 50
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := fmt.Sprintf("img-%d", i)
				log.TouchImage(id, t1.Add(time.Duration(worker)*time.Minute))
				log.TouchVolume(id, t1.Add(time.Duration(worker)*time.Minute))
				_ = log.View()
				_ = log.IsDirty()
				if err := log.Save(path, t1); err != nil {
					t.Errorf("Save: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	want := t1.Add((workers - 1) * time.Minute)
	view := log.View()
	if len(view.Images) != perWorker || len(view.Volumes) != perWorker {
		t.Fatalf("got %d images, %d volumes, want %d each", len(view.Images), len(view.Volumes), perWorker)
	}
	for i := 0; i < perWorker; i++ {
		id := fmt.Sprintf("img-%d", i)
		if !view.Images[id].Equal(want) {
			t.Errorf("image %s = %v, want %v", id, view.Images[id], want)
		}
		if !view.Volumes[id].Equal(want) {
			t.Errorf("volume %s = %v, want %v", id, view.Volumes[id], want)
		}
	}
}

// Without the save mutex an older snapshot can be renamed over a newer one,
// so a worker's own use can be missing from the file after its Save returned.
func TestConcurrentSaveKeepsLatest(t *testing.T) {
	const workers, iterations = 8, 15
	path := filepath.Join(t.TempDir(), "state.json")
	log := New()
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := range iterations {
				id := fmt.Sprintf("img-%d-%d", worker, i)
				log.TouchImage(id, t1.Add(time.Duration(i)*time.Second))
				if err := log.Save(path, t1); err != nil {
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
	if log.IsDirty() {
		t.Error("dirty after every worker's last Save")
	}
	got, _, err := Load(path, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.View(), log.View()) {
		t.Errorf("file view has %d images, memory has %d", len(got.View().Images), len(log.View().Images))
	}
}
