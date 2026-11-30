package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

const stateVersion = 1

type Log struct {
	saveMu  sync.Mutex
	mu      sync.Mutex
	images  map[string]time.Time
	volumes map[string]time.Time
	changes uint64
	saved   uint64
}

type View struct {
	Images  map[string]time.Time
	Volumes map[string]time.Time
}

type Meta struct {
	IsFound  bool
	PodStart time.Time
	Written  time.Time
	Age      time.Duration
}

// IsSamePod reports whether the cleaner was restarted inside the pod that wrote
// the state file.
func (meta Meta) IsSamePod(podStart time.Time) bool {
	return meta.IsFound && meta.PodStart.Equal(podStart)
}

type stateFile struct {
	Version  int                  `json:"version"`
	PodStart time.Time            `json:"podStart"`
	Images   map[string]time.Time `json:"images"`
	Volumes  map[string]time.Time `json:"volumes"`
}

func New() *Log {
	return &Log{images: map[string]time.Time{}, volumes: map[string]time.Time{}}
}

// Load reads the usage log from the state file at path. A missing file is an
// empty log, not an error.
func Load(path string, now time.Time) (*Log, Meta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return New(), Meta{}, nil
		}
		return nil, Meta{}, fmt.Errorf("read usage log %s: %w", path, err)
	}
	var saved stateFile
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, Meta{}, fmt.Errorf("parse usage log %s: %w", path, err)
	}
	if saved.Version != stateVersion {
		return nil, Meta{}, fmt.Errorf("usage log %s: unsupported version %d", path, saved.Version)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, Meta{}, fmt.Errorf("stat usage log %s: %w", path, err)
	}
	log := New()
	maps.Copy(log.images, saved.Images)
	maps.Copy(log.volumes, saved.Volumes)
	return log, Meta{IsFound: true, PodStart: saved.PodStart, Written: info.ModTime(), Age: max(now.Sub(info.ModTime()), 0)}, nil
}

func (log *Log) Save(path string, podStart time.Time) error {
	log.saveMu.Lock()
	defer log.saveMu.Unlock()
	log.mu.Lock()
	data, err := json.Marshal(stateFile{
		Version:  stateVersion,
		PodStart: podStart,
		Images:   log.images,
		Volumes:  log.volumes,
	})
	generation := log.changes
	log.mu.Unlock()
	if err != nil {
		return fmt.Errorf("encode usage log: %w", err)
	}
	if err := writeAtomic(path, data); err != nil {
		return err
	}
	log.mu.Lock()
	log.saved = generation
	log.mu.Unlock()
	return nil
}

// writeAtomic writes data to a temporary file next to path and renames it
// into place. The temporary name is fixed: saves are serialized, and the next
// save overwrites the file a cleaner killed before the rename left behind.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create usage log directory: %w", err)
	}
	tmpName := path + ".tmp"
	temp, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create usage log temp file: %w", err)
	}
	fail := func(err error) error {
		temp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := temp.Write(data); err != nil {
		return fail(fmt.Errorf("write usage log: %w", err))
	}
	if err := temp.Sync(); err != nil {
		return fail(fmt.Errorf("sync usage log: %w", err))
	}
	if err := temp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close usage log: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("replace usage log: %w", err)
	}
	return nil
}

func (log *Log) TouchImage(id string, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.touch(log.images, id, at)
}

func (log *Log) TouchVolume(name string, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.touch(log.volumes, name, at)
}

func (log *Log) touch(times map[string]time.Time, key string, at time.Time) {
	if current, ok := times[key]; ok && !at.After(current) {
		return
	}
	times[key] = at
	log.changes++
}

func (log *Log) DropImage(id string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.drop(log.images, id)
}

func (log *Log) DropVolume(name string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.drop(log.volumes, name)
}

func (log *Log) drop(times map[string]time.Time, key string) {
	if _, ok := times[key]; ok {
		delete(times, key)
		log.changes++
	}
}

func (log *Log) Reconcile(snapshot inventory.Snapshot, unknownAt time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	imageIDs := make([]string, len(snapshot.Images))
	for i, image := range snapshot.Images {
		imageIDs[i] = image.ID
	}
	volumeNames := make([]string, len(snapshot.Volumes))
	for i, volume := range snapshot.Volumes {
		volumeNames[i] = volume.Name
	}
	log.reconcile(log.images, imageIDs, unknownAt)
	log.reconcile(log.volumes, volumeNames, unknownAt)
}

func (log *Log) reconcile(times map[string]time.Time, present []string, unknownAt time.Time) {
	keep := make(map[string]struct{}, len(present))
	for _, key := range present {
		keep[key] = struct{}{}
		if _, ok := times[key]; !ok {
			times[key] = unknownAt
			log.changes++
		}
	}
	for key := range times {
		if _, ok := keep[key]; !ok {
			delete(times, key)
			log.changes++
		}
	}
}

func (log *Log) View() View {
	log.mu.Lock()
	defer log.mu.Unlock()
	return View{Images: maps.Clone(log.images), Volumes: maps.Clone(log.volumes)}
}

func (log *Log) IsDirty() bool {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.changes != log.saved
}
