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

1. **`dind-cleaner`**, a Go binary in the top-level `dind-cleaner` directory, named like its module. It was rewritten in place in `cleaner/dind-cleaner` and moved once the bash scripts beside it were gone. Two subcommands:
   - `daemon-config` writes the effective `dockerd` config before `dockerd` starts.
   - `run` is the long-running manager.
2. **`run.sh`** changes to call them.
3. **Removed:** `cleaner/cleaner-agent.sh`, `docker-clean.sh`, `docker-clean-sigterm.sh`, `functions.sh`, `config`, `preserved-images`, the stale `cleaner/dind-cleaner/test` directory, and the event snapshot and event-file cleanup in `run.sh`.

### Life in the pod

1. Before `dockerd`: `dind-cleaner daemon-config` produces the effective config (see BuildKit backstop). `run.sh` checks it with `dockerd --validate` and starts `dockerd` with `--config-file` pointing at it. If generation fails, or `dockerd` rejects the result, `run.sh` logs it and uses the original config. It never blocks startup.
2. Once `dockerd` answers: `run.sh` starts `dind-cleaner run` in the background and, if it exits while the pod is not terminating, restarts it after `CLEANER_RESTART_INTERVAL_SECONDS`. `run.sh` passes the pod start time (it already takes a timestamp at start) so a restarted cleaner keeps the same notion of "this build". The pod start is required: `dind-cleaner run` without a valid `--pod-start` is a usage error (exit code 2) and starts nothing, so a manual run cannot take "now" as the pod start and remove every container as a leftover. A disabled cleaner still exits 0 whatever the flag.
3. On SIGTERM: `run.sh` signals the cleaner, waits for its shutdown routine up to the shutdown timeout, then stops the monitor and `dockerd` as today.

### Usage log

The cleaner keeps a small state file on the volume, `${DIND_VOLUME_STAT_DIR}/cleaner/state.json`: a schema version, the start time of the pod that last wrote it, and a last-used time per image ID and per volume name.

- Written atomically (temp file, then rename), at most once per `CLEANER_STATE_WRITE_INTERVAL_SECONDS` when changed, and at shutdown. The temp file has a fixed name, `state.json.tmp`, so the next write replaces one that a killed cleaner left behind. A failed write (for example, disk full) is tolerated and retried.
- An unreadable file or unknown version means starting empty, with a log line.

**Sources of "used now":**

| Docker event | Effect |
|---|---|
| container `create`, `start` | The container's image is used. The image ID comes from inspecting the container, not from resolving the name. If the inspection fails (the container is already gone, a timeout), the image name in the event is resolved instead: a wrong touch only protects an image a little longer, while a missed one lets a hot image be evicted. |
| image `pull`, `tag`, `load`, `import`, `push`, `save` | That image is used. |
| volume `create`, `mount`, `unmount` | That volume is used. |
| image `delete`, volume `destroy` | The entry is dropped. |

**Catch-up before any removal.** Every use since the pod start is replayed before the first removal. As soon as it starts, the cleaner asks Docker for the events from the pod start to the time of the request, in one bounded request that Docker ends by itself and that the Docker call timeout bounds. The request is not filtered by type, so the cleaner can tell whether Docker's buffer was full. A failed or timed-out replay is logged and retried every `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` until it succeeds. The startup routine, and so the startup age sweep and every pass, waits for it.

After the replay the cleaner follows the live events from the end of the replay, on two streams: one filtered to volumes, one to containers and images. A container event waits for an inspect of the container; a volume event needs no Docker call, so on its own stream a volume's use is recorded at once, and a pass cannot take a named volume the running build has just mounted for cache from before the build. An image's use can still lag behind a slow inspect; the cost of that is a re-pull. The streams keep running while the startup routine runs. On error a stream waits `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS` and reconnects from its last event time. A reconnect later in the pod's life holds nothing up.

**The 256-event window.** Docker keeps only its last 256 events, of every type, so a restarted cleaner can replay at most those. Uses newer than the last state write that have already left the buffer are lost, and the items concerned may be treated as cache from before this build. The cleaner detects it: when a replay returns 256 events or more and its oldest event is newer than what the log already covers (the last write of a state file this pod wrote, otherwise the pod start), it logs one warning carrying both times. The state file is written every `CLEANER_STATE_WRITE_INTERVAL_SECONDS`, so the window is small.

**Known limit: BuildKit `FROM` base images.** An image that is used only as the `FROM` base of a BuildKit build causes no image event and no container event during the build (the fact tests show it on Docker 29.9.3). Its last use stays where it was, so it ages as unused and can be evicted while in regular use. Evicting it does not break the build: after the image is removed by ID with force, as the cleaner does, the same build still succeeds, and the image is not listed again afterwards. In the test the base was still served by its registry; the cost is fetching it again. A mitigation is a follow-up.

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

Byte levels accept a percentage of the filesystem or an absolute size with a unit suffix, such as `5GB`. A bare number such as `20` is invalid: read as bytes, three levels with their percent signs forgotten would turn the cleaner off without a word. Inode levels are percentages and are skipped when the filesystem reports no inode total. The three levels of a resource are set together or not at all. An incomplete set and an invalid combination (not `emergency < min < target`) both fall back to defaults with a log line.

Free space is the available space `df` shows, not the free blocks. It is what a step that does not run as root can use, and what the kubelet uses for eviction. It leaves out the root reserve (5% of the size on ext4 by default), which `dockerd` and containers that run as root can still write into, and a percentage level is a percentage of the filesystem size. So on ext4 the defaults start a pass at 75% used over total and stop it at 70%; on a filesystem with no reserve, at 80% and 75%.

On `local` the same levels apply to the node's disk. The cleaner can only free its own cache, so it may run out of candidates without reaching the target; it then idles as described below.

On `local`, when other volumes bring the node below `emergencyFree`, every pod on the node enters tier 2 and removes its own build's idle cache, exited containers and unpushed images, although that cannot bring the node's free space back. A build can lose an image it was about to push because of a neighbour. Stage 1 keeps this; the size budget for `local` stays a follow-up.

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

**When nothing is left** and space is still below the level, the cleaner logs once that nothing more can be evicted, with counts of what is in use, and then idles. It re-evaluates when an event could have created candidates (a container died or was removed), when free space drops below `emergencyFree` and so may unlock tier 2, or every `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS` (30 seconds by default). A re-evaluation caused by a container event comes no sooner than `CLEANER_WAKE_RECHECK_INTERVAL_SECONDS` (5 seconds by default) after the last pass, because a build can end containers every second. Both intervals count from the end of the last pass. It never loops on an empty queue.

**Mechanics:**

- One removal at a time. Free space is re-read after each, and the pass stops as soon as the target is met.
- Images are removed by ID, letting Docker prune untagged parents, so classic-builder layer chains go with their leaf. Images with several tags need a forced removal; that is safe because candidates have no containers. The one window is a container created from the image between the listing and the removal: the forced removal takes its image. This is kept as designed.
- Build cache enters the queue by record age. When the oldest item is build cache, the cleaner prunes build cache older than the next image or volume in the queue (or older than the pod start in tier 1, if none), using the prune API's `until` filter. Tier 1 prunes without `all`, so shared and internal records stay; tier 2 uses `all`. A prune is bounded to the bytes missing to the target. When only inodes are missing it is bounded to the bytes between the minimum and the target level, because BuildKit cannot bound a prune by inodes; the pass then prunes the same batch again until the inode level is met.
- An image, volume or container is tried at most once per pass, so an object that Docker reports removed but keeps listing cannot make a pass spin. A build-cache batch is skipped for the pass only when its prune fails or deletes nothing: a bounded prune can leave free space just short of the target, and pruning the same batch again must come before newer items. A failed removal (conflict, in use, has children) skips that item for the pass. Every Docker call has a timeout, `CLEANER_DOCKER_TIMEOUT_SECONDS`. No single failure ends the pass.
- Space freed per item is the change in free space around the call. It is approximate and logged as such.
- In dry-run mode the cleaner logs what it would remove and removes nothing. It changes nothing else either, apart from its own state file: `daemon-config` writes no effective config, so `dockerd` keeps Docker's default builder GC, and logs the `builder.gc` section it would add (only that section, because the rest of `daemon.json` may hold credentials); the old cleaner's files in the stat directory are logged, not deleted. A dry-run pass or sweep lists its whole queue from one snapshot, since nothing it does changes what Docker holds.

### Pins

`CLEANER_KEEP_IMAGES` and `CLEANER_KEEP_VOLUMES` take comma-separated glob patterns, matched against any of an image's tags or digests, or a volume's name. Pinned items are never evicted.

`*` matches any run of characters, including `/`. Matching is case-sensitive and uses the reference exactly as Docker lists it, for example `alpine:3.20`, not `docker.io/library/alpine:3.20`. An image pattern with no tag, no digest and no `*` therefore matches nothing; the cleaner logs a note for it at startup.

A container is removed with its anonymous volumes unless a volume it mounts is pinned; then it is removed without its volumes, and its unpinned anonymous volumes become candidates later.

There are no built-in pins. The engine's own images are used in every build and stay recent without help, which makes `preserved-images` unnecessary.

### Optional age limit

`CLEANER_MAX_UNUSED_AGE_HOURS` is off by default. When set, a sweep at startup and then every `CLEANER_AGE_SWEEP_INTERVAL_SECONDS` (hourly by default) removes tier-1 candidates unused for longer than this, whatever the free space. Its build-cache prune is bounded by the earlier of the age cutoff and the pod start, so it never reaches this build's cache. It exists mainly for `local`, where "keep until space is needed" would otherwise let each volume grow until the whole node is short.

### BuildKit backstop

`dockerd` accepts builder GC settings only in its config file, and only as absolute sizes. The chart mounts `daemon.json` read-only. So `dind-cleaner daemon-config` reads the mounted file and writes an effective copy elsewhere:

- If the input already has a `builder.gc` section, it is copied unchanged and a log line says the customer's GC rules are in effect.
- Otherwise it adds GC with a single rule: `all`, `minFreeSpace` set to half of `emergencyFree` (5% with defaults) plus the filesystem's root reserve, and `maxUsedSpace` set to the filesystem size, both computed in bytes.

The root reserve is added because BuildKit counts it as free space (ext4 keeps 5% for root by default), while the cleaner measures free space as `df` does. The reserve is read at startup as the difference between the filesystem's free and available blocks; it is zero on filesystems that keep none. A filesystem filled into its reserve reports no available blocks, and the difference is then only what is left of the reserve; there the reserve is assumed to be at least 5% of the size, ext4's default, with a warning in the log.

With that rule BuildKit removes only as much build cache as needed, and only if free space, on the cleaner's basis, falls below half the emergency level, which should happen only if the cleaner is dead or cannot keep up.

The single rule replaces all of Docker's default rules, among them the one that removes cache mounts, local sources and git checkouts unused for 48 hours. That follows from "nothing expires while there is room": those records now stay until space is needed.

`maxUsedSpace` is there only to keep the rule inert above that level. BuildKit's source shows that with `minFreeSpace` alone, every GC run still removes one record, and removes every unused record when no unshared ones exist. This comes from reading the source, so an integration test must confirm it.

### Startup routine

1. Load state.
2. Wait for the replay of the events since the pod start (see Usage log). If the pod is terminated while waiting, only the shutdown routine runs.
3. Reconcile.
4. Remove leftovers from an unclean previous shutdown: containers created before the pod start, with their anonymous volumes.
5. Delete the old cleaner's files in the stat directory: `events/`, `last_cleaned_ts`, `last_cleaned_pod`, `last_pruned_ts`, `last_pruned_pod`, `cleaner_agent_actions_*`. The files `run.sh` owns (`created`, `last_used`, `pods`) are left alone.
6. Run the age sweep, if configured.
7. Log the start summary: free space, the resolved levels, number of images, volumes and build-cache records, build-cache size, and the age of the state file.
8. Enter the loop. If the volume is already below `minFree`, the first pass runs at once through the same code. It does not delay `dockerd` or the engine; oldest cache goes first, and anything the new build touches becomes protected as it is touched.

### Shutdown routine

On SIGTERM the cleaner:

1. stops evicting at once: a removal in flight is abandoned, though Docker may still complete it;
2. writes the state file;
3. removes all containers, forced, with their anonymous volumes;
4. removes images labelled `io.codefresh.operationName=Exporting volume data`, as the old cleaner did, since they are temporary by definition;
5. prunes unused networks;
6. logs the end summary: evictions and approximate space freed per tier, the number of containers and "Exporting volume data" images it removed, free space now.

It lists only containers before removing them, not the full inventory, so nothing slow stands between SIGTERM and the first removal.

It works to a deadline (`CLEANER_SHUTDOWN_TIMEOUT_SECONDS`, 20 seconds by default) and exits when it expires, whatever is left. It does not run an eviction pass: the loop has kept headroom all along, and an interrupted pass is finished by the next pod's startup.

### Configuration

All variables are optional and set through the chart's `runtime.dind.env`.

| Variable | Default | Meaning |
|---|---|---|
| `CLEANER_DISABLED` | `false` | `true` runs nothing from the cleaner and leaves BuildKit GC at Docker's defaults. |
| `CLEANER_DRY_RUN` | `false` | Log intended removals only. Nothing else changes: no effective `daemon.json`, no old files deleted. |
| `CLEANER_SPACE_MIN_FREE` | `20%` | Percentage or size with a unit, for example `5GB`. A bare number is invalid. |
| `CLEANER_SPACE_TARGET_FREE` | `25%` | |
| `CLEANER_SPACE_EMERGENCY_FREE` | `10%` | |
| `CLEANER_INODES_MIN_FREE` | `20%` | Percentage only. |
| `CLEANER_INODES_TARGET_FREE` | `25%` | |
| `CLEANER_INODES_EMERGENCY_FREE` | `10%` | |
| `CLEANER_KEEP_IMAGES` | empty | Glob patterns, comma-separated. |
| `CLEANER_KEEP_VOLUMES` | empty | Glob patterns, comma-separated. |
| `CLEANER_MAX_UNUSED_AGE_HOURS` | off | Whole hours, for example `72`. Off when unset or `0`. |

**Timing.** No interval or timeout is hard-coded, with two exceptions in `run.sh` that are an open decision: the `+ 2` second margin on the wait for the cleaner's shutdown and the 0.1-second poll in that wait. The user will decide later whether they become variables.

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
| `CLEANER_SHUTDOWN_TIMEOUT_SECONDS` | `20` | The budget for the shutdown routine. |

Interval and timeout variables carry their unit in the name. All of them are whole seconds and must be at least `1`; any other value falls back to the default with a log line.

**The old cleaner's variables** are not read: `DISK_USAGE_THRESHOLD`, `INODES_USAGE_THRESHOLD`, `CLEAN_DOCKER`, `DISABLE_CLEANER_AGENT`, `CLEAN_PERIOD_SECONDS`, `CLEAN_PERIOD_BUILDS`, `IMAGE_RETAIN_PERIOD` and `VOLUMES_RETAIN_PERIOD`. The cleaner neither maps them to the new variables nor mentions them in its log. The image is released only together with the chart, which sets the new variables in its default values and documents the change for customers who had set the old ones. `CLEANER_DRY_RUN` keeps its name.

**Switches.** `CLEANER_DISABLED` and `CLEANER_DRY_RUN` are the two boolean variables. A boolean is never on by default, so the cleaner's switch is named for turning it off. Each accepts `true`, `1`, `false` and `0`, ignoring case and surrounding spaces. Any other value is logged and leaves the switch off.

### Reporting

Everything the cleaner reports goes through one internal interface: start summary, each eviction, "nothing left", end summary. Stage 1 implements it as log lines on stdout. Stage 2 adds metrics and traces behind the same interface.

Each eviction line carries: kind, ID or name (with tags for images), last-used time, tier, reason (below min free, emergency, age limit, leftover), approximate space freed, free space before and after.

### Existing metrics

`monitor/metrics.sh` exports `docker_volume_last_cleaned_ts`, `docker_volume_last_pruned_ts` and `docker_volume_cleaner_agent_actions_*` from files the old cleaner wrote. Those files go away, the corresponding blocks are removed from `metrics.sh`, and these metrics disappear until stage 2. Disk and inode usage metrics are unaffected.

### Testing

- **Unit tests** carry most of the weight. The eviction decision is a pure function of state, inventory, free space and configuration, tested with tables: ordering across kinds, both tiers and their targets, pins, in-use and this-build protection, the idle rule when nothing is left, age sweep, event mapping, reconciliation, state round trip and corruption, level validation, timing-variable parsing, and the `daemon-config` merge.
- **Integration tests** run the built dind image, privileged, with a small size-limited data root, and check:
  1. filling the volume with images and pulling more evicts the least recently used and keeps the recently used;
  2. starting on a full volume restores space without delaying `dockerd`;
  3. a container filling a mounted volume mid-run triggers tier 2, which removes idle images of this build and never the mounted volume;
  4. build cache from the classic builder and from BuildKit takes part in the queue;
  5. a second pod on the same data root sees the first pod's usage log;
  6. SIGTERM completes inside the shutdown timeout;
  7. dry-run removes nothing;
  8. with free space above the backstop level, BuildKit's own GC removes no build cache;
  9. in tier 2, an image built in this build and not pushed outlives pulled images and exited containers, and an image held by an exited container is freed once that container is removed;
  10. the startup age sweep sees the uses made in the pod before the cleaner started: a named volume old in the state file but mounted in this pod survives it.
- The repository has no test workflow today. Stage 1 adds one that runs the unit tests on every pull request.
- In stage 1 the integration tests are run locally with one command. They must pass before the stage-1 release, because they are what confirms the Docker behaviour this design took from reading source.
- Stage 2 adds a CI job that runs the integration tests automatically.

## Facts this design relies on

Checked in the `master` sources of moby, buildkit and docker/cli, not in the exact Docker 29.x release the image pins. The integration tests are what confirms them for the shipped version.

- The daemon keeps only the last 256 events in memory, so usage must come from the live stream.
- An events request with both `since` and `until` returns the stored events in that range, of every type, and then ends by itself.
- A BuildKit build emits no image or container event for an image it uses only as its `FROM` base (added after the whole-branch review and confirmed by a fact test).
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

- **venona chart:** replace the obsolete variables in `runtime.dind.env` with the new ones, all three levels of each resource among them, and document the change for customers who set the old ones. The image is not released without this: the cleaner does not read the old variables.
- **Stage 2:** metrics and traces behind the reporting interface, including replacements for the removed metrics and the time spent below the emergency level; a CI job that runs the integration tests automatically; and a `golangci-lint` step in the unit-test workflow (the configuration and `make lint` exist and pass locally; only the workflow step is missing). That time below the emergency level is the number to watch for a build that fills the volume itself: tier 1 never touches what the build used, so such a build falls to the emergency level before anything of its own goes, and then runs between that level and the tier-2 target (10 to 15% free with the defaults) for the rest of its life.
- **Rootless branch:** port once this lands. The design assumes nothing that needs root; the data root comes from `DOCKERD_DATA_ROOT`.
- **Possible later:** a size budget for `local`; headroom learned from past builds.
- **`local` storage and the node agent:** to be decided. On `local` the node agent of `dind-volume-utils` (`lv-cleaner.sh`) hands the least recently used idle volume to the provisioner for deletion when the node's disk reaches `KB_USAGE_THRESHOLD` (80% used by default). The cleaner starts at the same line, or five points earlier on ext4, and checks every second where the agent checks every 60. So on a busy node the running builds' cache is trimmed to hold the node at the line while colder idle volumes stay whole. The cheap lever is an agent threshold a few points below the cleaner's minimum; the size budget would settle it properly.
- **BuildKit `FROM` base images:** a way to see their use, which emits no Docker event (see the known limit under Usage log).
- **Build-cache prune bound:** let BuildKit bound the cleaner's prunes itself. A prune with `minFreeSpace` set to the pass target plus the root reserve and `maxUsedSpace` set to the filesystem size is the backstop rule at a higher level, with the `until` filter added, and BuildKit computes it on a fresher reading than the cleaner's. It would replace the bound the cleaner computes from its snapshot. It does not help when only inodes are short, and it needs its own fact test first.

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
- 2026-11-28: every use since the pod start is replayed before the first removal. The startup routine waits for that catch-up, which retries until it succeeds; the live stream follows from the end of the replay. The whole-branch review found the tracker started after the startup routine, so the startup age sweep could remove a named volume the running build had mounted. Decided by the user.
- 2026-11-28: a restarted cleaner can replay at most Docker's last 256 events; uses newer than the last state write that have already left the buffer are lost, and the cleaner warns when it detects that. Decided by the user.
- 2026-11-28: on `local`, when other volumes bring the node below the emergency level, every pod on it enters tier 2 and removes its own build's idle cache, exited containers and unpushed images. Stage 1 keeps this; the size budget for `local` stays a follow-up. Decided by the user.
- 2026-11-28: an image used only as a BuildKit `FROM` base emits no image or container event, so it ages as unused; after its forced removal the same build still succeeds. Recorded as a known limit, confirmed by a fact test; a mitigation is a follow-up. Decided by the user.
- 2026-11-28: an absolute size level needs a unit suffix; a bare number is invalid and takes the invalid-value path. The whole-branch review found that `20`, `25` and `10` without percent signs were read as bytes and turned the cleaner off silently. The start summary now carries the resolved levels. Fixed after the review.
- 2026-11-28: `--pod-start` is required on `dind-cleaner run`; without it the cleaner took "now", and a manual run would have removed every container as a leftover. Decided by the user.
- 2026-11-28: the window of the forced image removal is named: a container created from the image between the listing and the removal loses its image. Kept as designed. Decided by the user.
- 2026-11-28: decisions made during the build are recorded in the body: the age sweep's build-cache bound is capped at the pod start; a container is removed with its anonymous volumes unless a volume it mounts is pinned; the tracker falls back to the image name when inspecting the container fails. Also from the whole-branch review: an image, volume or container is tried at most once per pass (a build-cache batch is skipped only after a failed or empty prune), the shutdown lists only containers before its removals, and the end summary counts the containers and "Exporting volume data" images it removed.
- 2026-11-28: open decision: the `+ 2` second margin and the 0.1-second poll in `run.sh` are hard-coded. The user will decide later whether they become variables.
- 2026-11-30: `run.sh` checks the effective config with `dockerd --validate` and uses the original file when `dockerd` rejects it. The pull-request review found that a rejected effective config was retried forever, so the pod never got a daemon. The check does not catch a rule that BuildKit rejects only when the daemon starts. Decided by the user.
- 2026-11-30: dry run changes nothing but the state file. The pull-request review found that it still replaced Docker's default builder GC with the backstop, which is inert above half the emergency level, and still deleted the old cleaner's files. In dry run `daemon-config` now writes no effective config and logs the `builder.gc` section it would add, and the startup routine logs the old files it would delete. A real run logs the added section too. Decided by the user.
- 2026-11-30: on SIGTERM a removal in flight is abandoned, and the shutdown routine runs under its own deadline, which starts with the routine. The pull-request review found that a slow prune or image removal in flight at SIGTERM could use up the whole budget, so that the routine removed no container. Startup, the ticks and the tracker now run under one context that ends on SIGTERM; the manager's stop flag is gone. Decided by the user.
- 2026-11-30: three changes to the idle rule, from the pull-request review. The idle recheck interval counts from the end of a pass, not its start: a pass longer than the interval was due again at once. Passes woken by container events are spaced by the new `CLEANER_WAKE_RECHECK_INTERVAL_SECONDS` (5 seconds by default): a build that ends containers every second ran a full pass every second while nothing could be evicted. A dry-run pass or sweep takes one snapshot for its whole queue instead of one per candidate. Not changed: a candidate that failed is tried and logged again on every pass. Decided by the user.
- 2026-11-30: volume events are followed on a stream of their own. The pull-request review found that the tracker applied events one at a time and waited for a container inspect, up to the Docker call timeout, on every container create and start; a volume's mount event could wait behind that while a pass evicted the volume as cache from before the build. It follows from the code and was not reproduced. An image's use can still lag in the same way. Decided by the user.
- 2026-11-30: when the data root has no available space, the backstop assumes a root reserve of at least 5% of the size. The pull-request review found that a volume filled into the reserve gave a reserve close to zero, which put the backstop back at about 0% free as `df` shows it. On a full filesystem that keeps no reserve the backstop then acts at about the emergency level, not half of it, for that pod. Decided by the user.
- 2026-11-30: the three levels of a resource are set together or not at all; with only one or two set, all three fall back to the defaults and the old threshold is not used. The pull-request review found that a single level was checked against the fixed defaults of the other two, so that `CLEANER_SPACE_MIN_FREE=5GB` on a 16Gi volume, the example in this document, reverted all three. The chart defines all three, so a customer has to unset one to get there. Decided by the user.
- 2026-11-30: with `USE_DIND_IMAGES_LIB` set and no library directory available, `run.sh` gives the cleaner the root `dockerd` really runs on. `run.sh` points `DOCKERD_DATA_ROOT` at the library's destination before it knows a library was moved there; the old scripts fell back to the default root when that variable was not exported, while the new commands were handed a directory that does not exist, so the cleaner exited and was restarted for the life of the pod. `DOCKERD_DATA_ROOT` itself is unchanged, because the SIGTERM trap removes it in this mode. Decided by the user.
- 2026-11-30: when only inodes are short, a build-cache prune is bounded to the bytes between the minimum and the target level. The pull-request review found that the bound was computed from bytes alone, so under inode pressure a prune removed its whole batch, and an inode emergency removed all unused build cache. Decided by the user.
- 2026-11-30: open question: whether a build-cache record that newer records were built on can be pruned before them. Docker may list such a record as unused with its own, older last use, in which case tier 1 queues it by that time and its prune deletes nothing until the newer records are gone. `TestFactBuildCacheChain` checks it; it has not run yet. Until then a prune that deletes nothing is logged as an ordinary outcome, not as a failed eviction. If the fact test fails, the fix is to date a record by the newest last use among the records built on it. Decided by the user.
- 2026-11-30: an image pin with no tag, no digest and no `*`, the style of the removed `preserved-images` file, is logged at startup as matching nothing. Matching stays exact. Decided by the user.
- 2026-11-30: the age sweep interval counts from a sweep that could list Docker's objects. A sweep whose first listing failed was not tried again for a full interval. Decided by the user.
- 2026-11-30: the cleaner keeps measuring free space as `df` shows it, and the documents state what that means on ext4. The pull-request review found that the root reserve puts the cache ceiling at 70 to 75% of the volume there, not the 75 to 80% this design's comparison and the README gave, and that `DISK_USAGE_THRESHOLD=0.8` acts five points earlier than under the old cleaner. The defaults stay 20%, 25% and 10%. Decided by the user.
- 2026-11-30: the cleaner keeps computing the bound of a build-cache prune. The pull-request review suggested BuildKit's own `minFreeSpace` in its place; that comes from reading source and changes a behaviour a fact test pins, so it is recorded under Follow-ups. Decided by the user.
- 2026-11-30: open decision: on `local` the node agent deletes idle volumes at the level where the cleaner starts evicting, so the cleaner trims running builds' cache first. The pull-request review found it while checking `dind-volume-utils`; it is not a regression. It is recorded under Follow-ups, and the user will decide later what to advise operators. Decided by the user.
- 2026-11-30: the stage-2 metrics include the time spent below the emergency level. The pull-request review pointed out that a build that fills the volume itself runs between the emergency level and the tier-2 target, which is where a no-space report after release would most likely come from. The behaviour is as designed and unchanged. Decided by the user.
- 2026-11-30: the README and this document say that the backstop replaces Docker's default rule for cache mounts, local sources and git checkouts unused for 48 hours. The behaviour is unchanged; the pull-request review asked for it to be stated. Decided by the user.
- 2026-12-01: the state file's temporary file has a fixed name. The pull-request review found that each write used a new random name, so a cleaner killed between creating the file and renaming it left a file on the persistent volume that nothing removed. Writes are serialized, so one name is enough, and the next write replaces a leftover. Decided by the user.
- 2026-12-01: the linter runs locally, not yet in CI. The pull-request review asked for a `golangci-lint` step in the unit-test workflow. The module now has a `.golangci.yml` (the default linters plus `revive`, `gocritic`, `unparam` and `predeclared`) and `make lint`, and passes them; the workflow step is left to the CI work and listed under Follow-ups. Decided by the user.
- 2026-12-01: the cleaner does not read the old cleaner's variables. As approved, `DISK_USAGE_THRESHOLD` and `INODES_USAGE_THRESHOLD` were mapped to levels, `DISABLE_CLEANER_AGENT` without `CLEAN_DOCKER` turned the cleaner off, the others were ignored, and one log line reported all of them. The image is only ever released with the chart, which sets the new variables by default and documents the change, so that handling could never apply; and once the chart stops setting `CLEAN_DOCKER`, the off switch would have turned the whole cleaner off for someone who had only disabled the old mid-run agent. All of it is removed, with no log line. Decided by the user, variable by variable.
- 2026-12-01: the switch that turns the cleaner off is `CLEANER_DISABLED`, off by default; `CLEANER_ENABLED`, on by default, is gone and is not read. A boolean variable must not be true by default. It is parsed like `CLEANER_DRY_RUN`: any non-empty value other than `false` or `0` turns it on, so the note for an unrecognized value is gone too. The parsing rule was chosen by the builder to match the other switch; the name was decided by the user.
- 2026-12-01: both switches accept only `true`, `1`, `false` and `0`; any other value is logged and leaves the switch off. As first built, any non-empty value other than `false` or `0` turned a switch on, which is also how the old cleaner read `CLEANER_DRY_RUN`, so a mistyped `false` turned the cleaner off. The other side of the strict rule: a value such as `CLEANER_DRY_RUN=yes`, which the old cleaner took as a dry run, now leaves dry run off, with a log line. This replaces the parsing rule in the entry above. Decided by the user.
- 2026-12-01: the Go module and its README live in the top-level `dind-cleaner` directory. It was `cleaner/dind-cleaner`, nested under the bash cleaner's directory; with the scripts removed that directory held nothing else, and the new name matches the module's. The module path and the binary's name are unchanged. Decided by the user.
