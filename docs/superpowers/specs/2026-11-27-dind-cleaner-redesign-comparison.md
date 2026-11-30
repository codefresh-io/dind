# dind cleaner: current vs proposed

Companion to `2026-11-27-dind-cleaner-redesign-design.md`.

- **Current** is the code on `master` (`run.sh`, `cleaner/`) with the venona chart defaults: `CLEAN_DOCKER=true`, 4-hour retain periods, clean every 6 hours or 5 builds, 80% thresholds, 30-second grace period.
- **Proposed** is the design document as it stands.

## Effect on the two complaints

| Complaint | Cause today | What changes |
|---|---|---|
| Build fails with no space left | Nothing cleans at start. Mid-run cleanup waits for 90% and cannot free build cache. Shutdown cleanup is often killed by the grace period. | Space is checked every second from pod start. Eviction begins at 20% free and covers build cache. Shutdown no longer does the heavy work. |
| Build is slow, cache seems unused | Cache expires 4 hours after last use. Usage is read from only the last 256 Docker events. BuildKit trims build cache from about 76% used. A full prune wipes everything when the volume stays above 80%. | Nothing expires while there is room. Usage comes from the live event stream. Build cache is evicted by the same rule as images. There is no full wipe. |

## When cleaning happens

| | Current | Proposed |
|---|---|---|
| At pod start | Nothing. | Leftover containers from an unclean shutdown are removed. If free space is below the trigger, eviction starts at once, without delaying `dockerd`. |
| During the build | Agent polls every 5 seconds and acts above 90% used. | Free space is read every second; eviction starts below 20% free. |
| At shutdown | The main cleanup: all containers, then volumes and images past retention, then possibly a full prune. | Fast work only: save state, remove containers, temporary images and unused networks. No eviction. |
| Scheduled trigger | At shutdown, if the last clean was 6 hours or 5 builds ago, or usage is above 80%. | None. Space drives everything. An hourly age sweep runs only if the customer sets an age limit. |
| Shutdown duration | Unbounded. Work beyond the 30-second grace period is killed and retried at the next shutdown. | Bounded by a 20-second budget. |

## What is removed, and in what order

| | Current | Proposed |
|---|---|---|
| Rule | Age. An image or volume with no event in the last 4 hours is removed at the next clean, whether or not space is needed. | Least recently used first, and only when space is needed. |
| Usage signal | A snapshot of Docker's in-memory buffer (last 256 events), saved at shutdown and before agent stages. | The live event stream, recorded in a state file on the volume. |
| Order across kinds | Fixed stages: exited containers, then volumes, then images, then every image built more than 3 hours ago. | One queue across images, volumes and build cache, ordered by last use. |
| When it stops | Agent stages stop once usage is back under 90%. The shutdown clean removes everything past retention. | At 25% free. |
| Last resort | At shutdown: `docker system prune -a --volumes` if still above 80%. It wipes all images and build cache but leaves named volumes. Mid-run: prune all images built over 3 hours ago, then pull `fs-ops` again. | Below 10% free, with nothing older left: this build's recreatable idle cache, then exited containers, then its unpushed local images. Never a full wipe. |
| Nothing left to remove | The agent repeats every stage every 5 seconds and writes new event files each time. | Logs once and idles. Rechecks on relevant events, on crossing the emergency level, or every 30 seconds. |

## Kinds of cache

| | Current | Proposed |
|---|---|---|
| Pulled and built images | Removed after 4 hours without an event, if also built more than 4 hours ago. Force-removed. | Evicted by last use. Skipped while any container references them. |
| Named volumes | Removed after 4 hours without an event. | Evicted by last use. Never removed if this build created or mounted them. |
| Anonymous volumes | Left behind when containers are removed; kept 4 hours. | Removed with their containers. Unreferenced ones are evicted first. |
| Build cache (daemon's BuildKit) | Not managed. BuildKit's own collector trims it from about 76% used, down to about 2 GB on a 16Gi volume. | In the same queue as images and volumes. BuildKit's collector only acts below 5% free. |
| Classic builder layers | Intermediate images removed through the parent tree. | Go with their leaf image. |
| Customer `docker-container` builder | Its state volume is removed after 4 hours unused. | Its state volume is kept or dropped whole, by last use. |
| Exited containers mid-run | The first thing removed, at 90%. | Removed only in the emergency tier, after this build's recreatable cache. The images they held are then freed as well. |
| Pinned items | A file in the image listing `fs-ops` and `pikolo`. | Customer patterns for images and volumes. Nothing built in. |

## Protection of the running build

| | Current | Proposed |
|---|---|---|
| Items in use | Relies on Docker refusing the removal. | Excluded before any removal is attempted. |
| Items this build touched | Protected only if they are among the last 256 events. | Protected until the emergency tier. Named volumes are protected always. |
| Image pulled just before its step | Can be removed by the 3-hour purge. | Protected as part of this build. |

## Space levels

| | Current | Proposed |
|---|---|---|
| Trigger | 80% used at shutdown; 90% used mid-run (hard-coded). | 20% free, at any time. Free is what `df` shows as available, so on ext4, which keeps 5% for root, that is 75% used. |
| Target | None. | 25% free. |
| Emergency level | None. | 10% free. |
| Inodes | Same thresholds as disk. | The same three levels, set separately. |
| Units | Fraction of the disk. | Percentage or absolute size. |

## Configuration

| | Current | Proposed |
|---|---|---|
| On and off | `CLEAN_DOCKER` for shutdown cleanup, `DISABLE_CLEANER_AGENT` for mid-run. | `CLEANER_ENABLED`. Both old switches set to "off" still disable it. |
| Retention | `IMAGE_RETAIN_PERIOD`, `VOLUMES_RETAIN_PERIOD`. | None by default. Optional `CLEANER_MAX_UNUSED_AGE_HOURS`. The old variables are ignored. |
| Frequency | `CLEAN_PERIOD_SECONDS`, `CLEAN_PERIOD_BUILDS`. | Not needed. The old variables are ignored. |
| Thresholds | `DISK_USAGE_THRESHOLD`, `INODES_USAGE_THRESHOLD`, used at shutdown only. | `CLEANER_SPACE_MIN_FREE`, `CLEANER_SPACE_TARGET_FREE`, `CLEANER_SPACE_EMERGENCY_FREE`, plus `CLEANER_INODES_*` variants. The old thresholds are still honoured when the new ones are unset. |
| Dry run | `CLEANER_DRY_RUN`. | Same variable. |
| Timing | Hard-coded: 5-second poll, 1-second lock wait, 10-day event files. | Every interval and timeout is a variable (`CLEANER_*_INTERVAL_SECONDS`, `CLEANER_*_TIMEOUT_SECONDS`). |
| Pins | Edit a file and rebuild the image. | `CLEANER_KEEP_IMAGES`, `CLEANER_KEEP_VOLUMES`. |
| BuildKit collector | Docker defaults, unless `builder.gc` is set in `daemon.json`. | A backstop rule is added, unless `builder.gc` is set in `daemon.json`. |

## Operations

| | Current | Proposed |
|---|---|---|
| Logs | Command echo and `df` dumps. No reason per removal. | A start summary, one line per eviction with its reason, and an end summary. |
| Metrics | Last cleaned and pruned timestamps; agent action counters. | None from the cleaner in stage 1. Disk and inode usage metrics are unchanged. |
| `local` storage | Thresholds measured on the node's disk. Age expiry keeps each volume small. | Thresholds measured on the node's disk. The cleaner frees only its own cache and idles when it runs out. An age limit is recommended. |
| When something fails | If the list of images to keep cannot be read, everything past retention is deleted. | A failed removal skips that item. A lost state file means starting with an empty usage log. |
| Implementation | Four bash scripts, a Go helper for images, and a lock file between them. | One Go binary with two subcommands. |
| Tests | None. | Unit tests on every pull request. Integration tests against a real daemon, run locally in stage 1 and automatically in CI from stage 2. |

## What stays the same

- All containers are removed at shutdown.
- Images labelled `io.codefresh.operationName=Exporting volume data` are removed at shutdown.
- Unused networks are pruned at shutdown.
- The `created`, `last_used` and `pods` files written by `run.sh` are untouched.
- Knobs are set through `runtime.dind.env` in the chart.

## Trade-offs to be aware of

- **Volumes will sit fuller.** Today age expiry keeps volumes well below their size. The proposed cleaner lets them fill to the trigger and hold there, so usage (used over total) will hover around 70–75% on ext4, which keeps 5% for root, and 75–80% on a filesystem with no reserve. Dashboards and alerts on dind volume usage should expect that.
- **`local` storage fills node disks further** for the same reason, unless an age limit is set.
- **No cleaner metrics until stage 2.**
- **First run after upgrade is less precise.** There is no usage log yet, so ties are broken by image build date and volume creation date. This fades as builds run.
- **More code to own.** The usage log's correctness is ours, where today's scripts lean on Docker's prune commands.
