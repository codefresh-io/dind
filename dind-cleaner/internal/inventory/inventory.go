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
	Name        string
	Created     time.Time
	IsAnonymous bool
}

// The build-cache record types that a prune leaves alone unless it is told to
// take everything, as Docker names them.
const (
	CacheInternal = "internal"
	CacheFrontend = "frontend"
)

type CacheRecord struct {
	ID       string
	Type     string
	Size     int64
	Created  time.Time
	LastUsed time.Time
	IsInUse  bool
	IsShared bool
}

// ContainerExited is the state of a container that ran and stopped, as Docker
// names it.
const ContainerExited = "exited"

type Container struct {
	ID      string
	ImageID string
	State   string
	Created time.Time
	Volumes []string
}

type Snapshot struct {
	Images     []Image
	Volumes    []Volume
	BuildCache []CacheRecord
	Containers []Container
}
