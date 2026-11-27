package inventory

import "time"

type Image struct {
	ID      string
	Tags    []string
	Digests []string
	Created time.Time
	Labels  map[string]string
}

type Volume struct {
	Name      string
	Created   time.Time
	Anonymous bool
}

type CacheRecord struct {
	ID       string
	Type     string
	Size     int64
	Created  time.Time
	LastUsed time.Time
	InUse    bool
	Shared   bool
}

type Container struct {
	ID, ImageID string
	State       string
	Created     time.Time
	Volumes     []string
}

type Snapshot struct {
	Images     []Image
	Volumes    []Volume
	BuildCache []CacheRecord
	Containers []Container
}
