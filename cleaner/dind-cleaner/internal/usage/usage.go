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
	Found    bool
	PodStart time.Time
	Written  time.Time
	Age      time.Duration
}

// SamePod reports whether the cleaner was restarted inside the pod that wrote
// the state file.
func (m Meta) SamePod(podStart time.Time) bool {
	return m.Found && m.PodStart.Equal(podStart)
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
	var sf stateFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, Meta{}, fmt.Errorf("parse usage log %s: %w", path, err)
	}
	if sf.Version != stateVersion {
		return nil, Meta{}, fmt.Errorf("usage log %s: unsupported version %d", path, sf.Version)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, Meta{}, fmt.Errorf("stat usage log %s: %w", path, err)
	}
	l := New()
	maps.Copy(l.images, sf.Images)
	maps.Copy(l.volumes, sf.Volumes)
	return l, Meta{Found: true, PodStart: sf.PodStart, Written: info.ModTime(), Age: max(now.Sub(info.ModTime()), 0)}, nil
}

func (l *Log) Save(path string, podStart time.Time) error {
	l.saveMu.Lock()
	defer l.saveMu.Unlock()
	l.mu.Lock()
	data, err := json.Marshal(stateFile{
		Version:  stateVersion,
		PodStart: podStart,
		Images:   l.images,
		Volumes:  l.volumes,
	})
	generation := l.changes
	l.mu.Unlock()
	if err != nil {
		return fmt.Errorf("encode usage log: %w", err)
	}
	if err := writeAtomic(path, data); err != nil {
		return err
	}
	l.mu.Lock()
	l.saved = generation
	l.mu.Unlock()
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
	tmp, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create usage log temp file: %w", err)
	}
	fail := func(err error) error {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(fmt.Errorf("write usage log: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("sync usage log: %w", err))
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close usage log: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("replace usage log: %w", err)
	}
	return nil
}

func (l *Log) TouchImage(id string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.touch(l.images, id, at)
}

func (l *Log) TouchVolume(name string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.touch(l.volumes, name, at)
}

func (l *Log) touch(m map[string]time.Time, key string, at time.Time) {
	if cur, ok := m[key]; ok && !at.After(cur) {
		return
	}
	m[key] = at
	l.changes++
}

func (l *Log) DropImage(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop(l.images, id)
}

func (l *Log) DropVolume(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop(l.volumes, name)
}

func (l *Log) drop(m map[string]time.Time, key string) {
	if _, ok := m[key]; ok {
		delete(m, key)
		l.changes++
	}
}

func (l *Log) Reconcile(s inventory.Snapshot, unknownAt time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	imageIDs := make([]string, len(s.Images))
	for i, img := range s.Images {
		imageIDs[i] = img.ID
	}
	volumeNames := make([]string, len(s.Volumes))
	for i, v := range s.Volumes {
		volumeNames[i] = v.Name
	}
	l.reconcile(l.images, imageIDs, unknownAt)
	l.reconcile(l.volumes, volumeNames, unknownAt)
}

func (l *Log) reconcile(m map[string]time.Time, present []string, unknownAt time.Time) {
	keep := make(map[string]struct{}, len(present))
	for _, key := range present {
		keep[key] = struct{}{}
		if _, ok := m[key]; !ok {
			m[key] = unknownAt
			l.changes++
		}
	}
	for key := range m {
		if _, ok := keep[key]; !ok {
			delete(m, key)
			l.changes++
		}
	}
}

func (l *Log) View() View {
	l.mu.Lock()
	defer l.mu.Unlock()
	return View{Images: maps.Clone(l.images), Volumes: maps.Clone(l.volumes)}
}

func (l *Log) Dirty() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changes != l.saved
}
