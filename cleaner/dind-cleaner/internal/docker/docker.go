package docker

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/codefresh-io/dind-cleaner/internal/inventory"
)

type API interface {
	Snapshot(ctx context.Context) (inventory.Snapshot, error)
	Containers(ctx context.Context) ([]inventory.Container, error)
	ContainerImage(ctx context.Context, containerID string) (string, error)
	ImageID(ctx context.Context, ref string) (string, error)
	ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error)
	RemoveImage(ctx context.Context, id string) error
	RemoveVolume(ctx context.Context, name string) error
	RemoveContainer(ctx context.Context, id string, force, removeVolumes bool) error
	PruneBuildCache(ctx context.Context, o PruneOptions) (deleted int, err error)
	PruneNetworks(ctx context.Context) error
}

type PruneOptions struct {
	Until        time.Time
	All          bool
	MaxUsedBytes int64
}

type Event struct {
	Type, Action string
	ID           string
	Image        string
	Time         time.Time
}

type Client struct {
	api     *client.Client
	timeout time.Duration
}

var _ API = (*Client)(nil)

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

func (c *Client) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

func (c *Client) Snapshot(ctx context.Context) (inventory.Snapshot, error) {
	var snap inventory.Snapshot

	callCtx, cancel := c.call(ctx)
	images, err := c.api.ImageList(callCtx, client.ImageListOptions{})
	cancel()
	if err != nil {
		return inventory.Snapshot{}, err
	}
	for _, s := range images.Items {
		snap.Images = append(snap.Images, toImage(s))
	}

	callCtx, cancel = c.call(ctx)
	volumes, err := c.api.VolumeList(callCtx, client.VolumeListOptions{})
	cancel()
	if err != nil {
		return inventory.Snapshot{}, err
	}
	for _, v := range volumes.Items {
		snap.Volumes = append(snap.Volumes, toVolume(v))
	}

	if snap.Containers, err = c.Containers(ctx); err != nil {
		return inventory.Snapshot{}, err
	}

	callCtx, cancel = c.call(ctx)
	usage, err := c.api.DiskUsage(callCtx, client.DiskUsageOptions{BuildCache: true, Verbose: true})
	cancel()
	if err != nil {
		return inventory.Snapshot{}, err
	}
	for _, r := range usage.BuildCache.Items {
		snap.BuildCache = append(snap.BuildCache, toCacheRecord(r))
	}
	return snap, nil
}

func (c *Client) Containers(ctx context.Context) ([]inventory.Container, error) {
	ctx, cancel := c.call(ctx)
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
	ctx, cancel := c.call(ctx)
	defer cancel()
	res, err := c.api.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	return res.Container.Image, nil
}

func (c *Client) ImageID(ctx context.Context, ref string) (string, error) {
	ctx, cancel := c.call(ctx)
	defer cancel()
	res, err := c.api.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

func (c *Client) ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error) {
	ctx, cancel := c.call(ctx)
	defer cancel()
	res, err := c.api.ImageList(ctx, client.ImageListOptions{Filters: client.Filters{}.Add("label", label)})
	if err != nil {
		return nil, err
	}
	var images []inventory.Image
	for _, s := range res.Items {
		images = append(images, toImage(s))
	}
	return images, nil
}

func (c *Client) RemoveImage(ctx context.Context, id string) error {
	ctx, cancel := c.call(ctx)
	defer cancel()
	_, err := c.api.ImageRemove(ctx, id, client.ImageRemoveOptions{Force: true, PruneChildren: true})
	return err
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	ctx, cancel := c.call(ctx)
	defer cancel()
	_, err := c.api.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	return err
}

func (c *Client) RemoveContainer(ctx context.Context, id string, force, removeVolumes bool) error {
	ctx, cancel := c.call(ctx)
	defer cancel()
	_, err := c.api.ContainerRemove(ctx, id, client.ContainerRemoveOptions{RemoveVolumes: removeVolumes, Force: force})
	return err
}

func (c *Client) PruneBuildCache(ctx context.Context, o PruneOptions) (int, error) {
	ctx, cancel := c.call(ctx)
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
	ctx, cancel := c.call(ctx)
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
	ctx, cancel := c.call(ctx)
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
