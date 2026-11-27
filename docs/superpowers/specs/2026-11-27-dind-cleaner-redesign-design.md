# dind cleaner redesign

Status: approved
Date: 2026-11-27

## Intent

Codefresh CI runs every pipeline step as a container inside a per-build dind pod. The pod's Docker data root sits on a persistent volume that is reused by later builds, so images, named volumes and build cache left behind make the next build faster.

Customers report two problems, and the current cleaner causes both:

1. **Builds fail with "no space left on device".** Nothing cleans at build start. The main cleanup runs at pod shutdown inside a 30-second grace period and is often killed midway. Mid-run cleanup starts only at 90% usage, polls every 5 seconds, and cannot touch build cache.
2. **Builds are slow because the cache is gone.** Cache expires by age (4 hours in the chart defaults) whether or not space is needed. Usage is read from a snapshot of Docker's last 256 events, so most of a build's activity is never seen. BuildKit's own garbage collector trims build cache at about 76% usage, before the cleaner acts, and neither knows about the other.

This design replaces the cleaner with a single space manager for the data root. It keeps as much reusable cache as fits and removes the least recently used cache when space is needed, at any point in the pod's life.

## Context

- One dind pod per build. `run.sh` starts `dockerd`, the monitor and the cleaner, and traps SIGTERM. The chart default grace period for the dind pod is 30 seconds.
- The engine talks to dind only through the Docker API on TCP 1300. Customers may run any container, and may build images with the classic builder, the daemon's embedded BuildKit, or their own buildx builders.
- Volumes are reused per account, preferring the same pipeline, so one volume can hold cache from several pipelines.
- **Storage.** Most customers use dedicated block devices (EBS, GCE, Azure; 16Gi by default). This is the main focus. With `storage.backend: local` the volume is a directory on the node's disk, shared with other dind volumes; the cleaner must keep working there, with less precision.
- The dind pod's default limits are 400m CPU and 800Mi memory, shared with everything the build runs.
- `dockerd` currently runs with `--feature containerd-snapshotter=false`. The cleaner must use only the Docker API, never the on-disk layout, so it survives a change of image store.
- Rootless variants live on separate branches with a different data root.

## Goals

1. No build fails for lack of space while evictable cache exists, whether the build starts on a nearly full volume or fills it mid-run.
2. Keep the cache most likely to be reused. Relevance is recency of use. Nothing is deleted for age alone while there is room (unless the customer opts in).
3. One policy across images, volumes and build cache, so the split between them follows what each pipeline actually uses.
4. Good defaults, plus a small, documented set of knobs.
5. Every eviction is explained in the pod log.
6. Shutdown fits inside the 30-second grace period.

## Non-goals

- Metrics and traces. They are stage 2. Stage 1 must leave a single place where they can be attached (see Reporting).
- Running the integration tests in CI. That is also stage 2. In stage 1 they are written and run locally.
- Engine changes. dind stays a plain Docker endpoint.
- A per-volume size budget for `local`.
- Trimming inside a customer's `docker-container` builder volume. To the cleaner it is one named volume, kept or dropped whole.
- The venona chart change and the rootless port. Both are follow-ups (see Follow-ups).
- Headroom that adapts to past builds.

## Anti-goals

- Removing anything the running build is using, or a named volume it created or mounted.
- Thrashing: repeated passes that free nothing, or evicting something only to pull it again.
- Slowing builds: blocking `dockerd` start, scanning the disk (`du`), or noticeable CPU and memory use.
- Holding pod shutdown past the grace period.
- Silent loss: cache removed with no log line saying why.

## Approaches

**A. One manager, one queue (chosen).** The cleaner owns every eviction. It records last use from Docker's live event stream, reads build-cache last use from Docker, and evicts oldest-first across all three kinds. BuildKit's garbage collector is reduced to a backstop. Chosen because the balance between images and build cache then needs no tuning, the mid-run rules live in one place, and every eviction can be explained.

**B. Two lanes with a fixed split.** BuildKit's collector keeps owning build cache under a budget; the cleaner handles images and volumes. Rejected: the split has to be tuned per pipeline, the two never compare ages, and BuildKit's collector runs only about a minute after daemon start and after each build, so the cleaner would have to prune build cache mid-run anyway.

**Dropped early.** Docker-native prunes on a timer (Docker keeps no last use for images or volumes, so hot base images would go first). Patching the current bash (its shape is the problem). Engine-driven cleanup (needs engine changes).

## Design

### Parts

1. **`dind-cleaner`**, a Go binary, rewritten in place in `cleaner/dind-cleaner` (same module path). Two subcommands:
   - `daemon-config` writes the effective `dockerd` config before `dockerd` starts.
   - `run` is the long-running manager.
2. **`run.sh`** changes to call them.
3. **Removed:** `cleaner/cleaner-agent.sh`, `docker-clean.sh`, `docker-clean-sigterm.sh`, `functions.sh`, `config`, `preserved-images`, the stale `cleaner/dind-cleaner/test` directory, and the event snapshot and event-file cleanup in `run.sh`.

### Life in the pod

1. Before `dockerd`: `dind-cleaner daemon-config` produces the effective config (see BuildKit backstop). `run.sh` starts `dockerd` with `--config-file` pointing at it. If generation fails, `run.sh` logs it and uses the original config. It never blocks startup.
2. Once `dockerd` answers: `run.sh` starts `dind-cleaner run` in the background and, if it exits while the pod is not terminating, restarts it after `CLEANER_RESTART_INTERVAL_SECONDS`. `run.sh` passes the pod start time (it already takes a timestamp at start) so a restarted cleaner keeps the same notion of "this build".
3. On SIGTERM: `run.sh` signals the cleaner, waits for its shutdown routine up to the shutdown timeout, then stops the monitor and `dockerd` as today.

### Usage log

The cleaner keeps a small state file on the volume, `${DIND_VOLUME_STAT_DIR}/cleaner/state.json`: a schema version, the start time of the pod that last wrote it, and a last-used time per image ID and per volume name.

- Written atomically (temp file, then rename), at most once per `CLEANER_STATE_WRITE_INTERVAL_SECONDS` when changed, and at shutdown. A failed write (for example, disk full) is tolerated and retried.
- An unreadable file or unknown version means starting empty, with a log line.

**Sources of "used now":**

| Docker event | Effect |
|---|---|
| container `create`, `start` | The container's image is used. The image ID comes from inspecting the container, not from resolving the name. |
| image `pull`, `tag`, `load`, `import`, `push`, `save` | That image is used. |
| volume `create`, `mount`, `unmount` | That volume is used. |
| image `delete`, volume `destroy` | The entry is dropped. |

The cleaner subscribes to the event stream as soon as it starts, filtered to containers, images and volumes. On error it waits `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` and reconnects from the last event time.

**Reconciling with reality** happens at startup and before each eviction pass:

- State entries for things that no longer exist are dropped.
- Things found at startup with no entry are dated just before the pod start. They count as cache from before this build, and their age starts now. This covers the first run after upgrade.
- Things that appear later in the same pod without an event get "now", since they must have arrived during this build.
- If the cleaner is restarted inside the same pod (the pod start time in the state file matches), things with no entry also get "now", because they may belong to the running build.

Equal last-used times are ordered by Docker's creation time, oldest first (image `Created`, volume `CreatedAt`). That is only a tie-break. For an image it is the build date, not the pull date, so it says little about use, and it must never feed the age limit: a base image built months ago and used yesterday would be deleted on the first run after upgrade.

**Build cache** needs no log. Docker reports last use, size, in-use and shared flags per record through the disk-usage API (requested for build cache only).

**"This build"** means anything last used at or after the pod start time.

### Watching space

Every `CLEANER_CHECK_INTERVAL_SECONDS` (one second by default) the cleaner reads free space and free inodes for the data-root filesystem with `statfs`, on the same basis as `df`. Nothing else runs unless a level is crossed.

Three levels, each for bytes and for inodes:

| Level | Default | Meaning |
|---|---|---|
| `minFree` | 20% | Below this, an eviction pass starts. |
| `targetFree` | 25% | A normal pass stops here. |
| `emergencyFree` | 10% | Below this, with nothing older left, this build's idle cache may go. |

Byte levels accept a percentage of the filesystem or an absolute size. Inode levels are percentages and are skipped when the filesystem reports no inode total. Invalid combinations (not `emergency < min < target`) fall back to defaults with a log line.

On `local` the same levels apply to the node's disk. The cleaner can only free its own cache, so it may run out of candidates without reaching the target; it then idles as described below.

### Eviction

A pass starts when free space or free inodes fall below `minFree`, and ends when both are at or above the pass target, or no candidates remain.

**Tier 1, normal.** Candidates are cache from before this build that nothing is using:

- images with no container (in any state), not pinned;
- volumes with no container, not pinned;
- build-cache records not in use and not shared with an image.

They form one queue, oldest last use first, regardless of kind. Unreferenced anonymous volumes from earlier builds go to the front.

**Tier 2, emergency.** Unlocked only when free space is below `emergencyFree` and tier 1 has no candidates left. Its target is `emergencyFree` plus the normal margin (`targetFree − minFree`; 15% with defaults). In order, least harmful first:

1. This build's idle cache that can be recreated, oldest first: images with no container that carry a registry digest (pulled, or already pushed); build cache not in use, now including records shared with images and internal records; unreferenced anonymous volumes.
2. Exited containers, oldest first, with their anonymous volumes. Containers in `created` state are never touched; the engine may start them later.
3. This build's images with no container and no registry digest. They were built or loaded locally and not pushed, so a later step may need them and they cannot be pulled again.

An exited container holds its image. After each container removal the pass re-reads the candidates and returns to step 1, so the image it held is freed too if space is still short. Putting containers second therefore never reduces how much can be freed; it only decides what goes first when a little is enough.

The order follows harm. Losing a pulled image costs a re-pull. Losing an exited container can break something that still needs it (`docker cp`, `docker commit`, `docker start`, reading its logs or exit status). Losing an unpushed image breaks any later step that runs or pushes it.

**Never evicted:** anything in use; a named volume this build created or mounted; pinned items.

**When nothing is left** and space is still below the level, the cleaner logs once that nothing more can be evicted, with counts of what is in use, and then idles. It re-evaluates when an event could have created candidates (a container died or was removed), when free space drops below `emergencyFree` and so may unlock tier 2, or every `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS` (30 seconds by default). It never loops on an empty queue.

**Mechanics:**

- One removal at a time. Free space is re-read after each, and the pass stops as soon as the target is met.
- Images are removed by ID, letting Docker prune untagged parents, so classic-builder layer chains go with their leaf. Images with several tags need a forced removal; that is safe because candidates have no containers.
- Build cache enters the queue by record age. When the oldest item is build cache, the cleaner prunes build cache older than the next image or volume in the queue (or older than the pod start in tier 1, if none), using the prune API's `until` filter. Tier 1 prunes without `all`, so shared and internal records stay; tier 2 uses `all`.
- A failed removal (conflict, in use, has children) skips that item for the pass. Every Docker call has a timeout, `CLEANER_DOCKER_TIMEOUT_SECONDS`. No single failure ends the pass.
- Space freed per item is the change in free space around the call. It is approximate and logged as such.
- In dry-run mode the cleaner logs what it would remove and removes nothing.

### Pins

`CLEANER_KEEP_IMAGES` and `CLEANER_KEEP_VOLUMES` take comma-separated glob patterns, matched against any of an image's tags or digests, or a volume's name. Pinned items are never evicted.

`*` matches any run of characters, including `/`. Matching is case-sensitive and uses the reference exactly as Docker lists it, for example `alpine:3.20`, not `docker.io/library/alpine:3.20`.

There are no built-in pins. The engine's own images are used in every build and stay recent without help, which makes `preserved-images` unnecessary.

### Optional age limit

`CLEANER_MAX_UNUSED_AGE_HOURS` is off by default. When set, a sweep at startup and then every `CLEANER_AGE_SWEEP_INTERVAL_SECONDS` (hourly by default) removes tier-1 candidates unused for longer than this, whatever the free space. It exists mainly for `local`, where "keep until space is needed" would otherwise let each volume grow until the whole node is short.

### BuildKit backstop

`dockerd` accepts builder GC settings only in its config file, and only as absolute sizes. The chart mounts `daemon.json` read-only. So `dind-cleaner daemon-config` reads the mounted file and writes an effective copy elsewhere:

- If the input already has a `builder.gc` section, it is copied unchanged and a log line says the customer's GC rules are in effect.
- Otherwise it adds GC with a single rule: `all`, `minFreeSpace` set to half of `emergencyFree` (5% with defaults) plus the filesystem's root reserve, and `maxUsedSpace` set to the filesystem size, both computed in bytes.

The root reserve is added because BuildKit counts it as free space (ext4 keeps 5% for root by default), while the cleaner measures free space as `df` does. The reserve is read at startup as the difference between the filesystem's free and available blocks; it is zero on filesystems that keep none.

With that rule BuildKit removes only as much build cache as needed, and only if free space, on the cleaner's basis, falls below half the emergency level, which should happen only if the cleaner is dead or cannot keep up.

`maxUsedSpace` is there only to keep the rule inert above that level. BuildKit's source shows that with `minFreeSpace` alone, every GC run still removes one record, and removes every unused record when no unshared ones exist. This comes from reading the source, so an integration test must confirm it.

### Startup routine

1. Load state and reconcile.
2. Remove leftovers from an unclean previous shutdown: containers created before the pod start, with their anonymous volumes.
3. Delete the old cleaner's files in the stat directory: `events/`, `last_cleaned_ts`, `last_cleaned_pod`, `last_pruned_ts`, `last_pruned_pod`, `cleaner_agent_actions_*`. The files `run.sh` owns (`created`, `last_used`, `pods`) are left alone.
4. Run the age sweep, if configured.
5. Log the start summary: free space, number of images, volumes and build-cache records, build-cache size, and the age of the state file.
6. Enter the loop. If the volume is already below `minFree`, the first pass runs at once through the same code. It does not delay `dockerd` or the engine; oldest cache goes first, and anything the new build touches becomes protected as it is touched.

### Shutdown routine

On SIGTERM the cleaner:

1. stops evicting after the current removal;
2. writes the state file;
3. removes all containers, forced, with their anonymous volumes;
4. removes images labelled `io.codefresh.operationName=Exporting volume data`, as the old cleaner did, since they are temporary by definition;
5. prunes unused networks;
6. logs the end summary: evictions and approximate space freed per tier, free space now.

It works to a deadline (`CLEANER_SHUTDOWN_TIMEOUT_SECONDS`, 20 seconds by default) and exits when it expires, whatever is left. It does not run an eviction pass: the loop has kept headroom all along, and an interrupted pass is finished by the next pod's startup.

### Configuration

All variables are optional and set through the chart's `runtime.dind.env`.

| Variable | Default | Meaning |
|---|---|---|
| `CLEANER_ENABLED` | `true` | `false` runs nothing from the cleaner and leaves BuildKit GC at Docker's defaults. |
| `CLEANER_DRY_RUN` | `false` | Log intended removals only. |
| `CLEANER_SPACE_MIN_FREE` | `20%` | Percentage or size, for example `5GB`. |
| `CLEANER_SPACE_TARGET_FREE` | `25%` | |
| `CLEANER_SPACE_EMERGENCY_FREE` | `10%` | |
| `CLEANER_INODES_MIN_FREE` | `20%` | Percentage only. |
| `CLEANER_INODES_TARGET_FREE` | `25%` | |
| `CLEANER_INODES_EMERGENCY_FREE` | `10%` | |
| `CLEANER_KEEP_IMAGES` | empty | Glob patterns, comma-separated. |
| `CLEANER_KEEP_VOLUMES` | empty | Glob patterns, comma-separated. |
| `CLEANER_MAX_UNUSED_AGE_HOURS` | off | Whole hours, for example `72`. Off when unset or `0`. |

**Timing.** No interval or timeout is hard-coded.

| Variable | Default | Meaning |
|---|---|---|
| `CLEANER_CHECK_INTERVAL_SECONDS` | `1` | How often free space and free inodes are read. |
| `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS` | `30` | How often candidates are re-read while nothing is left to evict. |
| `CLEANER_AGE_SWEEP_INTERVAL_SECONDS` | `3600` | How often the age sweep runs. Used only when `CLEANER_MAX_UNUSED_AGE_HOURS` is set. |
| `CLEANER_STATE_WRITE_INTERVAL_SECONDS` | `10` | The shortest gap between two writes of the state file. |
| `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` | `1` | The wait before reconnecting a broken event stream. |
| `CLEANER_RESTART_INTERVAL_SECONDS` | `10` | The wait before `run.sh` restarts a cleaner that exited. |
| `CLEANER_DOCKER_TIMEOUT_SECONDS` | `60` | The limit for a single Docker API call. |
| `CLEANER_SHUTDOWN_TIMEOUT_SECONDS` | `20` | The budget for the shutdown routine. |

Interval and timeout variables carry their unit in the name. All of them are whole seconds and must be at least `1`; any other value falls back to the default with a log line.

**Old variables:**

| Variable | Handling |
|---|---|
| `DISK_USAGE_THRESHOLD` | Used when `CLEANER_SPACE_MIN_FREE` is unset: `minFree = 1 − value`, `targetFree = minFree + 5 points`, `emergencyFree = minFree / 2`. The chart default `0.8` gives the new defaults. |
| `INODES_USAGE_THRESHOLD` | The same, for inodes. |
| `CLEANER_DRY_RUN` | Same name, kept. Any non-empty value other than `false` or `0` enables it. |
| `DISABLE_CLEANER_AGENT` set with `CLEAN_DOCKER` unset | Today this turns all cleaning off. It still does, unless `CLEANER_ENABLED=true`. |
| `CLEAN_DOCKER`, `DISABLE_CLEANER_AGENT` otherwise | Ignored. |
| `CLEAN_PERIOD_SECONDS`, `CLEAN_PERIOD_BUILDS`, `IMAGE_RETAIN_PERIOD`, `VOLUMES_RETAIN_PERIOD` | Ignored. They are deliberately not mapped to the age limit: the chart's 4-hour default would bring back the slow-build complaint. |

One log line at startup lists every old variable that is set and what was done with it.

### Reporting

Everything the cleaner reports goes through one internal interface: start summary, each eviction, "nothing left", end summary. Stage 1 implements it as log lines on stdout. Stage 2 adds metrics and traces behind the same interface.

Each eviction line carries: kind, ID or name (with tags for images), last-used time, tier, reason (below min free, emergency, age limit, leftover), approximate space freed, free space before and after.

### Existing metrics

`monitor/metrics.sh` exports `docker_volume_last_cleaned_ts`, `docker_volume_last_pruned_ts` and `docker_volume_cleaner_agent_actions_*` from files the old cleaner wrote. Those files go away, the corresponding blocks are removed from `metrics.sh`, and these metrics disappear until stage 2. Disk and inode usage metrics are unaffected.

### Testing

- **Unit tests** carry most of the weight. The eviction decision is a pure function of state, inventory, free space and configuration, tested with tables: ordering across kinds, both tiers and their targets, pins, in-use and this-build protection, the idle rule when nothing is left, age sweep, event mapping, reconciliation, state round trip and corruption, old-variable mapping, level validation, timing-variable parsing, and the `daemon-config` merge.
- **Integration tests** run the built dind image, privileged, with a small size-limited data root, and check:
  1. filling the volume with images and pulling more evicts the least recently used and keeps the recently used;
  2. starting on a full volume restores space without delaying `dockerd`;
  3. a container filling a mounted volume mid-run triggers tier 2, which removes idle images of this build and never the mounted volume;
  4. build cache from the classic builder and from BuildKit takes part in the queue;
  5. a second pod on the same data root sees the first pod's usage log;
  6. SIGTERM completes inside the shutdown timeout;
  7. dry-run removes nothing;
  8. with free space above the backstop level, BuildKit's own GC removes no build cache;
  9. in tier 2, an image built in this build and not pushed outlives pulled images and exited containers, and an image held by an exited container is freed once that container is removed.
- The repository has no test workflow today. Stage 1 adds one that runs the unit tests on every pull request.
- In stage 1 the integration tests are run locally with one command. They must pass before the stage-1 release, because they are what confirms the Docker behaviour this design took from reading source.
- Stage 2 adds a CI job that runs the integration tests automatically.

## Facts this design relies on

Checked in the `master` sources of moby, buildkit and docker/cli, not in the exact Docker 29.x release the image pins. The integration tests are what confirms them for the shipped version.

- The daemon keeps only the last 256 events in memory, so usage must come from the live stream.
- Container events carry the image name; volumes emit `mount` and `unmount` events.
- An image's `Created` is its build date, taken from the image config. The classic image store records no pull date; `Metadata.LastTagTime` is set only by tagging.
- On the classic image store an image gains a registry digest (`RepoDigests`) when it is pulled or pushed, and has none when only built or loaded. This may not hold on the containerd image store, where tier 2 would need another way to tell unpushed images apart.
- Builder GC is on by default, with defaults of 10% reserved, 80% maximum and 20% minimum free; its config takes absolute sizes only.
- BuildKit's collector runs after a build, at most once a minute (observed 28 seconds after a build on Docker 29.9.3), not on disk pressure.
- BuildKit compares `minFreeSpace` with free space that includes the root reserve (`statfs` free blocks), not with the available space `df` shows.
- The build-cache prune API accepts an `until` filter that keeps records used after the cutoff, and skips shared and internal records unless `all` is set. Records with no last-used time are pruned whatever the cutoff; BuildKit stamps last use when a record is released, so these should be rare.
- Disk usage for build cache returns, per record: ID, size, creation time, last-used time, in-use and shared flags.
- `docker system prune --volumes` and volume prune remove only anonymous volumes unless `all` is passed, so named volumes must be removed explicitly.

## Follow-ups

- **venona chart:** replace the obsolete variables in `runtime.dind.env` with the new ones and document them.
- **Stage 2:** metrics and traces behind the reporting interface, including replacements for the removed metrics; and a CI job that runs the integration tests automatically.
- **Rootless branch:** port once this lands. The design assumes nothing that needs root; the data root comes from `DOCKERD_DATA_ROOT`.
- **Possible later:** a size budget for `local`; headroom learned from past builds.

## Left to the builder

- Package layout inside the Go module, and the logging library and line format.
- Exact Docker API calls, and whether to bound each build-cache prune with the API's space parameters so one call does not remove more than needed.
- How the integration tests limit the data root's size, and how the unit-test workflow is wired.
- The `README` rewrite covering behaviour and knobs.

## Calls made in this document that were not decided in conversation

- Default levels 20% / 25% / 10%, and the 20-second shutdown timeout.
- The defaults of the timing variables. The Docker call timeout is configurable too, although only intervals were asked for.
- Whole seconds as the unit for the interval and timeout variables.
- Tier 2 removes this build's recreatable cache first, then exited containers, then its unpushed local images, returning to the first step whenever a removed container frees an image. The old agent removed exited containers first, at 90%.
- Pins and the optional age limit as stage-1 knobs.
- The handling of old variables, including ignoring the retain and period settings.
- BuildKit GC kept as a backstop at half the emergency level, with a customer's own `builder.gc` taking precedence.
- The old cleaner metrics disappear until stage 2.
- The old cleaner's `events/` directory is deleted and not used to seed the usage log.
- Things with no usage record are dated when the cleaner first sees them; Docker's creation time is only a tie-break.
- Settled after the builder review: how a restarted cleaner dates unknown items, waking from idle when the emergency level is crossed, the glob rules for pins, and keeping the shutdown removal of "Exporting volume data" images.

## Changes after approval

- 2026-11-28: the backstop's `minFreeSpace` adds the filesystem's root reserve. The fact tests on Docker 29.9.3 showed BuildKit counts the reserve as free, so the rule as first written would act only at about 0% free as `df` shows it. Decided by the user. The other facts tested (event stream, registry digests, prune `until`, bounded prune) held.
