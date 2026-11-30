# dind-cleaner

## What it does

`dind-cleaner` is a space manager for the Docker data root of a dind pod. It keeps free space on the data root's filesystem above a level you set. It does this only when space is needed: it removes the least recently used images, volumes and build cache, oldest first, from one shared queue. It uses only the Docker API and `statfs` on the data root. It never reads Docker's on-disk layout and never scans the disk.

Build cache, images and volumes are not cleaned on separate timers. A pipeline that uses its images often keeps them, and one that uses build cache often keeps that.

## Life in the pod

`run.sh` calls the binary twice.

1. `dind-cleaner daemon-config` runs before `dockerd`. It reads `/etc/docker/daemon.json` and writes the effective config to `/run/dind-cleaner/daemon.json`. `run.sh` checks that file with `dockerd --validate`, and `dockerd` starts with `--config-file` pointing at it. If generation fails or `dockerd` rejects the file, `run.sh` logs it and `dockerd` starts with the original file. Startup is never blocked. See [BuildKit backstop](#buildkit-backstop).
2. `dind-cleaner run` starts in the background once `dockerd` answers. If it exits with a non-zero code while the pod is not terminating, `run.sh` starts it again after `CLEANER_RESTART_INTERVAL_SECONDS`. A restarted cleaner gets the same pod start time, so it keeps the same idea of "this build". `--pod-start` is required: without a valid value (a positive whole number of unix seconds) `dind-cleaner run` prints its usage, exits with code 2 and starts nothing. A disabled cleaner exits 0 whatever the flag. The cleaner takes the data root from `DOCKERD_DATA_ROOT` (default `/var/lib/docker`) and the stat directory from `DIND_VOLUME_STAT_DIR` (default `<data root>/dind-volume`); `run.sh` passes both as `--data-root` and `--stat-dir`. With `USE_DIND_IMAGES_LIB` it passes the data root `dockerd` really runs on: the library directory when one was moved into place, and the default root when none was available.

When `CLEANER_ENABLED` is `false`, `daemon-config` writes no file and `run` logs that it is disabled and exits with code 0, so `run.sh` does not restart it. `dockerd` keeps Docker's default build cache garbage collection.

When `CLEANER_DRY_RUN` is on, `daemon-config` writes no file either, so `dockerd` also keeps Docker's default build cache garbage collection. It logs the `builder.gc` section a real run would add. See [Dry run](#dry-run).

When the pod receives SIGTERM, `run.sh` signals the cleaner and waits for its shutdown routine for up to `CLEANER_SHUTDOWN_TIMEOUT_SECONDS` plus two seconds, then kills it. After that it stops the monitor and `dockerd`, which takes about two more seconds. In the worst case shutdown takes about `CLEANER_SHUTDOWN_TIMEOUT_SECONDS` plus six seconds. The chart's grace period is 30 seconds, so keep the timeout at or below about 24.

The shutdown routine:

1. stops evicting at once: a removal in flight is abandoned, though Docker may still complete it;
2. writes the state file;
3. removes all containers, forced, with their anonymous volumes;
4. removes images labelled `io.codefresh.operationName=Exporting volume data` (unless pinned);
5. prunes unused networks;
6. logs the end summary.

Before removing containers it lists only containers, so no slow listing stands between SIGTERM and the first removal. The timeout counts from the start of the routine, so a slow removal that was in flight does not use it up. The routine stops when the timeout expires, whatever is left. It does not run an eviction pass. The loop has kept headroom all along, and the next pod's startup finishes anything that was interrupted.

The startup routine:

1. Load the usage log, wait for the replay of the events since the pod start (see [Usage log](#usage-log)), and reconcile the log with what Docker has. If the pod is terminated during the replay, only the shutdown routine runs.
2. Remove containers created before this pod started, with their anonymous volumes. They are leftovers of an unclean shutdown. These are logged with `tier=0 reason=leftover`.
3. Delete the old cleaner's files in the stat directory (`events/`, `last_cleaned_ts`, `last_cleaned_pod`, `last_pruned_ts`, `last_pruned_pod`, `cleaner_agent_actions_*`). In dry run they are only logged.
4. Run the age sweep, if `CLEANER_MAX_UNUSED_AGE_HOURS` is set.
5. Log the start summary.
6. Enter the loop. If the volume is already below the minimum free level, the first pass runs at once. This does not delay `dockerd`.

### Usage log

Docker keeps no last-use time for images or volumes, so the cleaner records it from the Docker event stream and keeps a state file at `${DIND_VOLUME_STAT_DIR}/cleaner/state.json`. The file holds a schema version, the start time of the pod that last wrote it, and a last-used time per image ID and per volume name. The file is written atomically, through `state.json.tmp` next to it, at most once per `CLEANER_STATE_WRITE_INTERVAL_SECONDS`, and at shutdown. If the cleaner is killed in the middle of a write, the next write replaces the temporary file. An unreadable file or an unknown version means the log starts empty, with a log line.

| Docker event | Effect |
|---|---|
| container `create`, `start` | The container's image is used. Its ID comes from inspecting the container; if that fails (the container is already gone, or the call timed out), the image name in the event is used instead. |
| image `pull`, `tag`, `load`, `import`, `push`, `save` | That image is used. |
| volume `create`, `mount`, `unmount` | That volume is used. |
| image `delete`, volume `destroy` | The entry is dropped. |

Before its first removal the cleaner replays every event since the pod start. It asks Docker for the events from the pod start to now in one request, which Docker ends by itself and `CLEANER_DOCKER_TIMEOUT_SECONDS` bounds. If the request fails it logs `cannot replay the events since the pod start; retrying` and tries again every `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` until it succeeds. The startup routine, including the age sweep, and every eviction pass wait for this catch-up, so they see what the running build used before the cleaner started. After it the cleaner follows the live events from the end of the replay, on two streams: one for volumes, one for containers and images. A container event waits for an inspect of the container, which can be slow on a busy daemon; a volume event needs no Docker call, so on its own stream a volume's use is recorded at once. Each stream reconnects after `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` when it breaks, and its log lines carry `events=volume` or `events=container,image`.

Docker keeps only its last 256 events, of every type. A cleaner restarted inside the pod therefore replays at most those. Uses that are newer than the last state file write and have already left Docker's buffer are lost, and those items may be treated as cache from before this build. When a replay returns 256 events or more and its oldest event is newer than what the log already covers (the last write of a state file this pod wrote, otherwise the pod start), the cleaner logs a warning with both times. See [Reading the log](#reading-the-log). The state file is written every `CLEANER_STATE_WRITE_INTERVAL_SECONDS`, so the window is small.

Build cache needs no log. Docker reports last use for each build cache record.

An image that is used only as the `FROM` base of a BuildKit build emits no Docker event, so the log never sees that use. It ages as unused and can be evicted while a pipeline uses it every build. This does not break the build: the integration tests show that after the base image is removed, the same BuildKit build still succeeds. In that test the base image was still in its registry, so the cost is fetching it again. Pin such images with `CLEANER_KEEP_IMAGES` if that cost matters.

At startup and before each eviction pass the cleaner reconciles the log with Docker:

- Entries for things that no longer exist are dropped.
- Things found at startup with no entry are dated just before the pod start. They count as cache from before this build, and their age starts now. This is what happens on the first run after an upgrade.
- Things that appear later in the same pod without an event are dated now.
- After a restart inside the same pod, things with no entry are also dated now, because they may belong to the running build.

Items with equal last-used times are ordered by Docker's creation time, oldest first. That is only a tie-break. It never feeds the age limit.

## How eviction works

### Levels

Every `CLEANER_CHECK_INTERVAL_SECONDS` the cleaner reads free space and free inodes of the data root's filesystem with `statfs`, on the same basis as `df`. No eviction pass starts unless a level is crossed. The usage log, the state file writes and, when `CLEANER_MAX_UNUSED_AGE_HOURS` is set, the age sweep run regardless.

| Level | Default | Meaning |
|---|---|---|
| min free | 20% | Below this, an eviction pass starts. |
| target free | 25% | A normal pass stops here. |
| emergency free | 10% | Below this, with nothing older left, this build's idle cache may go. |

Free space is the space `df` shows as available. That is what a step that does not run as root can use, and it leaves out the filesystem's root reserve (5% of the size on ext4 by default), which `dockerd` and containers that run as root can still write into. A level given as a percentage is a percentage of the filesystem size. So on ext4 with the defaults, a pass starts when used space is above 75% of the size and stops at 70%. On a filesystem that keeps no reserve, such as XFS, the figures are 80% and 75%.

The levels exist for bytes and for inodes. A pass starts when either is below its minimum and ends when both are at or above the target. Inode levels are skipped when the filesystem reports no inode total. The fallback to defaults, described under [Configuration](#configuration), applies to each resource separately.

### Tier 1: normal

Tier 1 candidates are cache from before this build that nothing is using:

- images with no container (in any state), not pinned;
- volumes with no container, not pinned;
- build cache records that are not in use, not shared with an image and not of type `internal` or `frontend`.

They form one queue, ordered by last use, oldest first, regardless of kind. Unreferenced anonymous volumes from earlier builds go to the front.

### Tier 2: emergency

Tier 2 opens only when free space or free inodes are below their emergency level and tier 1 has no candidates left. Its target is the emergency level plus the normal margin (target minus min; 15% with the defaults). Steps run in this order, least harmful first:

1. This build's idle cache that can be recreated, oldest first: images with no container that carry a registry digest (pulled, or already pushed); build cache that is not in use, now including records shared with images and internal records; unreferenced anonymous volumes.
2. Exited containers, oldest first, with their anonymous volumes. Containers in the `created` state are never touched.
3. This build's images with no container and no registry digest. They were built or loaded locally and not pushed, so a later step may need them and they cannot be pulled again.

An exited container holds its image. After each container removal the pass re-reads the candidates and goes back to step 1, so the image the container held is freed too if space is still short.

### What is never evicted

- anything in use;
- a named volume this build created or mounted;
- pinned items (see [Pins](#pins)).

### What "this build" means

Anything last used at or after the pod start time.

### The idle rule

When space is still below the level and nothing is left to evict, the cleaner logs once that nothing more can be evicted and then idles. It looks again when:

- a container dies or is removed (which may free an image or volume), but not sooner than `CLEANER_WAKE_RECHECK_INTERVAL_SECONDS` after the last pass, because a build can end containers every second;
- free space or free inodes drop below the emergency level, which may unlock tier 2;
- `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS` have passed.

Both intervals count from the end of the last pass. It never loops on an empty queue.

### Mechanics

- One removal at a time. Free space is re-read after each, and the pass stops as soon as the target is met.
- Images are removed by ID, so untagged parent layers go with them. Every image removal is forced, which also removes images that have several tags. This is safe because candidates have no containers. The one exception is a container created from the image between the listing and the removal: it loses its image.
- When the oldest item in the queue is build cache, the cleaner prunes build cache older than the next image or volume in the queue. Tier 1 leaves shared, `internal` and `frontend` records. Tier 2 includes shared and `internal` records. A prune is bounded to the bytes missing to the target. When only inodes are missing it is bounded to the bytes between the minimum and the target level, because BuildKit cannot bound a prune by inodes; the pass then prunes the same batch again until the inode level is met.
- An image, volume or container is tried at most once per pass. A build-cache batch whose prune deleted records stays in the queue, so the pass can prune it again before newer items when a bounded prune falls just short of the target. A failed removal (conflict, in use, has children) skips that item for the rest of the pass. Every Docker call except the event stream is limited by `CLEANER_DOCKER_TIMEOUT_SECONDS`. No single failed removal ends a pass. A failed listing of Docker's contents or a failed free-space read does end it, and the next check retries.
- The space freed per item is the change in free space around the call. It is approximate.

### Age limit

`CLEANER_MAX_UNUSED_AGE_HOURS` is off by default. When set, a sweep at startup and then every `CLEANER_AGE_SWEEP_INTERVAL_SECONDS` removes tier 1 candidates that have been unused for longer than the limit, whatever the free space. A sweep that cannot list Docker's objects is tried again at the next check. Sweep removals are logged with `reason=age-limit`.

## Configuration

All variables are optional. Set them through the chart's `runtime.dind.env`.

| Variable | Default | Meaning |
|---|---|---|
| `CLEANER_ENABLED` | `true` | `false` runs nothing from the cleaner and leaves BuildKit GC at Docker's defaults. |
| `CLEANER_DRY_RUN` | `false` | Log what would be removed and change nothing. See [Dry run](#dry-run). |
| `CLEANER_SPACE_MIN_FREE` | `20%` | Percentage or size with a unit, for example `5GB`. |
| `CLEANER_SPACE_TARGET_FREE` | `25%` | Percentage or size with a unit. |
| `CLEANER_SPACE_EMERGENCY_FREE` | `10%` | Percentage or size with a unit. |
| `CLEANER_INODES_MIN_FREE` | `20%` | Percentage only. |
| `CLEANER_INODES_TARGET_FREE` | `25%` | Percentage only. |
| `CLEANER_INODES_EMERGENCY_FREE` | `10%` | Percentage only. |
| `CLEANER_KEEP_IMAGES` | empty | Glob patterns, comma-separated. |
| `CLEANER_KEEP_VOLUMES` | empty | Glob patterns, comma-separated. |
| `CLEANER_MAX_UNUSED_AGE_HOURS` | off | Whole hours, for example `72`. Off when unset or `0`. |

A size needs a unit, such as `5GB` (5 × 2^30 bytes), `512m` or `4096b`. A bare number such as `20` is invalid, so a forgotten percent sign falls back to the defaults with a log line instead of being read as bytes. A percentage must be greater than 0 and less than 100.

Set the three levels of a resource (space or inodes) together or not at all. All three fall back to the defaults, with a log line, when only one or two of them are set, when one cannot be read, or when they do not satisfy `0 < emergency < min < target < total`. Levels derived from `DISK_USAGE_THRESHOLD` are not used in these cases.

`CLEANER_ENABLED` accepts `true`, `1`, `false` and `0`, ignoring case and surrounding spaces. Any other non-empty value is logged and the old variables decide (see below). `CLEANER_DRY_RUN` ignores case and surrounding spaces, and is on for any non-empty value other than `false` or `0`.

### Timing

No interval or timeout is hard-coded. All of them are whole seconds and must be at least `1`. Any other value falls back to the default with a log line.

| Variable | Default | Meaning |
|---|---|---|
| `CLEANER_CHECK_INTERVAL_SECONDS` | `1` | How often free space and free inodes are read. |
| `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS` | `30` | How often candidates are re-read while nothing is left to evict. |
| `CLEANER_WAKE_RECHECK_INTERVAL_SECONDS` | `5` | The shortest gap between two passes that container exits trigger while nothing is left to evict. |
| `CLEANER_AGE_SWEEP_INTERVAL_SECONDS` | `3600` | How often the age sweep runs. Used only when `CLEANER_MAX_UNUSED_AGE_HOURS` is set. |
| `CLEANER_STATE_WRITE_INTERVAL_SECONDS` | `10` | The shortest gap between two writes of the state file. |
| `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` | `1` | The wait before reconnecting a broken event stream. |
| `CLEANER_RESTART_INTERVAL_SECONDS` | `10` | The wait before `run.sh` restarts a cleaner that exited. |
| `CLEANER_DOCKER_TIMEOUT_SECONDS` | `60` | The limit for a single Docker API call. |
| `CLEANER_SHUTDOWN_TIMEOUT_SECONDS` | `20` | The budget for the shutdown routine. Keep it at or below about 24 with a 30-second grace period. |

### Old variables

| Variable | Handling |
|---|---|
| `DISK_USAGE_THRESHOLD` | Used when none of the three `CLEANER_SPACE_*_FREE` levels is set: min free = 1 − value, target free = min free + 5 points, emergency free = min free / 2. The chart default `0.8` gives the new defaults. It must be strictly between 0 and 1. The old cleaner compared the value with used over total; the new levels count available space, so on ext4 the same value acts five points earlier (see [Levels](#levels)). |
| `INODES_USAGE_THRESHOLD` | The same, for inodes. |
| `CLEANER_DRY_RUN` | Same name, kept. |
| `DISABLE_CLEANER_AGENT` set with `CLEAN_DOCKER` unset | Turns the cleaner off, as before, unless `CLEANER_ENABLED` is set to `true`. |
| `CLEAN_DOCKER`, `DISABLE_CLEANER_AGENT` otherwise | Ignored. |
| `CLEAN_PERIOD_SECONDS`, `CLEAN_PERIOD_BUILDS`, `IMAGE_RETAIN_PERIOD`, `VOLUMES_RETAIN_PERIOD` | Ignored. They are not mapped to the age limit, because the old 4-hour default would bring back the loss of cache that the cleaner avoids. |

At startup one log line lists every old variable that is set and what was done with it.

## Pins

`CLEANER_KEEP_IMAGES` and `CLEANER_KEEP_VOLUMES` take comma-separated glob patterns. A pattern matches any of an image's tags or digests, or a volume's name.

- `*` is the only wildcard. It matches any run of characters, including `/`.
- Matching is case-sensitive and uses the reference exactly as Docker lists it. Write `alpine:3.20`, not `docker.io/library/alpine:3.20`.
- An image pattern with no tag, no digest and no `*`, such as `codefresh/fs-ops`, matches nothing, because Docker lists an image as `repository:tag` or `repository@digest`. The cleaner logs a note for such a pattern at startup. Write `codefresh/fs-ops:*` to pin every tag.
- A pinned item is never removed, including at shutdown.
- A container that mounts a pinned volume is removed without its volumes.
- There are no built-in pins.

Examples:

```
CLEANER_KEEP_IMAGES=alpine:*,quay.io/codefresh/*
CLEANER_KEEP_VOLUMES=shared-cache,go-mod-*
```

## BuildKit backstop

`dockerd` accepts build cache garbage collection settings only in its config file, and only as absolute sizes. `daemon-config` reads the mounted `daemon.json` and writes an effective copy.

If the input already has a `builder.gc` section, it is copied unchanged and a log line says the customer's GC rules are in effect. A customer's own `builder.gc` is never changed and wins.

Otherwise `daemon-config` adds one rule:

```json
{"builder": {"gc": {"enabled": true, "policy": [{"all": true, "minFreeSpace": "<bytes>", "maxUsedSpace": "<bytes>"}]}}}
```

- `minFreeSpace` is half of the emergency free level plus the filesystem's root reserve, in bytes. BuildKit counts the reserve (ext4 keeps 5% for root by default) as free space, while the cleaner measures free space as `df` does. The reserve is the difference between the filesystem's free and available blocks. It is zero on filesystems that keep none. A filesystem that was filled into its reserve reports no available blocks, and the difference is then only what is left of the reserve. In that case `daemon-config` assumes the reserve is at least 5% of the size, ext4's default, and logs a warning.
- `maxUsedSpace` is the filesystem size. It only keeps the rule inert above the `minFreeSpace` level.

With this rule BuildKit removes build cache only if free space, as `df` shows it, falls below half the emergency level. That should happen only if the cleaner is not running or cannot keep up.

The rule replaces all of Docker's default rules. One of them removes cache mounts, local sources and git checkouts that were unused for 48 hours. With the backstop that rule is not in effect: these records stay until space is needed, like any other build cache.

## Reading the log

The cleaner logs to stdout, one line per event. Each line starts with `time=` and `level=`, and carries `component=dind-cleaner` right after `msg`. The examples below leave out `time=` and `component=`. `last_used` is in UTC.

Start summary, once at startup:

```
level=INFO msg="cleaner started" free_bytes=400 total_bytes=1000 free_inodes=20 total_inodes=50 min_free_bytes=200 target_free_bytes=250 emergency_free_bytes=100 min_free_inodes=10 target_free_inodes=12 emergency_free_inodes=5 images=3 volumes=2 build_cache_records=7 build_cache_bytes=123 state_found=true state_age_seconds=90
```

`min_free_bytes`, `target_free_bytes` and `emergency_free_bytes` are the space levels in effect, and the `_inodes` fields the inode levels, after any fallback to the defaults. The inode levels are 0 when the filesystem reports no inode total.

When the replay at startup may have missed events (see [Usage log](#usage-log)), once:

```
level=WARN msg="events between covered and oldest_replayed were not replayed; items used only then may be treated as cache from before this build" covered=2026-11-27T10:00:00Z oldest_replayed=2026-11-27T10:00:07Z
```

One line for each eviction:

```
level=INFO msg=evicted kind=image id=sha256:abc tags=a:1,b:2 last_used=2026-11-27T10:00:00Z tier=1 reason=below-min-free freed_bytes_approx=1048576 free_before_bytes=100 free_after_bytes=1048676
```

When nothing more can be evicted, once per idle period:

```
level=INFO msg="nothing left to evict" free_bytes=150 images_in_use=1 volumes_in_use=2 build_cache_in_use=3 containers=4 pinned=5 this_build=6
```

End summary, at shutdown:

```
level=INFO msg="cleaner finished" tier0_evictions=0 tier0_freed_bytes_approx=0 tier1_evictions=2 tier1_freed_bytes_approx=300 tier2_evictions=0 tier2_freed_bytes_approx=0 shutdown_containers_removed=4 shutdown_export_images_removed=1 free_bytes=500
```

`shutdown_containers_removed` and `shutdown_export_images_removed` count the containers and the "Exporting volume data" images the shutdown routine removed.

`kind` is `image`, `volume`, `build-cache` or `container`. `tags` appears for images that have them. `last_used` is the item's last use in the usage log. For a container it is the creation time. For build cache it is the oldest record in the batch, and `id` reads `until <RFC3339 time>`: the batch is every record last used before that time.

`tier` is the stage of eviction:

| `tier` | Meaning |
|---|---|
| `0` | Leftover containers from an unclean shutdown, removed at startup. |
| `1` | Normal eviction, and the age sweep. |
| `2` | Emergency eviction. |

`reason` is why the item went:

| `reason` | Meaning |
|---|---|
| `below-min-free` | Free space or inodes were below the minimum (tier 1). |
| `emergency` | Free space or inodes were below the emergency level (tier 2). |
| `age-limit` | The item was unused for longer than `CLEANER_MAX_UNUSED_AGE_HOURS`. |
| `leftover` | A container from before this pod started. |

`freed_bytes_approx` is the change in free space around the removal, so it is approximate.

### Dry run

With `CLEANER_DRY_RUN` on, the cleaner changes nothing except its own state file:

- An eviction is logged as `would evict` and nothing is removed. Dry run cannot know when the target would be met, so each time it would run a pass it lists the whole eviction queue, from one listing of Docker's objects.
- `daemon-config` writes no effective `daemon.json`, so `dockerd` runs with the mounted file and Docker's default build cache garbage collection. The log shows the section a real run would add, and only that section, because the rest of `daemon.json` may hold credentials:

  ```
  level=INFO msg="dry run: would add the BuildKit GC backstop; no effective daemon.json written" builder_gc="{\"enabled\":true,\"policy\":[{\"all\":true,\"minFreeSpace\":\"858993459\",\"maxUsedSpace\":\"17179869184\"}]}"
  ```

  A real run logs the same `builder_gc` with the message `BuildKit GC backstop added`. When the mounted file has its own `builder.gc`, the line says the customer's GC rules stay in effect.
- The old cleaner's files in the stat directory are kept and logged as `would delete the old cleaner's file`.
- At shutdown the containers, temporary images and networks are logged as `would remove` and `would prune`.

## What changed for operators

- Volumes sit fuller. The old cleaner expired cache by age, which kept volumes well below their size. This one lets them fill to the minimum free level and hold there, so usage (used over total, as `docker_volume_kb_usage` reports it) hovers around 70 to 75% on ext4 and 75 to 80% on a filesystem that keeps no root reserve. See [Levels](#levels). Dashboards and alerts on dind volume usage should expect that.
- `local` storage fills node disks further, for the same reason, unless an age limit is set. See [`local` storage](#local-storage).
- The old cleaner's metrics are gone until stage 2: `docker_volume_last_cleaned_ts`, `docker_volume_last_pruned_ts` and `docker_volume_cleaner_agent_actions_*`. Disk and inode usage metrics are unchanged.
- The first run after an upgrade is less precise. There is no usage log yet, so ties are broken by image build date and volume creation date. This fades as builds run.
- There is more code to own. The correctness of the usage log is ours, where the old scripts relied on Docker's prune commands.

## `local` storage

With `storage.backend: local` the data root is a directory on the node's disk, shared with other dind volumes. The levels apply to the node's disk. The cleaner can free only its own cache, so it may run out of candidates before the target is met. It then idles as described in [The idle rule](#the-idle-rule).

Tier 2 applies on `local` too. When other volumes bring the node below the emergency level, every pod on the node enters tier 2 and removes its own build's idle cache, exited containers and unpushed images, although that cannot bring the node's free space back. A build can lose an exited container it still needed, or an image it built and was about to push, because of a neighbour. A per-volume size budget for `local` is a follow-up.

Set `CLEANER_MAX_UNUSED_AGE_HOURS` on `local`. Without it each volume keeps cache until the whole node is short of space.

## Development

The Go module is in `cleaner/dind-cleaner`. Run these from the repository root.

| Command | What it runs |
|---|---|
| `make test` | `go vet` and the unit tests with the race detector. |
| `make lint` | `golangci-lint` with the module's `.golangci.yml`, over the unit and the integration tests' code. It needs `golangci-lint` 2 built with the Go version in `go.mod` or newer. |
| `make facts` | Builds the image and runs the tests that confirm the Docker behaviour the design relies on. |
| `make integration` | Builds the image and runs every integration test, including the fact tests. |

Prerequisites for `make facts` and `make integration`:

- a Docker engine that allows privileged containers;
- `docker buildx` on the host CLI;
- pull access to the base images in the `Dockerfile`;
- Go.

The tests build two local images, `dind-cleaner-it:local` and a helper, `dind-it-mkfs:local`. They create resources named `dind-it-*` and remove them afterwards. A full `make integration` run takes about ten minutes.

Run a subset with `make integration ARGS='-run <regex>'`.

The integration tests must pass before a release and after any Docker version change.
