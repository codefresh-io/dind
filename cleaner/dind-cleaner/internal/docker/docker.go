package docker

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

type PruneOptions struct {
	Until        time.Time
	All          bool
	MaxUsedBytes int64
}

// The event types and actions the cleaner acts on, as Docker names them.
const (
	EventContainer = string(events.ContainerEventType)
	EventImage     = string(events.ImageEventType)
	EventVolume    = string(events.VolumeEventType)

	ActionCreate  = string(events.ActionCreate)
	ActionStart   = string(events.ActionStart)
	ActionDie     = string(events.ActionDie)
	ActionDestroy = string(events.ActionDestroy)
	ActionPull    = string(events.ActionPull)
	ActionTag     = string(events.ActionTag)
	ActionLoad    = string(events.ActionLoad)
	ActionImport  = string(events.ActionImport)
	ActionPush    = string(events.ActionPush)
	ActionSave    = string(events.ActionSave)
	ActionDelete  = string(events.ActionDelete)
	ActionMount   = string(events.ActionMount)
	ActionUnmount = string(events.ActionUnmount)
)

type RemoveContainerOptions struct {
	Force         bool
	RemoveVolumes bool
}

type Event struct {
	Type   string
	Action string
	ID     string
	Image  string
	Time   time.Time
}

type Client struct {
	api     *client.Client
	timeout time.Duration
}

func NewClient(timeout time.Duration, opts ...client.Opt) (*Client, error) {
	api, err := client.New(append([]client.Opt{client.FromEnv}, opts...)...)
	if err != nil {
		return nil, err
	}
	return &Client{api: api, timeout: timeout}, nil
}

func IsNotFound(err error) bool {
	return cerrdefs.IsNotFound(err)
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

func (c *Client) Snapshot(ctx context.Context) (inventory.Snapshot, error) {
	var snap inventory.Snapshot
	var err error
	if snap.Images, err = c.images(ctx, client.Filters{}); err != nil {
		return inventory.Snapshot{}, err
	}
	if snap.Volumes, err = c.volumes(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	if snap.Containers, err = c.Containers(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	if snap.BuildCache, err = c.buildCache(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	return snap, nil
}

func (c *Client) images(ctx context.Context, filters client.Filters) ([]inventory.Image, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.ImageList(ctx, client.ImageListOptions{Filters: filters})
	if err != nil {
		return nil, err
	}
	var out []inventory.Image
	for _, s := range res.Items {
		out = append(out, toImage(s))
	}
	return out, nil
}

func (c *Client) volumes(ctx context.Context) ([]inventory.Volume, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return nil, err
	}
	var out []inventory.Volume
	for _, v := range res.Items {
		out = append(out, toVolume(v))
	}
	return out, nil
}

func (c *Client) buildCache(ctx context.Context) ([]inventory.CacheRecord, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.DiskUsage(ctx, client.DiskUsageOptions{BuildCache: true, Verbose: true})
	if err != nil {
		return nil, err
	}
	var out []inventory.CacheRecord
	for _, r := range res.BuildCache.Items {
		out = append(out, toCacheRecord(r))
	}
	return out, nil
}

func (c *Client) Containers(ctx context.Context) ([]inventory.Container, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	var out []inventory.Container
	for _, s := range res.Items {
		out = append(out, toContainer(s))
	}
	return out, nil
}

func (c *Client) ContainerImage(ctx context.Context, containerID string) (string, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	return res.Container.Image, nil
}

func (c *Client) ImageID(ctx context.Context, ref string) (string, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

func (c *Client) ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error) {
	return c.images(ctx, client.Filters{}.Add("label", label))
}

func (c *Client) RemoveImage(ctx context.Context, id string) error {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	_, err := c.api.ImageRemove(ctx, id, client.ImageRemoveOptions{Force: true, PruneChildren: true})
	return err
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	_, err := c.api.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	return err
}

func (c *Client) RemoveContainer(ctx context.Context, id string, o RemoveContainerOptions) error {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	_, err := c.api.ContainerRemove(ctx, id, client.ContainerRemoveOptions{RemoveVolumes: o.RemoveVolumes, Force: o.Force})
	return err
}

func (c *Client) PruneBuildCache(ctx context.Context, o PruneOptions) (int, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	res, err := c.api.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		All:          o.All,
		MaxUsedSpace: o.MaxUsedBytes,
		Filters:      client.Filters{}.Add("until", stamp(o.Until)),
	})
	if err != nil {
		return 0, err
	}
	return len(res.Report.CachesDeleted), nil
}

func (c *Client) PruneNetworks(ctx context.Context) error {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	_, err := c.api.NetworkPrune(ctx, client.NetworkPruneOptions{})
	return err
}

// Events follows the events of the given types. It is not bounded by the
// call timeout: the sequence lasts as long as ctx. When the stream breaks,
// the sequence yields the error and ends.
func (c *Client) Events(ctx context.Context, since time.Time, types ...string) iter.Seq2[Event, error] {
	return c.events(ctx, client.EventsListOptions{
		Since:   stamp(since),
		Filters: client.Filters{}.Add("type", types...),
	})
}

// Replay is not filtered by type, so the caller can tell whether Docker's
// event buffer was full. Docker ends a request with until by itself, so the
// call timeout bounds it.
func (c *Client) Replay(ctx context.Context, since, until time.Time) ([]Event, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	var out []Event
	for event, err := range c.events(ctx, client.EventsListOptions{Since: stamp(since), Until: stamp(until)}) {
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

// events yields the events of one request. The end of a bounded request is
// not an error. The request is cancelled when the caller stops ranging.
func (c *Client) events(ctx context.Context, opts client.EventsListOptions) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		res := c.api.Events(ctx, opts)
		for {
			select {
			case m := <-res.Messages:
				if !yield(toEvent(m), nil) {
					return
				}
			case err := <-res.Err:
				if err != nil && !errors.Is(err, io.EOF) {
					yield(Event{}, err)
				}
				return
			}
		}
	}
}
