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

func NewClient(timeout time.Duration, options ...client.Opt) (*Client, error) {
	api, err := client.New(append([]client.Opt{client.FromEnv}, options...)...)
	if err != nil {
		return nil, err
	}
	return &Client{api: api, timeout: timeout}, nil
}

func IsNotFound(err error) bool {
	return cerrdefs.IsNotFound(err)
}

func (cli *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cli.timeout)
}

func (cli *Client) Snapshot(ctx context.Context) (inventory.Snapshot, error) {
	var snapshot inventory.Snapshot
	var err error
	if snapshot.Images, err = cli.images(ctx, client.Filters{}); err != nil {
		return inventory.Snapshot{}, err
	}
	if snapshot.Volumes, err = cli.volumes(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	if snapshot.Containers, err = cli.Containers(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	if snapshot.BuildCache, err = cli.buildCache(ctx); err != nil {
		return inventory.Snapshot{}, err
	}
	return snapshot, nil
}

func (cli *Client) images(ctx context.Context, filters client.Filters) ([]inventory.Image, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.ImageList(ctx, client.ImageListOptions{Filters: filters})
	if err != nil {
		return nil, err
	}
	var out []inventory.Image
	for _, item := range result.Items {
		out = append(out, toImage(item))
	}
	return out, nil
}

func (cli *Client) volumes(ctx context.Context) ([]inventory.Volume, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return nil, err
	}
	var out []inventory.Volume
	for _, item := range result.Items {
		out = append(out, toVolume(item))
	}
	return out, nil
}

func (cli *Client) buildCache(ctx context.Context) ([]inventory.CacheRecord, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.DiskUsage(ctx, client.DiskUsageOptions{BuildCache: true, Verbose: true})
	if err != nil {
		return nil, err
	}
	var out []inventory.CacheRecord
	for _, record := range result.BuildCache.Items {
		out = append(out, toCacheRecord(record))
	}
	return out, nil
}

func (cli *Client) Containers(ctx context.Context) ([]inventory.Container, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	var out []inventory.Container
	for _, item := range result.Items {
		out = append(out, toContainer(item))
	}
	return out, nil
}

func (cli *Client) ContainerImage(ctx context.Context, containerID string) (string, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	return result.Container.Image, nil
}

func (cli *Client) ImageID(ctx context.Context, ref string) (string, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	return result.ID, nil
}

func (cli *Client) ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error) {
	return cli.images(ctx, client.Filters{}.Add("label", label))
}

func (cli *Client) RemoveImage(ctx context.Context, id string) error {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	_, err := cli.api.ImageRemove(ctx, id, client.ImageRemoveOptions{Force: true, PruneChildren: true})
	return err
}

func (cli *Client) RemoveVolume(ctx context.Context, name string) error {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	_, err := cli.api.VolumeRemove(ctx, name, client.VolumeRemoveOptions{})
	return err
}

func (cli *Client) RemoveContainer(ctx context.Context, id string, options RemoveContainerOptions) error {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	_, err := cli.api.ContainerRemove(ctx, id, client.ContainerRemoveOptions{RemoveVolumes: options.RemoveVolumes, Force: options.Force})
	return err
}

func (cli *Client) PruneBuildCache(ctx context.Context, options PruneOptions) (int, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	result, err := cli.api.BuildCachePrune(ctx, client.BuildCachePruneOptions{
		All:          options.All,
		MaxUsedSpace: options.MaxUsedBytes,
		Filters:      client.Filters{}.Add("until", stamp(options.Until)),
	})
	if err != nil {
		return 0, err
	}
	return len(result.Report.CachesDeleted), nil
}

func (cli *Client) PruneNetworks(ctx context.Context) error {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	_, err := cli.api.NetworkPrune(ctx, client.NetworkPruneOptions{})
	return err
}

// Events follows the events of the given types. It is not bounded by the
// call timeout: the sequence lasts as long as ctx. When the stream breaks,
// the sequence yields the error and ends.
func (cli *Client) Events(ctx context.Context, since time.Time, types ...string) iter.Seq2[Event, error] {
	return cli.events(ctx, client.EventsListOptions{
		Since:   stamp(since),
		Filters: client.Filters{}.Add("type", types...),
	})
}

// Replay is not filtered by type, so the caller can tell whether Docker's
// event buffer was full. Docker ends a request with until by itself, so the
// call timeout bounds it.
func (cli *Client) Replay(ctx context.Context, since, until time.Time) ([]Event, error) {
	ctx, cancel := cli.withTimeout(ctx)
	defer cancel()
	var out []Event
	for event, err := range cli.events(ctx, client.EventsListOptions{Since: stamp(since), Until: stamp(until)}) {
		if err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

// events yields the events of one request. The end of a bounded request is
// not an error. The request is cancelled when the caller stops ranging.
func (cli *Client) events(ctx context.Context, options client.EventsListOptions) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := cli.api.Events(ctx, options)
		for {
			select {
			case message := <-result.Messages:
				if !yield(toEvent(message), nil) {
					return
				}
			case err := <-result.Err:
				if err != nil && !errors.Is(err, io.EOF) {
					yield(Event{}, err)
				}
				return
			}
		}
	}
}
