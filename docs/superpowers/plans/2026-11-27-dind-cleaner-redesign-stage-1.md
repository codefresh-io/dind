# dind Cleaner Redesign, Stage 1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the bash cleaner with one Go space manager (`dind-cleaner daemon-config` and `dind-cleaner run`) that evicts the least recently used images, volumes and build cache when the data root runs short of space, wired into `run.sh`, with unit tests on every pull request and integration tests run locally with `make integration`.

**Architecture:** A pure decision core (`policy`) takes a Docker inventory snapshot, the usage log, free space and configuration, and returns an ordered eviction queue. A thin manager executes it one removal at a time through a narrow Docker adapter. Usage is recorded from the live event stream into a state file on the volume. Everything the cleaner reports goes through one `report.Reporter` interface, which stage 2 will extend with metrics and traces.

**Tech Stack:** Go 1.26 (module `github.com/codefresh-io/dind-cleaner`), `github.com/moby/moby/client` v0.6.2 (API types v1.56.1), stdlib `log/slog` and `syscall.Statfs`, `github.com/docker/go-units`, bash (`run.sh`), GitHub Actions, Docker 29.9.3 (`docker:29.9.3-dind`).

**Spec:** `docs/superpowers/specs/2026-11-27-dind-cleaner-redesign-design.md` (source of truth) and `docs/superpowers/specs/2026-11-27-dind-cleaner-redesign-comparison.md`.

## Global Constraints

- Base branch: `master`. Do not take anything from `use-dhi`.
- Work on branch `cleaner-redesign-stage-1`, created from `master`. Commit there after each task's verification passes, with conventional-commit subjects (`feat:`, `test:`, `build:`, `ci:`, `docs:`, `refactor:`, `chore:`). **Never push**; the user confirms pushes.
- Do not reopen anything the spec decides, including its list "Calls made in this document". If a `TestFact*` test (Task 2) fails, stop and report to the user; do not adapt code or tests around it.
- Stage 1 only. No metrics, no traces, no CI job for integration tests, no change in `../venona` (read-only reference), no rootless port.
- Variable names are final: every interval and timeout ends in `_SECONDS`, the age limit is `CLEANER_MAX_UNUSED_AGE_HOURS`, space and inode levels take values like `20%` or `5GB`.
- No interval or timeout is hard-coded in Go or in `run.sh`. Each comes from its variable, with the spec's default.
- The cleaner uses only the Docker API. It never reads Docker's on-disk layout and never scans the disk (`du`). Its only filesystem access is `statfs` on the data root and its own files under the stat directory.
- The Go module stays in `cleaner/dind-cleaner` with module path `github.com/codefresh-io/dind-cleaner` and `go 1.26.0`. Keep `github.com/moby/moby/client` at v0.6.2. Dependency changes are limited to: dropping `github.com/golang/glog`, and modules already in `go.sum` moving from indirect to direct at their current versions (`github.com/docker/go-units`, `github.com/moby/moby/api`, `github.com/containerd/errdefs`). No new modules and no version changes.
- Code comments only where they explain a non-obvious design choice. Never describe the change itself or mention a ticket.
- Tests use stdlib `testing` only. Unit tests must pass on Linux and macOS.

## Review Focus

Inputs the spec implies but does not list among its tests. Each has a test in the task that owns the code.

1. **A short-lived container is gone before its `create` event is processed** (`docker run --rm`). The image must still count as used, or a hot image is evicted and pulled again. Test: Task 9, `TestApplyContainerGoneFallsBackToImageName`.
2. **A removal that keeps failing** (image with dependent children, volume in use by a race). It must be tried once per pass and must not be retried every second. Test: Task 10, `TestPassSkipsFailedRemoval`, `TestIdleAfterFailedRemovals`.
3. **The Docker API errors or hangs mid-run** (`run.sh` restarts `dockerd`, a call exceeds its timeout). The cleaner must keep running and retry. Tests: Task 8, `TestClientAppliesTimeout`; Task 9, `TestRunReconnectsFromLastEvent`; Task 10, `TestTickSurvivesDockerError`.
4. **Events arrive again or out of order** after a reconnect. A replayed old event must never move a last-used time backwards. Test: Task 5, `TestTouchKeepsNewest`.
5. **A customer `daemon.json` spells the keys differently or has `builder` without `gc`** (`"Builder": {"GC": ...}`, `"builder": {"entitlements": ...}`). Their GC must be detected whatever the case, and other `builder` members must survive. Test: Task 4, `TestGenerateKeepsCustomerGC`, `TestGenerateAddsBackstop`.

## Builder Decisions

The spec's "Left to the builder" items, settled here.

- **Package layout:** see File Structure.
- **Logging:** stdlib `log/slog`, `slog.NewTextHandler(os.Stdout, nil)`, so each line is `time=… level=… msg=… key=value …`. Report lines and their keys are pinned in Task 7.
- **Docker calls:** pinned in Task 8.
- **Build-cache prune is bounded.** Each prune passes the `until` cutoff the spec describes and `MaxUsedSpace` = (size of all unshared records) − (bytes still short of the pass target), so one call frees about what is needed. `TestFactBuildCachePruneBound` confirms the semantics before any code depends on them.
- **Integration data root:** a 1 GiB sparse file on a named Docker volume, formatted ext4 and loop-mounted at `/var/lib/docker` inside the privileged pod container before `run.sh` starts. It is a real filesystem with real inode limits, and it survives across "pods", which are successive containers on the same volume.
- **Unit-test workflow:** `.github/workflows/unit-tests.yaml`, on every pull request, Go version from `go.mod`.
- **Free space basis:** free bytes = `Bavail × Bsize`, total = `Blocks × Bsize`, inodes = `Ffree` / `Files`. This is what `df` prints as available and total. The root reserve is `(Bfree − Bavail) × Bsize`, never negative; only the BuildKit backstop uses it (user decision, 2026-11-28).
- **Sizes** are parsed with `units.RAMInBytes`, so `5GB` means 5 × 2³⁰ bytes, as in Docker's own `daemon.json`. A value ending in `%` is a percentage and must be greater than 0 and less than 100.
- **Inode levels mirror space levels.** "Below a level" means space or inodes are below it. "At target" means both are at or above it.
- **`dind-cleaner run` exit codes:** 0 when the cleaner is disabled or after a completed SIGTERM shutdown; 1 otherwise. `run.sh` restarts it only on a non-zero exit.
- **`daemon-config` when disabled:** writes no file and exits 0. `run.sh` passes `--config-file` for the effective file only if it exists. The effective file is `/run/dind-cleaner/daemon.json`.
- **Events are requested from the pod start time** on the first connection, so uses between `dockerd` start and cleaner start are not lost; after an error, from the last event time.
- **Pins protect an item everywhere**, including the age sweep and the shutdown removal of "Exporting volume data" images.
- **Dry run** applies to every Docker removal (passes, age sweep, leftovers, shutdown). A dry-run pass reports each candidate once in order, then ends as "nothing left" and idles, so it reports the queue again at most once per idle recheck. The state file is still written and the old cleaner's files are still deleted.
- **Tiers in reports:** tier 1 and 2 are the spec's tiers; age-limit removals are tier 1; leftover containers are tier 0.

Facts read from source in the local module cache, not run: the client signatures in moby client v0.6.2; builder GC config keys, image event actor IDs and the `com.docker.volume.anonymous` label in moby v28.5.2. Task 2 confirms the ones that matter against the real daemon.

## File Structure

```
Makefile                                   test, image, facts, integration targets
.github/workflows/unit-tests.yaml          unit tests on every pull request
Dockerfile                                 cleaner build stage copies cmd/ and internal/
run.sh                                     daemon-config, supervisor, SIGTERM handling
monitor/metrics.sh                         old cleaner metric blocks removed
README.md, cleaner/README.md               rewritten
cleaner/dind-cleaner/
  cmd/main.go                              subcommands, flags, signals, wiring
  internal/config/                         environment → Config; levels; old variables; pins
  internal/disk/                           statfs → Stat
  internal/daemonconfig/                   effective daemon.json
  internal/inventory/                      Snapshot and item types (data only)
  internal/usage/                          usage log and state file
  internal/policy/                         pure eviction decisions
  internal/report/                         Reporter interface and log implementation
  internal/docker/                         adapter over the moby client
  internal/tracker/                        Docker events → usage log
  internal/manager/                        startup, loop, passes, age sweep, shutdown
  integration/                             //go:build integration: harness, facts, scenarios
```

Removed: `cleaner/cleaner-agent.sh`, `cleaner/docker-clean.sh`, `cleaner/docker-clean-sigterm.sh`, `cleaner/functions.sh`, `cleaner/config`, `cleaner/preserved-images`, `cleaner/dind-cleaner/test/`.

## Prerequisites for whoever runs the plan

- A Docker engine that allows privileged containers, with `docker buildx` on the host CLI. The image under test has no buildx plugin, so tests drive builds from the host CLI against the pod's TCP port.
- `docker login` with pull access to `octopusdeploy/dhi-golang` and `octopusdeploy/dhi-node-exporter`; the image build needs them.
- Go. The local toolchain is 1.23.2 and `go.mod` asks for 1.26.0, so the first `go` command downloads the 1.26 toolchain and needs network access.

---

### Task 1: Integration harness and one-command runner

**Files:**
- Create: `Makefile`
- Create: `cleaner/dind-cleaner/integration/harness_test.go`
- Create: `cleaner/dind-cleaner/integration/smoke_test.go`
- Delete: `cleaner/dind-cleaner/test/` (stale)

**Interfaces:**
- Produces (package `integration`, every file starts with `//go:build integration`):

```go
const fillerMiB = 40
const DefaultDaemonJSON = `{"hosts":["unix:///var/run/docker.sock","tcp://0.0.0.0:1300"],"storage-driver":"overlay2","insecure-registries":["registry:5000"]}`

type Env struct{ /* network, registry container, disk volume */ }
func NewEnv(t *testing.T) *Env // registers cleanup of everything it creates

type PodOptions struct {
	Env        map[string]string // extra environment for run.sh and the cleaner
	DaemonJSON string            // written to /etc/docker/daemon.json before run.sh; DefaultDaemonJSON when empty
}
func (e *Env) StartPod(t *testing.T, o PodOptions) *Pod // returns when the pod's Docker API answers; fails with the pod log after 120s

type Pod struct {
	Name string
	API  *client.Client // moby client on the published port
}
func (p *Pod) Docker(args ...string) (string, error) // host CLI: docker -H tcp://127.0.0.1:<port> args...
func (p *Pod) MustDocker(args ...string) string
func (p *Pod) Exec(args ...string) string             // docker exec <pod> args... on the host engine
func (p *Pod) Logs() string
func (p *Pod) Stop(grace time.Duration) time.Duration // docker stop -t <grace>; returns how long it took
func (p *Pod) Disk() (free, total int64)              // stat -f -c '%a %b %S' /var/lib/docker inside the pod
func (p *Pod) ImportImage(ref string, mib int) string // docker import of a tar holding one random file; returns the image ID
func (p *Pod) SeedBusybox() string                    // host: docker save busybox:1.37 | pod: docker load, tag and push; returns "registry:5000/busybox:1.37"
func (p *Pod) PushPull(ref string) string             // tag as registry:5000/<ref>, push, remove both tags, pull; returns the registry ref
func Eventually(t *testing.T, timeout time.Duration, what string, cond func() bool)
```

- The image under test comes from the environment variable `DIND_IT_IMAGE`; tests skip with a clear message when it is unset.

- [ ] **Step 1: Write the `Makefile`**

```make
IT_IMAGE ?= dind-cleaner-it:local
GO_DIR := cleaner/dind-cleaner

.PHONY: test image facts integration

test:
	cd $(GO_DIR) && go vet ./... && go vet -tags integration ./integration/... && go test -race ./...

image:
	docker build -t $(IT_IMAGE) .

facts: image
	cd $(GO_DIR) && DIND_IT_IMAGE=$(IT_IMAGE) go test -tags integration -count=1 -timeout 30m -v -run 'TestHarness|TestFact' ./integration/...

integration: image
	cd $(GO_DIR) && DIND_IT_IMAGE=$(IT_IMAGE) go test -tags integration -count=1 -timeout 60m -v ./integration/... $(ARGS)
```

- [ ] **Step 2: Write `TestHarnessSmoke` in `smoke_test.go`**

```go
func TestHarnessSmoke(t *testing.T) {
	env := NewEnv(t)
	off := map[string]string{"CLEANER_ENABLED": "false", "DISABLE_CLEANER_AGENT": "1"}
	p := env.StartPod(t, PodOptions{Env: off})

	free, total := p.Disk()
	// total is between 850<<20 and 1<<30; free <= total
	// p.Exec("cat", "/proc/mounts") has a line containing " /var/lib/docker ext4 "
	// p.MustDocker("info", "--format", "{{.Driver}}") == "overlay2"

	ref := p.SeedBusybox()
	p.MustDocker("run", "--rm", ref, "true")
	p.ImportImage("filler:1", fillerMiB)
	free2, _ := p.Disk()
	// free - free2 >= 35<<20

	// p.Stop(30*time.Second) < 30*time.Second

	p2 := env.StartPod(t, PodOptions{Env: off})
	// p2.MustDocker("image", "inspect", "filler:1") succeeds: the data root survives across pods
}
```

- [ ] **Step 3: Run it to see it fail**

Run: `make integration ARGS='-run TestHarnessSmoke'`
Expected: build failure, `undefined: NewEnv`.

- [ ] **Step 4: Implement the harness in `harness_test.go`**

`NewEnv` creates a user-defined network, a `registry:2` container on it with network alias `registry` and no published port, and a named volume for the disk image. It pulls `registry:2` and `busybox:1.37` on the host engine only if missing. Names carry a random suffix.

`StartPod` runs exactly this, with no host bind mounts:

```
docker run -d --privileged --name <name> --network <net> -p 127.0.0.1::1300 \
  -v <diskVolume>:/it-disk -e IT_DISK_SIZE=1G -e IT_DAEMON_JSON=<json> [-e K=V ...] \
  --entrypoint /bin/sh "$DIND_IT_IMAGE" -c '<bootstrap>'
```

```sh
set -e
[ -f /it-disk/disk.img ] || { truncate -s "$IT_DISK_SIZE" /it-disk/disk.img; mkfs.ext4 -q -F /it-disk/disk.img; }
mount -o loop /it-disk/disk.img /var/lib/docker
mkdir -p /etc/docker
printf '%s' "$IT_DAEMON_JSON" > /etc/docker/daemon.json
exec /dind/run.sh
```

`exec` keeps `run.sh` as PID 1 so `docker stop` delivers SIGTERM to it. If `mount -o loop` fails with "can't setup loop device", replace that line with `dev=$(losetup -f); [ -b "$dev" ] || mknod "$dev" b 7 "${dev#/dev/loop}"; losetup "$dev" /it-disk/disk.img; mount "$dev" /var/lib/docker`. If the host cannot provide loop devices at all, stop and report; do not switch to tmpfs.

- [ ] **Step 5: Run it to see it pass**

Run: `make integration ARGS='-run TestHarnessSmoke'`
Expected: `--- PASS: TestHarnessSmoke`.

- [ ] **Step 6: Delete `cleaner/dind-cleaner/test/` and check the module still vets**

Run: `make test`
Expected: exit 0 (no unit tests yet).

---

### Task 2: Confirm the Docker facts the design relies on (gate)

Nothing in the spec's "Facts this design relies on" was run. These tests run against the image built from the current tree, with the cleaner off, before any cleaner code is written. They stay in the suite and are run again whenever the Docker version changes.

**Files:**
- Create: `cleaner/dind-cleaner/integration/facts_test.go`
- Modify: `cleaner/dind-cleaner/integration/harness_test.go` (build helpers)

**Interfaces:**
- Consumes: Task 1 harness.
- Produces:

```go
func (p *Pod) BuildKit(dockerfile string, args ...string) string     // host CLI `buildx build` against the pod, context = temp dir holding the Dockerfile
func (p *Pod) ClassicBuild(dockerfile string, args ...string) string // same with DOCKER_BUILDKIT=0 `build`
func (p *Pod) BuildCache() []build.CacheRecord                       // API.DiskUsage(BuildCache: true, Verbose: true)
func blobDockerfile(base string, n, mib int) string
// FROM <base>
// RUN dd if=/dev/urandom of=/blob bs=1M count=<mib> && echo blob-<n>
```

All pods in this task run with `CLEANER_ENABLED=false` and `DISABLE_CLEANER_AGENT=1`. A blob record is found by `strings.Contains(record.Description, "blob-<n>")`.

- [ ] **Step 1: Write `TestFactEventStream`**

Subscribe with `p.API.Events(ctx, client.EventsListOptions{Filters: client.Filters{}.Add("type", "container", "image", "volume")})`, perform the actions, collect events until 5 seconds pass without one. "Resolves to X" means the actor ID equals image ID X, or `p.API.ImageInspect(ctx, actorID)` returns ID X.

| Action | Events that must arrive |
|---|---|
| `pull registry:5000/busybox:1.37` | image `pull`; actor resolves to the image |
| `tag <busybox> copy:1` | image `tag`; actor resolves to the image |
| `run --name c1 -v named:/n -v /anon <busybox> true` | container `create` and `start` with actor ID = c1's ID and attribute `image` = the ref used; container `die`; volume `create` for `named` and for one 64-hex name; volume `mount` and `unmount` with actor ID `named` |
| `save copy:1 -o <file>` then `rmi copy:1`, `load -i <file>` | image `save`, image `load`; each actor resolves to the image |
| `ImportImage("imp:1", 1)` | image `import`; actor resolves to `imp:1` |
| `tag imp:1 registry:5000/imp:1`, `push registry:5000/imp:1` | image `push`; actor resolves to `imp:1` |
| `BuildKit(blobDockerfile(busybox, 1, 1), "-t", "bk:1")`, `ClassicBuild(blobDockerfile(busybox, 2, 1), "-t", "cl:1")` | image `tag` for each; actor resolves to the built image |
| `rm -v c1`, `rmi imp:1 registry:5000/imp:1`, `volume rm named` | container `destroy`; image `delete` with actor ID = `imp:1`'s former ID; volume `destroy` with actor ID `named` |

Also assert every event has `TimeNano > 0`, and that a second subscription with `Since` set to the test's start time (formatted `<seconds>.<9-digit nanoseconds>`) replays c1's `create` event. Log the raw actor ID seen for each image action with `t.Logf`.

- [ ] **Step 2: Write `TestFactRegistryDigest`**

`digests(ref)` = `RepoDigests` from `ImageInspect`, without entries containing `<none>`.

```go
// pulled:  len(digests("registry:5000/busybox:1.37")) >= 1
// built:   len(digests("bk:1")) == 0 and len(digests("cl:1")) == 0   (BuildKit and classic, not pushed)
// import:  len(digests("imp:1")) == 0
// loaded:  save cl:1, rmi cl:1, load → len(digests("cl:1")) == 0
// pushed:  tag bk:1 registry:5000/bk:1, push → len(digests("bk:1")) >= 1
```

- [ ] **Step 3: Write `TestFactBuildCachePruneUntil`**

Run three cache-only builds, 3 seconds apart: `p.BuildKit(blobDockerfile(busybox, n, 20), "--output", "type=cacheonly")` for n = 1, 2, 3. Run one more with `-t shared:1` so its layers are shared with an image.

```go
// every blob record has LastUsedAt != nil
// cutoff := midpoint between blob-1's and blob-2's LastUsedAt
// r1, _ := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
//         Filters: client.Filters{}.Add("until", fmt.Sprintf("%d.%09d", cutoff.Unix(), cutoff.Nanosecond()))})
// r1.Report.CachesDeleted contains blob-1's ID; blob-2 and blob-3 are still listed
// no deleted ID belonged to a record that had Shared == true or Type "internal" or "frontend"
// r2: same call with All: true and until = now → no record with InUse == false is left
```

- [ ] **Step 4: Write `TestFactBuildCachePruneBound`**

Six cache-only builds of 20 MiB, n = 1..6, 1 second apart.

```go
// total := sum of Size over records with Shared == false
// r, _ := p.API.BuildCachePrune(ctx, client.BuildCachePruneOptions{
//         MaxUsedSpace: total - 45<<20,
//         Filters:      client.Filters{}.Add("until", <now>)})
// blob-1's ID is in r.Report.CachesDeleted (oldest goes first)
// blob-6 is still listed (the call stopped at the bound)
// r.Report.SpaceReclaimed >= 40<<20
```

- [ ] **Step 5: Write `TestFactBackstopInert`**

Start and stop a throwaway pod on the Env to format the disk and read `total` from `Disk()`. Read the root reserve too, with a new harness helper `func (p *Pod) Reserved() int64` (`stat -f -c '%f %a %S'`: free blocks minus available blocks, times block size). Start the real pod with `DaemonJSON` = `DefaultDaemonJSON` plus `"builder":{"gc":{"enabled":true,"policy":[{"all":true,"minFreeSpace":"<total/20 + reserve>","maxUsedSpace":"<total>"}]}}`. BuildKit counts the root reserve as free, so the reserve is added to make the rule act at 5% free as `df` shows it.

```go
// Phase A, inert above the level: four cache-only 20 MiB builds; ids := IDs of records with InUse == false.
//   time.Sleep(90 * time.Second)   // BuildKit's collector runs about a minute after a build
//   every id in ids is still listed
// Phase B, acts below the level: p.Exec("dd", "if=/dev/zero", "of=/var/lib/docker/it-ballast", "bs=1M", "count=<n>")
//   with n chosen to leave about 3% of total free; one more 1 MiB cache-only build to schedule a collection.
//   Eventually(t, 150*time.Second, "backstop removes build cache", func() bool { at least one id in ids is gone })
```

Phase B is what makes phase A evidence: it shows the collector runs in this setup.

- [ ] **Step 6: Run the gate**

Run: `make facts`
Expected: `PASS` for `TestHarnessSmoke` and all five `TestFact*` tests.

**If any `TestFact*` fails: stop.** Report the test, what was observed and the pod log to the user. A failure means a design assumption does not hold on Docker 29.9.3, and the design is theirs to change. Include the actor IDs logged in Step 1 in the task report either way.

---

### Task 3: Configuration

**Files:**
- Create: `cleaner/dind-cleaner/internal/config/config.go`, `levels.go`, `pins.go`
- Test: `cleaner/dind-cleaner/internal/config/config_test.go`, `levels_test.go`, `pins_test.go`
- Create: `.github/workflows/unit-tests.yaml`
- Modify: `cleaner/dind-cleaner/go.mod` (`github.com/docker/go-units` becomes a direct requirement)

**Interfaces:**
- Produces:

```go
type Level struct {
	Percent float64 // used when Bytes is 0
	Bytes   int64   // absolute size
}
type Levels struct{ Min, Target, Emergency Level }
func DefaultLevels() Levels // 20%, 25%, 10%

type Triple struct{ Min, Target, Emergency int64 }
type Thresholds struct {
	Space        Triple // bytes
	Inodes       Triple
	InodesActive bool // false when the filesystem reports no inode total
}

type Patterns []string
func (p Patterns) Match(names ...string) bool // true when any pattern matches any name

type Config struct {
	Enabled, DryRun         bool
	Space, Inodes           Levels
	KeepImages, KeepVolumes Patterns
	MaxUnusedAge            time.Duration // 0 = off
	CheckInterval, IdleRecheckInterval, AgeSweepInterval, StateWriteInterval,
	EventsRetryInterval, DockerTimeout, ShutdownTimeout time.Duration
	Notes []string // one log line each: fallbacks, and one line for the old variables
}
func Load(getenv func(string) string) Config
func (c Config) Resolve(totalBytes, totalInodes int64) (Thresholds, []string)
```

- [ ] **Step 1: Write the failing tests**

`env(m map[string]string) func(string) string` is a test helper.

```go
func TestLoadDefaults(t *testing.T) {
	c := Load(env(nil))
	// c.Enabled; !c.DryRun; c.Space == DefaultLevels(); c.Inodes == DefaultLevels()
	// c.MaxUnusedAge == 0; len(c.KeepImages) == 0; len(c.KeepVolumes) == 0; len(c.Notes) == 0
	// CheckInterval 1s, IdleRecheckInterval 30s, AgeSweepInterval 3600s, StateWriteInterval 10s,
	// EventsRetryInterval 1s, DockerTimeout 60s, ShutdownTimeout 20s
}
```

`TestLoad` is a table. Each row sets the listed variables and checks the listed result.

| Environment | Result |
|---|---|
| `CLEANER_CHECK_INTERVAL_SECONDS=5` | `CheckInterval` 5s, no note |
| each of the seven Go-side timing variables set to `0`, `-1`, `1.5`, `abc` | its default, and one note naming the variable |
| `CLEANER_SPACE_MIN_FREE=5GB`, `_TARGET_FREE=8GB`, `_EMERGENCY_FREE=2GB` | `Bytes` 5<<30, 8<<30, 2<<30 |
| `CLEANER_SPACE_MIN_FREE=12.5%` | `Space.Min.Percent` 12.5 |
| `CLEANER_SPACE_MIN_FREE` = `abc`, `0%`, `100%`, `-5%` | `Space == DefaultLevels()`, one note |
| `CLEANER_INODES_MIN_FREE=5GB` | `Inodes == DefaultLevels()`, one note (percentage only) |
| `DISK_USAGE_THRESHOLD=0.8` | `Space` 20% / 25% / 10% exactly |
| `DISK_USAGE_THRESHOLD=0.9` | `Space` 10% / 15% / 5% |
| `DISK_USAGE_THRESHOLD=0.9`, `CLEANER_SPACE_MIN_FREE=15%` | `Space` 15% / 25% / 10% (old variable not used) |
| `DISK_USAGE_THRESHOLD=0.9`, `CLEANER_SPACE_TARGET_FREE=30%` | `Space` 10% / 30% / 5% |
| `DISK_USAGE_THRESHOLD` = `1.5`, `0`, `abc` | `Space == DefaultLevels()`, one note |
| `INODES_USAGE_THRESHOLD=0.7` | `Inodes` 30% / 35% / 15% |
| `CLEANER_DRY_RUN` = unset, `""`, `false`, `0` | `DryRun` false |
| `CLEANER_DRY_RUN` = `1`, `true`, `yes` | `DryRun` true |
| `CLEANER_ENABLED=false` or `0` | `Enabled` false |
| `DISABLE_CLEANER_AGENT=1` | `Enabled` false |
| `DISABLE_CLEANER_AGENT=1`, `CLEAN_DOCKER=true` | `Enabled` true |
| `DISABLE_CLEANER_AGENT=1`, `CLEANER_ENABLED=true` | `Enabled` true |
| `CLEANER_ENABLED=maybe` | `Enabled` true, one note |
| `CLEANER_MAX_UNUSED_AGE_HOURS=72` | `MaxUnusedAge` 72h |
| `CLEANER_MAX_UNUSED_AGE_HOURS` = `0`, unset | 0, no note |
| `CLEANER_MAX_UNUSED_AGE_HOURS` = `-1`, `1.5` | 0, one note |
| `CLEANER_KEEP_IMAGES=" alpine:* , ,quay.io/codefresh/* "` | `Patterns{"alpine:*", "quay.io/codefresh/*"}` |
| `CLEAN_DOCKER=true`, `CLEAN_PERIOD_SECONDS=21600`, `IMAGE_RETAIN_PERIOD=14400`, `DISK_USAGE_THRESHOLD=0.8` | exactly one note; it contains `CLEAN_DOCKER`, `CLEAN_PERIOD_SECONDS`, `IMAGE_RETAIN_PERIOD`, `ignored`, and `DISK_USAGE_THRESHOLD=0.8 used: min 20%, target 25%, emergency 10%` |

```go
func TestResolve(t *testing.T) { // totalBytes 16<<30, totalInodes 1_000_000 unless stated
	// defaults → Space {3435973836, 4294967296, 1717986918}; Inodes {200000, 250000, 100000}; InodesActive; no note
	// Space 5GB/8GB/2GB → {5<<30, 8<<30, 2<<30}
	// Space min 20%, target 5GB, emergency 1GB → {3435973836, 5<<30, 1<<30}
	// Space 20%/15%/10% (min ≥ target), 20%/25%/20% (emergency ≥ min), target 20GB (≥ total)
	//       → the default Space triple and one note; Inodes untouched
	// totalInodes 0 → InodesActive false, no note
}

func TestPatterns(t *testing.T) {
	// Patterns{"alpine:*"}.Match("alpine:3.20")                                          true
	// Patterns{"alpine:*"}.Match("docker.io/library/alpine:3.20")                        false
	// Patterns{"*"}.Match("quay.io/codefresh/fs-ops:1.2")                                true  (* crosses "/")
	// Patterns{"quay.io/codefresh/*"}.Match("x", "quay.io/codefresh/pikolo@sha256:ab")   true  (any name)
	// Patterns{"Alpine:*"}.Match("alpine:3.20")                                          false
	// Patterns{"a?c", "a[b]c"}.Match("abc")                                              false (only * is special)
	// Patterns{"a?c"}.Match("a?c")                                                       true
	// Patterns{}.Match("anything")                                                       false
}
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/config/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement the package**

- Timing variables accept `^[1-9][0-9]*$` only. Field ← variable: `CheckInterval` ← `CLEANER_CHECK_INTERVAL_SECONDS`, `IdleRecheckInterval` ← `CLEANER_IDLE_RECHECK_INTERVAL_SECONDS`, `AgeSweepInterval` ← `CLEANER_AGE_SWEEP_INTERVAL_SECONDS`, `StateWriteInterval` ← `CLEANER_STATE_WRITE_INTERVAL_SECONDS`, `EventsRetryInterval` ← `CLEANER_EVENTS_RETRY_INTERVAL_SECONDS`, `DockerTimeout` ← `CLEANER_DOCKER_TIMEOUT_SECONDS`, `ShutdownTimeout` ← `CLEANER_SHUTDOWN_TIMEOUT_SECONDS`. `CLEANER_RESTART_INTERVAL_SECONDS` is read by `run.sh`, not here.
- A level is `N%` (0 < N < 100) or a size parsed by `units.RAMInBytes`. If any of a resource's three values fails to parse, all three fall back to defaults.
- Old thresholds: used only when the matching `*_MIN_FREE` is unset and the value is strictly between 0 and 1. Then min = (1 − v) × 100, target = min + 5, emergency = min / 2, each rounded to 4 decimals; an explicitly set `*_TARGET_FREE` or `*_EMERGENCY_FREE` replaces its derived value.
- `Enabled`: `CLEANER_ENABLED` `false`/`0` → off; `true`/`1` → on; otherwise on, unless `DISABLE_CLEANER_AGENT` is non-empty and `CLEAN_DOCKER` is empty.
- The old-variable note is produced when any of `DISK_USAGE_THRESHOLD`, `INODES_USAGE_THRESHOLD`, `CLEAN_DOCKER`, `DISABLE_CLEANER_AGENT`, `CLEAN_PERIOD_SECONDS`, `CLEAN_PERIOD_BUILDS`, `IMAGE_RETAIN_PERIOD`, `VOLUMES_RETAIN_PERIOD` is set.
- `Resolve`: a percentage becomes `int64(float64(total) * percent / 100)`. A resource is valid when `0 < Emergency < Min < Target < total`; otherwise that resource uses `DefaultLevels()` and adds a note.

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go mod tidy && go test -race ./internal/config/`
Expected: PASS. `go.mod` now lists `github.com/docker/go-units` without `// indirect`.

- [ ] **Step 5: Add `.github/workflows/unit-tests.yaml`**

```yaml
name: Unit tests

on:
  pull_request:

jobs:
  unit-tests:
    runs-on: ubuntu-latest
    permissions:
      contents: read
    defaults:
      run:
        working-directory: cleaner/dind-cleaner
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with:
          go-version-file: cleaner/dind-cleaner/go.mod
          cache-dependency-path: cleaner/dind-cleaner/go.sum
      - run: go vet ./...
      - run: go vet -tags integration ./integration/...
      - run: go test -race ./...
```

- [ ] **Step 6: Verify**

Run: `make test`
Expected: exit 0, `ok  github.com/codefresh-io/dind-cleaner/internal/config`.

---

### Task 4: Disk reading and the effective `daemon.json`

**Files:**
- Create: `cleaner/dind-cleaner/internal/disk/disk.go`
- Create: `cleaner/dind-cleaner/internal/daemonconfig/daemonconfig.go`
- Test: `cleaner/dind-cleaner/internal/disk/disk_test.go`, `cleaner/dind-cleaner/internal/daemonconfig/daemonconfig_test.go`

**Interfaces:**
- Consumes: `config.Thresholds` (Task 3).
- Produces:

```go
package disk
type Stat struct {
	TotalBytes, FreeBytes    int64
	ReservedBytes            int64 // root reserve: (Bfree − Bavail) × Bsize, never negative
	TotalInodes, FreeInodes  int64
}
func Read(path string) (Stat, error) // syscall.Statfs; see Free space basis

package daemonconfig
func Generate(input []byte, th config.Thresholds, totalBytes, reservedBytes int64) (output []byte, customGC bool, err error)
```

- [ ] **Step 1: Write the failing tests**

```go
func TestRead(t *testing.T) {
	// s, err := Read(t.TempDir()): err == nil; s.TotalBytes > 0; 0 <= s.FreeBytes <= s.TotalBytes;
	//   s.ReservedBytes >= 0; s.FreeBytes + s.ReservedBytes <= s.TotalBytes
	// _, err = Read(filepath.Join(t.TempDir(), "missing")): err != nil
}

var th = config.Thresholds{Space: config.Triple{Min: 200, Target: 250, Emergency: 100}}

func TestGenerateAddsBackstop(t *testing.T) {
	in := `{"hosts":["unix:///var/run/docker.sock"],"builder":{"entitlements":{"network-host":true}}}`
	out, custom, err := Generate([]byte(in), th, 1000, 30)
	// err == nil; !custom; out decodes to a JSON object where
	//   hosts and builder.entitlements equal the input's
	//   builder.gc == {"enabled":true,"policy":[{"all":true,"minFreeSpace":"80","maxUsedSpace":"1000"}]}
	// with reservedBytes 0 → minFreeSpace "50"
}
func TestGenerateEmptyObject(t *testing.T) { /* `{}` → builder.gc as above, !custom */ }
func TestGenerateKeepsCustomerGC(t *testing.T) {
	// for `{"builder":{"gc":{"enabled":false}}}`, `{"Builder":{"GC":{}}}`, `{"builder":{"Gc":{"policy":[]}}}`:
	//   custom == true and bytes.Equal(out, in)
}
func TestGenerateRejectsBadInput(t *testing.T) {
	// `{"hosts":`, `[]`, `{"builder":[]}` → err != nil
}
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/disk/ ./internal/daemonconfig/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement both packages**

`Generate` decodes the top level into `map[string]json.RawMessage` so every other key keeps its value. The `builder` key and the `gc` key inside it are matched with `strings.EqualFold`, because `dockerd` decodes them case-insensitively. `minFreeSpace` is `th.Space.Emergency / 2 + reservedBytes` and `maxUsedSpace` is `totalBytes`, both as decimal strings of bytes. The reserve is added because BuildKit counts the root reserve as free space, while the thresholds are on the `df` basis.

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/disk/ ./internal/daemonconfig/`
Expected: PASS.

---

### Task 5: Inventory types and the usage log

**Files:**
- Create: `cleaner/dind-cleaner/internal/inventory/inventory.go`
- Create: `cleaner/dind-cleaner/internal/usage/usage.go`
- Test: `cleaner/dind-cleaner/internal/usage/usage_test.go`

**Interfaces:**
- Produces:

```go
package inventory
type Image struct {
	ID      string
	Tags    []string // without "<none>" placeholders
	Digests []string // without "<none>" placeholders
	Created time.Time
	Labels  map[string]string
}
type Volume struct {
	Name      string
	Created   time.Time
	Anonymous bool // carries the label com.docker.volume.anonymous
}
type CacheRecord struct {
	ID       string
	Type     string // BuildKit record type; a prune without "all" skips "internal" and "frontend"
	Size     int64
	Created  time.Time
	LastUsed time.Time // creation time when Docker reports no last use
	InUse    bool
	Shared   bool
}
type Container struct {
	ID, ImageID string
	State       string // "created", "running", "exited", ...
	Created     time.Time
	Volumes     []string // names of mounts of type volume
}
type Snapshot struct {
	Images     []Image
	Volumes    []Volume
	BuildCache []CacheRecord
	Containers []Container
}

package usage
type Log struct{ /* mutex, maps, dirty flag */ } // safe for concurrent use
type View struct{ Images, Volumes map[string]time.Time } // image ID → last use, volume name → last use
type Meta struct {
	Found    bool
	PodStart time.Time     // start time of the pod that last wrote the file
	Age      time.Duration // now − file modification time
}
func New() *Log
func Load(path string, now time.Time) (*Log, Meta, error) // never returns a nil Log
func (l *Log) Save(path string, podStart time.Time) error
func (l *Log) TouchImage(id string, at time.Time)
func (l *Log) TouchVolume(name string, at time.Time)
func (l *Log) DropImage(id string)
func (l *Log) DropVolume(name string)
func (l *Log) Reconcile(s inventory.Snapshot, unknownAt time.Time)
func (l *Log) View() View // a copy
func (l *Log) Dirty() bool
```

State file: `{"version":1,"podStart":"<RFC3339Nano>","images":{"<id>":"<RFC3339Nano>"},"volumes":{"<name>":"<RFC3339Nano>"}}`.

- [ ] **Step 1: Write the failing tests**

```go
func TestTouchKeepsNewest(t *testing.T) {
	// TouchImage("a", t2); TouchImage("a", t1) with t1 < t2 → View().Images["a"] == t2; same for volumes
}
func TestDrop(t *testing.T) { /* after DropImage("a") and DropVolume("v") neither is in View() */ }
func TestReconcile(t *testing.T) {
	// log: images a@t1, gone@t1; volume oldv@t1
	// snapshot: images a, b; volumes v
	// Reconcile(snapshot, u) → Images == {a: t1, b: u}; Volumes == {v: u}; Dirty()
}
func TestSaveLoadRoundTrip(t *testing.T) {
	// path := <tmp>/cleaner/state.json, directory "cleaner" absent before Save
	// Save(path, p) → nil; !Dirty(); the directory holds exactly one file, state.json
	// Load(path, now) → same View; Meta{Found: true, PodStart: p}; Meta.Age >= 0; err == nil
}
func TestLoadMissing(t *testing.T) { /* empty Log, Meta{Found: false}, err == nil */ }
func TestLoadUnusable(t *testing.T) {
	// contents ``, `{`, `[]`, `{"version":2,"images":{}}` → err != nil, Log non-nil and empty
}
func TestSaveFailureKeepsDirty(t *testing.T) {
	// path whose parent is a regular file → Save returns an error and Dirty() stays true
}
func TestConcurrentUse(t *testing.T) { /* goroutines calling TouchImage, View and Save together pass under -race */ }
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/usage/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement**

`Save` writes a temp file in the target directory, syncs it, renames it over the target, and removes the temp file on any failure. `Reconcile` drops entries for images and volumes absent from the snapshot and gives `unknownAt` to those present without an entry.

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/usage/ ./internal/inventory/`
Expected: PASS.

---

### Task 6: Eviction policy

The pure function the spec asks for: state, inventory, free space and configuration in; decisions out.

**Files:**
- Create: `cleaner/dind-cleaner/internal/policy/policy.go`, `pressure.go`
- Test: `cleaner/dind-cleaner/internal/policy/policy_test.go`, `pressure_test.go`

**Interfaces:**
- Consumes: `inventory`, `usage.View`, `config.Patterns`, `config.Thresholds`, `disk.Stat`.
- Produces:

```go
type Kind string
const (
	Image      Kind = "image"
	Volume     Kind = "volume"
	BuildCache Kind = "build-cache"
	Container  Kind = "container"
)
type Input struct {
	Snapshot    inventory.Snapshot
	Usage       usage.View
	PodStart    time.Time
	KeepImages  config.Patterns
	KeepVolumes config.Patterns
}
type Candidate struct {
	Kind     Kind
	ID       string    // image ID, volume name or container ID; empty for build cache
	Tags     []string  // images only
	LastUsed time.Time // build cache: the oldest record in the batch; containers: creation time
	Until    time.Time // build cache only: prune records last used before this
	All      bool      // build cache only: include shared and internal records
}
func (c Candidate) Key() string // "<kind>:<id>"; for build cache "build-cache:<All>:<Until as RFC3339Nano>", so skipping one batch does not skip the others

func Tier1(in Input) []Candidate
func Tier2(in Input, now time.Time) [3][]Candidate // the spec's three emergency steps, in order
func Expired(in Input, now time.Time, maxAge time.Duration) []Candidate
func PruneBound(records []inventory.CacheRecord, shortBytes int64) int64 // 0 = no bound

type Counts struct{ ImagesInUse, VolumesInUse, BuildCacheInUse, Containers, Pinned, ThisBuild int }
func Protected(in Input) Counts

type Pressure struct {
	BelowMin, BelowEmergency      bool
	MetTarget, MetEmergencyTarget bool
	ShortBytes                    int64 // bytes missing to the normal target, 0 if none
	ShortBytesEmergency           int64 // bytes missing to the emergency target
}
func Assess(s disk.Stat, th config.Thresholds) Pressure
```

Rules the bodies must follow:

- **In use:** an image whose ID is the `ImageID` of any container in any state; a volume named in any container's `Volumes`; a cache record with `InUse`.
- **Pinned:** `KeepImages.Match(tags and digests...)`; `KeepVolumes.Match(name)`.
- **Before this build:** the usage time is before `PodStart`. An image or volume with no usage entry counts as this build. A cache record's time is its `LastUsed`.
- **Order:** last use ascending, then `Created` ascending, then ID.
- **Tier 1:** unreferenced anonymous volumes from before this build come first. Then, in order: images and named volumes from before this build that are not in use and not pinned, and cache records from before this build with `!InUse`, `!Shared` and `Type` neither `internal` nor `frontend`. Consecutive cache records collapse into one candidate whose `Until` is the time of the next image or volume in the queue, or `PodStart` if none follows.
- **Tier 2, step 1:** this build's images with no container, not pinned, with at least one digest; this build's unreferenced anonymous volumes; every cache record with `!InUse`, collapsed the same way with `All: true` and `Until` = the next image or volume's time, or `now` if none follows.
- **Tier 2, step 2:** containers in state `exited`, oldest `Created` first.
- **Tier 2, step 3:** this build's images with no container, not pinned, with no digest.
- **Expired:** the tier-1 images and volumes last used before `now − maxAge`, plus one build-cache candidate when any tier-1-eligible record is that old. Its `Until` is the earlier of `now − maxAge` and `PodStart`, so a pod that has run longer than `maxAge` never prunes this build's records.
- **PruneBound:** `sum(Size of records with !Shared) − shortBytes`; 0 when `shortBytes <= 0` or the result is below 1.
- **Assess:** emergency target = `Emergency + (Target − Min)`. Inodes are ignored when `!InodesActive`.
- **Protected:** `Pinned` counts pinned images and volumes that are not in use; `ThisBuild` counts images and volumes of this build that are neither in use nor pinned; `Containers` counts all containers.

- [ ] **Step 1: Write the failing tests**

`T0` is the pod start. `at(m)` is `T0` plus m minutes. `img(id, tags...)`, `vol(name)`, `anon(name)`, `rec(id)`, `ctr(id, imageID, state, vols...)` build items; usage times are given per row. `keys(q)` renders candidates as `image:A`, `volume:V`, `container:E`, and `build-cache<until minute or T0 or now>`.

```go
func TestTier1(t *testing.T) {
	// one queue across kinds:
	//   images A@-50, B@-10; volume V@-30; records r1@-40, r2@-35, r3@-20
	//   → [image:A, build-cache<-30>, volume:V, build-cache<-10>, image:B]
	// trailing cache batch: image A@-50; record r@-5 → [image:A, build-cache<T0>]
	// this build is skipped: image C@+1, volume W@+2, record r@+3 → []
	// in use is skipped: image A@-50 with a container in state "created", then "exited", then "running" → []
	//                    volume V@-30 named by a container → []; record r@-40 with InUse → []
	// pinned is skipped: KeepImages {"quay.io/codefresh/*"} with A tagged quay.io/codefresh/fs-ops:1 → []
	//                    KeepVolumes {"cache-*"} with volume cache-go → []
	// cache exclusions: records with Shared, Type "internal", Type "frontend" → []
	// anonymous first: image A@-50; anonymous unreferenced volume X@-5 → [volume:X, image:A]
	// tie-break: images A and B both @-30, B created earlier → [image:B, image:A]
	// no usage entry: image N absent from Usage → []
}

func TestTier2(t *testing.T) { // now = at(+30)
	// step 1: image P@+5 with a digest; anonymous unreferenced volume X@+8;
	//         records r1@-40 Shared, r2@+6 Type "internal", r3@+20
	//   → [0] == [build-cache<+5, All>, image:P, build-cache<+8, All>, volume:X, build-cache<now, All>]
	// step 2: containers E1 exited created@+2, E2 exited created@+1, C created, R running → [1] == [container:E2, container:E1]
	// step 3: image L@+5 with no digest → [2] == [image:L]; [0] has no image
	// held image: image H@+5 with a digest, held by exited E → H is in neither [0] nor [2]
	// never: named volume W@+2 unreferenced → in no step; pinned image → in no step; before-build image A@-50 → in no step
}

func TestExpired(t *testing.T) { // now = at(0), maxAge = 72h
	// image A last used 80h ago, image B 10h ago, record r 100h ago
	//   → [build-cache<now-72h>, image:A] with All == false
	// pinned, in-use and this-build items are never returned
	// now = T0 + 100h with one before-build record 200h old → the build-cache candidate has Until == T0, not now − 72h
}

func TestPruneBound(t *testing.T) {
	// sizes 100, 200, 300 unshared and 500 shared: short 150 → 450; short 0 → 0; short 600 → 0; short 700 → 0
}

func TestAssess(t *testing.T) { // Space {Min: 200, Target: 250, Emergency: 100}, InodesActive false, total 1000
	// free 300 → no flag below; MetTarget; ShortBytes 0
	// free 220 → !BelowMin; !MetTarget; ShortBytes 30
	// free 150 → BelowMin; !BelowEmergency; ShortBytes 100; MetEmergencyTarget
	// free 90  → BelowEmergency; ShortBytesEmergency 60; !MetEmergencyTarget
	// InodesActive with Inodes {200, 250, 100}: free bytes 300, free inodes 150 → BelowMin, !MetTarget, ShortBytes 0
	// InodesActive false with free inodes 0 → no flag below
}

func TestProtected(t *testing.T) {
	// one image held by a container, one volume mounted, one record InUse, one pinned image,
	// one this-build image, two containers → Counts{1, 1, 1, 2, 1, 1}
}
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/policy/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement `policy.go` and `pressure.go`** following the rules above.

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/policy/`
Expected: PASS.

---

### Task 7: Reporting interface

The single place stage 2 attaches to.

**Files:**
- Create: `cleaner/dind-cleaner/internal/report/report.go`
- Test: `cleaner/dind-cleaner/internal/report/report_test.go`

**Interfaces:**
- Consumes: `disk.Stat`.
- Produces:

```go
type Reason string
const (
	BelowMinFree Reason = "below-min-free"
	Emergency    Reason = "emergency"
	AgeLimit     Reason = "age-limit"
	Leftover     Reason = "leftover"
)
type StartSummary struct {
	Disk                              disk.Stat
	Images, Volumes, BuildCacheRecords int
	BuildCacheBytes                   int64
	StateFound                        bool
	StateAge                          time.Duration
}
type Eviction struct {
	Kind, ID                          string
	Tags                              []string
	LastUsed                          time.Time
	Tier                              int
	Reason                            Reason
	FreedBytes, FreeBefore, FreeAfter int64
	DryRun                            bool
}
type NothingLeft struct {
	Disk                                                                  disk.Stat
	ImagesInUse, VolumesInUse, BuildCacheInUse, Containers, Pinned, ThisBuild int
}
type Totals struct {
	Count      int
	FreedBytes int64
}
type EndSummary struct {
	Tiers     map[int]Totals // keys 0, 1, 2
	FreeBytes int64
}
type Reporter interface {
	Started(StartSummary)
	Evicted(Eviction)
	NothingLeft(NothingLeft)
	Finished(EndSummary)
}
func NewLog(l *slog.Logger) Reporter
```

- [ ] **Step 1: Write the failing test**

The test logger is `slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: dropTime}))`. Each call must produce exactly this line.

```
Evicted(Eviction{Kind: "image", ID: "sha256:abc", Tags: []string{"a:1", "b:2"},
        LastUsed: 2026-11-27T10:00:00Z, Tier: 1, Reason: BelowMinFree,
        FreedBytes: 1048576, FreeBefore: 100, FreeAfter: 1048676})
level=INFO msg=evicted kind=image id=sha256:abc tags=a:1,b:2 last_used=2026-11-27T10:00:00Z tier=1 reason=below-min-free freed_bytes_approx=1048576 free_before_bytes=100 free_after_bytes=1048676

the same with DryRun: true
level=INFO msg="would evict" kind=image id=sha256:abc tags=a:1,b:2 last_used=2026-11-27T10:00:00Z tier=1 reason=below-min-free freed_bytes_approx=1048576 free_before_bytes=100 free_after_bytes=1048676

Started(StartSummary{Disk: disk.Stat{TotalBytes: 1000, FreeBytes: 400, TotalInodes: 50, FreeInodes: 20},
        Images: 3, Volumes: 2, BuildCacheRecords: 7, BuildCacheBytes: 123, StateFound: true, StateAge: 90 * time.Second})
level=INFO msg="cleaner started" free_bytes=400 total_bytes=1000 free_inodes=20 total_inodes=50 images=3 volumes=2 build_cache_records=7 build_cache_bytes=123 state_found=true state_age_seconds=90

NothingLeft(NothingLeft{Disk: disk.Stat{FreeBytes: 150}, ImagesInUse: 1, VolumesInUse: 2, BuildCacheInUse: 3, Containers: 4, Pinned: 5, ThisBuild: 6})
level=INFO msg="nothing left to evict" free_bytes=150 images_in_use=1 volumes_in_use=2 build_cache_in_use=3 containers=4 pinned=5 this_build=6

Finished(EndSummary{Tiers: map[int]Totals{1: {Count: 2, FreedBytes: 300}}, FreeBytes: 500})
level=INFO msg="cleaner finished" tier0_evictions=0 tier0_freed_bytes_approx=0 tier1_evictions=2 tier1_freed_bytes_approx=300 tier2_evictions=0 tier2_freed_bytes_approx=0 free_bytes=500
```

`last_used` is `LastUsed.UTC().Format(time.RFC3339Nano)`; `tags` is the tags joined with commas.

- [ ] **Step 2: Run to see it fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/report/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement `NewLog`.**

- [ ] **Step 4: Run to see it pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/report/`
Expected: PASS.

---

### Task 8: Docker adapter

**Files:**
- Create: `cleaner/dind-cleaner/internal/docker/docker.go`, `convert.go`
- Test: `cleaner/dind-cleaner/internal/docker/convert_test.go`, `docker_test.go`

**Interfaces:**
- Consumes: `inventory`.
- Produces:

```go
type API interface {
	Snapshot(ctx context.Context) (inventory.Snapshot, error)
	ContainerImage(ctx context.Context, containerID string) (string, error) // image ID
	ImageID(ctx context.Context, ref string) (string, error)
	ImagesByLabel(ctx context.Context, label string) ([]inventory.Image, error)
	RemoveImage(ctx context.Context, id string) error
	RemoveVolume(ctx context.Context, name string) error
	RemoveContainer(ctx context.Context, id string, force, removeVolumes bool) error // removeVolumes also removes the container's anonymous volumes
	PruneBuildCache(ctx context.Context, o PruneOptions) (deleted int, err error)
	PruneNetworks(ctx context.Context) error
}
type PruneOptions struct {
	Until        time.Time
	All          bool
	MaxUsedBytes int64 // 0 = no bound
}
type Event struct {
	Type, Action string
	ID           string // actor ID
	Image        string // container events: the "image" attribute
	Time         time.Time
}
type Client struct{ /* *client.Client, timeout */ } // implements API
func NewClient(timeout time.Duration, opts ...client.Opt) (*Client, error) // client.New(client.FromEnv, opts...)
func (c *Client) Events(ctx context.Context, since time.Time) (<-chan Event, <-chan error)
func IsNotFound(err error) bool // errdefs.IsNotFound
```

Docker calls, all from `github.com/moby/moby/client`:

| Method | Call |
|---|---|
| `Snapshot` | `ImageList(ImageListOptions{})`, `VolumeList(VolumeListOptions{})`, `ContainerList(ContainerListOptions{All: true})`, `DiskUsage(DiskUsageOptions{BuildCache: true, Verbose: true})` |
| `ContainerImage` | `ContainerInspect(id, ContainerInspectOptions{})` → `.Container.Image` |
| `ImageID` | `ImageInspect(ref)` → `.ID` |
| `ImagesByLabel` | `ImageList(ImageListOptions{Filters: Filters{}.Add("label", label)})` |
| `RemoveImage` | `ImageRemove(id, ImageRemoveOptions{Force: true, PruneChildren: true})` |
| `RemoveVolume` | `VolumeRemove(name, VolumeRemoveOptions{})` |
| `RemoveContainer` | `ContainerRemove(id, ContainerRemoveOptions{RemoveVolumes: removeVolumes, Force: force})` |
| `PruneBuildCache` | `BuildCachePrune(BuildCachePruneOptions{All: o.All, MaxUsedSpace: o.MaxUsedBytes, Filters: Filters{}.Add("until", stamp(o.Until))})` → `len(Report.CachesDeleted)` |
| `PruneNetworks` | `NetworkPrune(NetworkPruneOptions{})` |
| `Events` | `Events(EventsListOptions{Since: stamp(since), Filters: Filters{}.Add("type", "container", "image", "volume")})` |

Every `API` method runs under `context.WithTimeout(ctx, timeout)`. `Events` does not; it lives as long as its context.

- [ ] **Step 1: Write the failing tests**

```go
func TestConvert(t *testing.T) {
	// toImage(image.Summary{ID: "sha256:a", RepoTags: []string{"<none>:<none>", "a:1"},
	//         RepoDigests: []string{"<none>@<none>"}, Created: 1700000000})
	//   → Tags ["a:1"]; len(Digests) == 0; Created == time.Unix(1700000000, 0)
	// toVolume(volume.Volume{Name: "v", CreatedAt: "2026-11-27T10:00:00Z",
	//          Labels: map[string]string{"com.docker.volume.anonymous": ""}})
	//   → Anonymous; Created == 2026-11-27T10:00:00Z.   CreatedAt "garbage" → Created.IsZero(), no panic
	// toContainer(container.Summary{ID: "c", ImageID: "sha256:a", State: container.StateExited, Created: 1700000000,
	//             Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: "v"}, {Type: mount.TypeBind, Source: "/x"}}})
	//   → State "exited"; Volumes ["v"]
	// toCacheRecord(build.CacheRecord{ID: "r", Type: "regular", Size: 5, CreatedAt: c, LastUsedAt: nil}) → LastUsed == c
	// toCacheRecord with LastUsedAt: &u → LastUsed == u
	// toEvent(events.Message{Type: events.ContainerEventType, Action: events.ActionCreate,
	//         Actor: events.Actor{ID: "c1", Attributes: map[string]string{"image": "alpine:3.20"}},
	//         TimeNano: 1700000000123456789})
	//   → Event{"container", "create", "c1", "alpine:3.20", time.Unix(0, 1700000000123456789)}
	// stamp(time.Unix(1700000000, 5)) == "1700000000.000000005"
}

func TestClientAppliesTimeout(t *testing.T) {
	// httptest server: paths ending in "/_ping" answer 200 with header "Api-Version: 1.52";
	// every other request blocks until its context is done.
	// c, _ := NewClient(50*time.Millisecond, client.WithHost("tcp://"+listenerAddr))
	// _, err := c.Snapshot(context.Background())
	// errors.Is(err, context.DeadlineExceeded); the call returned in under 2s
}
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/docker/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement the adapter and converters.**

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/docker/`
Expected: PASS.

---

### Task 9: Event tracker

**Files:**
- Create: `cleaner/dind-cleaner/internal/tracker/tracker.go`
- Test: `cleaner/dind-cleaner/internal/tracker/tracker_test.go`

**Interfaces:**
- Consumes: `docker.Event`, `docker.IsNotFound`, `usage.Log`.
- Produces:

```go
type Resolver interface {
	ContainerImage(ctx context.Context, containerID string) (string, error)
	ImageID(ctx context.Context, ref string) (string, error)
}
type Source interface {
	Events(ctx context.Context, since time.Time) (<-chan docker.Event, <-chan error)
}
// Apply records one event in the log. wake is true when the event may have created
// eviction candidates: container "die" or "destroy".
func Apply(ctx context.Context, l *usage.Log, r Resolver, ev docker.Event) (wake bool, err error)
// Run consumes events until ctx is done, reconnecting after errors.
func Run(ctx context.Context, src Source, l *usage.Log, r Resolver, wake func(), since time.Time, retry time.Duration, logger *slog.Logger)
```

- [ ] **Step 1: Write the failing tests**

```go
func TestApply(t *testing.T) { // fake Resolver: ContainerImage("c1") = "sha256:img"; ImageID("alpine:3.20") = "sha256:alp"
	// container create c1 @t  → Images["sha256:img"] == t;  the same for container start
	// image pull, tag, load, import, push, save with ID "alpine:3.20" @t → Images["sha256:alp"] == t
	// image tag with ID "sha256:xyz" @t → Images["sha256:xyz"] == t and ImageID was not called
	// volume create, mount, unmount with ID "v" @t → Volumes["v"] == t
	// image delete "sha256:img" → entry dropped;  volume destroy "v" → entry dropped
	// container die c1, container destroy c1 → wake == true, log unchanged
	// image untag, container attach, network connect → wake == false, log unchanged, err == nil
}
func TestApplyContainerGoneFallsBackToImageName(t *testing.T) {
	// ContainerImage("c2") returns a not-found error; event container create c2 with Image "alpine:3.20" @t
	//   → Images["sha256:alp"] == t; err == nil
	// ContainerImage and ImageID both fail → err != nil, log unchanged
}
func TestRunReconnectsFromLastEvent(t *testing.T) {
	// fake Source: 1st Events call (since == s0) yields one event @t1 then an error;
	//              2nd call must receive since == t1; it yields one event @t2 and then blocks
	// Run with retry = 10ms → both events applied; Events called exactly twice with since s0 then t1;
	// Run returns after ctx is cancelled
}
func TestRunCallsWake(t *testing.T) { /* a container die event makes Run call wake() once */ }
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/tracker/`
Expected: FAIL, undefined symbols.

- [ ] **Step 3: Implement**

For image events, an actor ID starting with `sha256:` is used as is; anything else goes through `ImageID`. `Run` logs an `Apply` error and carries on; it sleeps `retry` only after a stream error.

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/tracker/`
Expected: PASS.

---

### Task 10: Manager: eviction passes and the idle rule

**Files:**
- Create: `cleaner/dind-cleaner/internal/manager/manager.go`, `pass.go`
- Test: `cleaner/dind-cleaner/internal/manager/fake_test.go`, `pass_test.go`

**Interfaces:**
- Consumes: `docker.API`, `policy`, `usage.Log`, `report.Reporter`, `config.Config`, `config.Thresholds`, `disk.Stat`.
- Produces:

```go
type Deps struct {
	Docker   docker.API
	Disk     func() (disk.Stat, error)
	Usage    *usage.Log
	Reporter report.Reporter
	Logger   *slog.Logger
	Now      func() time.Time
}
type Options struct {
	Config     config.Config
	Thresholds config.Thresholds
	PodStart   time.Time
	StatDir    string // the old cleaner's files live here
	StatePath  string // <StatDir>/cleaner/state.json
}
func New(o Options, d Deps) *Manager
func (m *Manager) Tick(ctx context.Context) // one loop iteration; called every Config.CheckInterval
func (m *Manager) Wake()                    // an event may have created candidates
func (m *Manager) Stop()                    // passes and sweeps return before their next removal
```

A pass, in `pass.go`:

```
pass(ctx):
  skipped = {}; tier2 = false; start = Now()   (one time for the whole pass: candidate keys must not change between iterations)
  loop:
    if stopped or ctx done            → return stopped
    stat = Disk(); p = Assess(stat, thresholds)
    if !tier2 and p.MetTarget         → return met
    if tier2 and p.MetEmergencyTarget → return met
    snap = Docker.Snapshot(ctx)       (error: log it, return failed)
    Usage.Reconcile(snap, Now())
    c = first of Tier1(input) whose Key is not in skipped
    if none:
      if !tier2: if !p.BelowEmergency → return exhausted; tier2 = true
      c = first candidate not in skipped across Tier2(input, start)[0], [1], [2]
      if none → return exhausted
    evict(c)        tier 1 with reason BelowMinFree, or tier 2 with reason Emergency

evict(c):
  before = Disk().FreeBytes
  dry run: report the eviction with DryRun; skipped += c.Key(); return
  image → RemoveImage; volume → RemoveVolume
  container → RemoveContainer(force = false, removeVolumes = !KeepVolumes.Match(the container's Volumes...))
  build cache → PruneBuildCache{Until: c.Until, All: c.All,
                MaxUsedBytes: PruneBound(snap.BuildCache, p.ShortBytes, or p.ShortBytesEmergency in tier 2)}
  on error, or a prune that deleted nothing: log it; skipped += c.Key(); return
  after = Disk().FreeBytes
  report Evicted{FreedBytes: after − before, FreeBefore: before, FreeAfter: after, ...}; add to the tier's totals
  drop the image or volume from Usage
```

Re-reading the snapshot on every iteration is what returns the pass to step 1 after a container removal and what excludes anything the running build has just started using.

A container is removed together with its anonymous volumes, unless one of the volumes it mounts is pinned by `KeepVolumes`. Then it is removed without its volumes, because pinned items are never evicted; any unpinned anonymous volume it leaves behind becomes an ordinary candidate.

`Tick`, in this task: read the disk (on error log and return); if `!BelowMin`, leave idle and return; otherwise run a pass unless idle says wait. Outcomes: `met` leaves idle. `exhausted` enters idle, reports `NothingLeft` (the current disk stat and `policy.Protected` of the pass's last input) only on entering, and records the time and whether space was below emergency. `failed` and `stopped` change nothing. While idle a pass runs only when `Wake()` was called since the last pass, or space is below emergency and was not at the last pass, or `Config.IdleRecheckInterval` has passed since the last pass. Any `Tick` that sees space at or above emergency clears the "was below emergency" memory, so a later drop below emergency counts as a new crossing.

- [ ] **Step 1: Write the fakes in `fake_test.go`**

```go
type fakeDocker struct {
	snap      inventory.Snapshot
	fail      map[string]error // candidate key → error from its removal
	freed     map[string]int64 // candidate key → bytes the fake disk gains
	snapErr   error
	pruneNoop bool             // PruneBuildCache deletes nothing and returns 0, nil
	calls     []string         // "snapshot", "rm-image:A", "rm-volume:V", "rm-container:E force=false" (plus " keep-volumes" when removeVolumes is false),
	                           // "prune until=<RFC3339Nano> all=<bool> max=<n>", "prune-networks", "images-by-label:<label>"
	onRemove  func()           // called at the start of every removal
	disk      *fakeDisk
}
type fakeDisk struct{ stat disk.Stat }
type recorder struct { // implements report.Reporter
	started     []report.StartSummary
	evicted     []report.Eviction
	nothingLeft []report.NothingLeft
	finished    []report.EndSummary
}
type clock struct{ t time.Time }
func newManager(t *testing.T, mutate func(*Options)) (*Manager, *fakeDocker, *recorder, *clock)
```

A successful removal deletes the item from `snap` and adds `freed[key]` to the fake disk. A prune deletes records last used before `Until` and returns how many. Defaults in `newManager`: `Thresholds{Space: {Min: 200, Target: 250, Emergency: 100}}`, disk total 1000, pod start `T0`, clock at `T0 + 1m`, `IdleRecheckInterval` 30s, `StatDir` a temp directory.

- [ ] **Step 2: Write the failing tests in `pass_test.go`**

`removals(f)` is `f.calls` without `"snapshot"`.

```go
func TestPassEvictsOldestUntilTarget(t *testing.T) {
	// free 150; images A@-50, B@-40, C@-30, each freeing 60
	// Tick → removals == ["rm-image:A", "rm-image:B"]
	// evicted[0] == {Kind: "image", ID: "A", Tier: 1, Reason: BelowMinFree, FreedBytes: 60, FreeBefore: 150, FreeAfter: 210}
	// len(nothingLeft) == 0
}
func TestPassSkipsFailedRemoval(t *testing.T) {
	// free 150; A@-50 fails; B@-40 and C@-30 free 60 each
	// Tick → removals == ["rm-image:A", "rm-image:B", "rm-image:C"]; len(evicted) == 2
}
func TestIdleAfterFailedRemovals(t *testing.T) {
	// free 150; A@-50 and B@-40 both fail
	// Tick, then 29 more Ticks one second apart → A and B were each attempted once; len(nothingLeft) == 1
}
func TestPassBoundsBuildCachePrune(t *testing.T) {
	// free 150; records r1@-40 size 300, r2@-35 size 300; image B@-10
	// first removal == "prune until=<at(-10)> all=false max=500"   (600 − ShortBytes 100); evicted[0].Kind == "build-cache"
	// with f.pruneNoop: removals == ["prune until=<at(-10)> all=false max=500", "rm-image:B"]; evicted has only B
}
func TestTier2UnlocksOnlyBelowEmergency(t *testing.T) {
	// no tier-1 candidates; this-build image P@+0.5 with a digest, freeing 80
	// free 150 → Tick removes nothing; len(nothingLeft) == 1
	// free 90  → next Tick: removals == ["rm-image:P"]; evicted[0].Tier == 2, Reason == Emergency; FreeAfter == 170 >= 150
}
func TestTier2ContainerThenHeldImage(t *testing.T) {
	// free 90; exited container E holding image H (digest, this build); image L (no digest, this build)
	// E frees 10, H frees 60, L frees 100
	// Tick → removals == ["rm-container:E force=false", "rm-image:H"]; L is still in the snapshot
}
func TestContainerWithPinnedVolumeKeepsVolumes(t *testing.T) {
	// free 90; KeepVolumes {"keep-*"}; exited container E mounting volume keep-data, freeing 80
	// Tick → removals == ["rm-container:E force=false keep-volumes"]
	// without KeepVolumes the same setup gives ["rm-container:E force=false"]
}
func TestDryRunRemovesNothing(t *testing.T) {
	// Config.DryRun; free 150; images A@-50, B@-40
	// Tick → len(removals) == 0; evicted has A then B, both DryRun; len(nothingLeft) == 1
	// 29 more Ticks → len(evicted) still 2
}
func TestStopEndsPassAfterCurrentRemoval(t *testing.T) {
	// free 100; images A, B, C each freeing 10; f.onRemove = m.Stop
	// Tick → removals == ["rm-image:A"]
}
func TestIdleDoesNotLoop(t *testing.T) {
	// free 150; image U@+0.5 held by a running container; nothing evictable. 100 Ticks one second apart
	// → "snapshot" appears 4 times in calls (at 0s, 30s, 60s, 90s); len(nothingLeft) == 1
	// nothingLeft[0].Disk.FreeBytes == 150; ImagesInUse == 1; Containers == 1
}
func TestIdleWakesOnEvent(t *testing.T) {
	// idle as above; at 5s add image A@-50 and call m.Wake() → the Tick at 6s removes A
}
func TestIdleWakesOnceOnEmergencyCrossing(t *testing.T) {
	// idle at free 150; at 5s free becomes 90 → the Tick at 6s takes a snapshot; Ticks at 7s..29s take none
}
func TestIdleWakesAgainAfterEmergencyRecovers(t *testing.T) {
	// idle entered at free 90 (below emergency); free rises to 150 for one Tick, then falls to 90
	// → the next Tick takes a snapshot although the recheck interval has not passed
}
func TestNoOpPruneDoesNotBlockOtherBuildCache(t *testing.T) {
	// free 90; f.pruneNoop for the tier-1 batch only; record r1@-40 (before this build), record r2@+0.5 Shared (this build)
	// Tick → calls contain a tier-1 prune (all=false) and, after it, a tier-2 prune with all=true
}
func TestPassTerminatesWithAdvancingClock(t *testing.T) {
	// the clock advances 1s on every Now() call; free 90; f.pruneNoop; record r@+0.5 Shared (this build); nothing else evictable
	// Tick returns; calls contain exactly one prune with all=true; len(nothingLeft) == 1
}
func TestLeavingIdleReportsAgain(t *testing.T) {
	// idle; free rises to 300 for one Tick; free falls to 150 → len(nothingLeft) == 2
}
func TestTickSurvivesDockerError(t *testing.T) {
	// free 150; snapErr set → Tick returns; no removal; len(nothingLeft) == 0
	// clear snapErr, add image A@-50 → the next Tick removes A
}
func TestTickSurvivesDiskError(t *testing.T) { /* Disk returns an error → no Docker call; the next Tick works */ }
```

- [ ] **Step 3: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/manager/`
Expected: FAIL, undefined symbols.

- [ ] **Step 4: Implement `manager.go` and `pass.go`.**

- [ ] **Step 5: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/manager/`
Expected: PASS.

---

### Task 11: Manager: startup, age sweep, state writes and shutdown

**Files:**
- Create: `cleaner/dind-cleaner/internal/manager/startup.go`, `shutdown.go`, `sweep.go`
- Modify: `cleaner/dind-cleaner/internal/manager/manager.go` (`Tick` gains the sweep and the state write)
- Test: `cleaner/dind-cleaner/internal/manager/lifecycle_test.go`

**Interfaces:**
- Consumes: Task 10's `Manager`, fakes and `evict`.
- Produces:

```go
func (m *Manager) Startup(ctx context.Context, meta usage.Meta) error // the spec's startup routine, steps 1 to 5
func (m *Manager) Shutdown(ctx context.Context)                       // the spec's shutdown routine; ctx carries the deadline
```

Behaviour:

- **Startup.** (1) Snapshot, then `Reconcile` with `Now()` when `meta.Found && meta.PodStart.Equal(PodStart)` (a restart in the same pod), otherwise with `PodStart − 1s`. (2) Remove containers created before `PodStart`, forced, reported as tier 0 with reason `Leftover`. (3) Delete from `StatDir`: `events/`, `last_cleaned_ts`, `last_cleaned_pod`, `last_pruned_ts`, `last_pruned_pod` and every `cleaner_agent_actions_*`. (4) Run the age sweep if `Config.MaxUnusedAge > 0`. (5) Report `Started` from a fresh snapshot. A snapshot error in step 1 is returned; later errors are logged.
- **Age sweep.** Same loop shape as a pass, with one `now` taken at the start of the sweep and used for every `policy.Expired` call, so candidate keys stay stable: re-read the snapshot before every removal, take the first `policy.Expired` candidate not yet skipped, evict it as tier 1 with reason `AgeLimit`; a build-cache candidate is pruned without a bound. It runs in `Startup` and then from `Tick` whenever `Config.AgeSweepInterval` has passed since the last one, whatever the free space.
- **Containers and pinned volumes.** Leftover removal and shutdown follow the pass's rule: a container is removed with its anonymous volumes unless one of the volumes it mounts is pinned by `KeepVolumes`; then it is removed without volumes.
- **State writes.** At the end of every `Tick`: if `Usage.Dirty()` and `Config.StateWriteInterval` has passed since the last attempt, `Save`. A failed save is logged and retried after the next interval.
- **Shutdown.** Save the state; remove every container, forced; remove each image from `ImagesByLabel("io.codefresh.operationName=Exporting volume data")` that is not pinned; `PruneNetworks`; report `Finished` with the per-tier totals and current free bytes. Each step logs its error and continues. When `ctx` is done the remaining Docker steps are skipped and `Finished` is still reported. In dry run the three Docker steps only log.

- [ ] **Step 1: Write the failing tests**

```go
func TestStartupDatesUnknownItems(t *testing.T) {
	// snapshot has image A with no usage entry
	// Startup(ctx, usage.Meta{}) → Usage.View().Images["A"] == T0 − 1s
	// Startup(ctx, usage.Meta{Found: true, PodStart: T0}) → == clock time
	// Startup(ctx, usage.Meta{Found: true, PodStart: T0 − 1h}) → == T0 − 1s
}
func TestStartupRemovesLeftoverContainers(t *testing.T) {
	// containers Old (created T0 − 1h, running) and New (created T0 + 10s)
	// → removals == ["rm-container:Old force=true"]; evicted[0] == {Kind: "container", ID: "Old", Tier: 0, Reason: Leftover}
}
func TestStartupDeletesOldCleanerFiles(t *testing.T) {
	// StatDir holds events/1700000000, last_cleaned_ts, last_cleaned_pod, last_pruned_ts, last_pruned_pod,
	// cleaner_agent_actions_images, created, last_used, pods
	// after Startup only created, last_used and pods remain
}
func TestStartupReportsSummary(t *testing.T) {
	// 2 images, 1 volume, records of sizes 10 and 20; Meta{Found: true, Age: 90s}
	// → started[0] has Images 2, Volumes 1, BuildCacheRecords 2, BuildCacheBytes 30, StateFound, StateAge 90s, Disk = the fake's
}
func TestStartupFailsWhenDockerIsDown(t *testing.T) { /* snapErr → Startup returns it; len(started) == 0 */ }

func TestAgeSweep(t *testing.T) {
	// MaxUnusedAge 72h, AgeSweepInterval 1h; free 900 (well above target)
	// image A last used 80h ago, image B 10h ago
	// Startup → removals == ["rm-image:A"]; evicted[0].Reason == AgeLimit, Tier == 1
	// add image C last used 80h ago; a Tick 59 minutes after Startup removes nothing; a Tick at 60 minutes removes C
	// with MaxUnusedAge 0 nothing is ever removed at free 900
	// with a clock advancing 1s on every Now() call and f.pruneNoop: one old record → Startup returns after exactly one prune call
}
func TestStateWrittenAtMostOncePerInterval(t *testing.T) {
	// StateWriteInterval 10s; TouchImage every second for 25 Ticks
	// → the file's modification time changes at most 3 times; the loaded file has the latest touch
	// with StatePath under a regular file: no panic; after pointing StatePath at a writable place,
	// a Tick 10s later writes it
}
func TestShutdown(t *testing.T) {
	// containers C1 (running), C2 (exited); image T labelled io.codefresh.operationName=Exporting volume data;
	// image K with the same label and tag keep:1 with KeepImages {"keep:*"}; one earlier tier-1 eviction of 60 bytes
	// Shutdown → the state file exists, written before the first removal call
	// removals == ["rm-container:C1 force=true", "rm-container:C2 force=true",
	//              "images-by-label:io.codefresh.operationName=Exporting volume data", "rm-image:T", "prune-networks"]
	// finished[0].Tiers[1] == {Count: 1, FreedBytes: 60}; finished[0].FreeBytes == the fake's
}
func TestContainerRemovalKeepsPinnedVolumes(t *testing.T) {
	// KeepVolumes {"keep-*"}; container Old (created T0 − 1h) mounting keep-data
	// Startup → removals == ["rm-container:Old force=true keep-volumes"]
	// container C1 mounting keep-data at Shutdown → "rm-container:C1 force=true keep-volumes"
}
func TestShutdownStopsAtDeadline(t *testing.T) {
	// ctx already cancelled → no removal call; the state file exists; len(finished) == 1
}
func TestShutdownDryRun(t *testing.T) { /* Config.DryRun → no removal call; len(finished) == 1 */ }
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./internal/manager/`
Expected: FAIL, `m.Startup undefined`.

- [ ] **Step 3: Implement `startup.go`, `sweep.go`, `shutdown.go` and extend `Tick`.**

- [ ] **Step 4: Run to see them pass**

Run: `cd cleaner/dind-cleaner && go test -race ./internal/manager/`
Expected: PASS, including Task 10's tests.

---

### Task 12: The binary and its image build

**Files:**
- Rewrite: `cleaner/dind-cleaner/cmd/main.go`
- Test: `cleaner/dind-cleaner/cmd/main_test.go`
- Modify: `cleaner/dind-cleaner/go.mod`, `go.sum` (drop `glog`)
- Modify: `Dockerfile:2-9` (cleaner stage)

**Interfaces:**
- Consumes: every internal package.
- Produces: the command line `run.sh` uses.

```
dind-cleaner daemon-config --input <file> --output <file> --data-root <dir>
dind-cleaner run --data-root <dir> --stat-dir <dir> --pod-start <unix seconds>
```

```go
func run(args []string, getenv func(string) string, stdout io.Writer) int // main is os.Exit(run(os.Args[1:], os.Getenv, os.Stdout))
```

Defaults: `--data-root` from `DOCKERD_DATA_ROOT`, else `/var/lib/docker`; `--stat-dir` from `DIND_VOLUME_STAT_DIR`, else `<data-root>/dind-volume`; `--input` `/etc/docker/daemon.json`; `--pod-start` now, also when the value is not a positive integer (with a log line).

- [ ] **Step 1: Write the failing tests**

```go
func TestDaemonConfigCommand(t *testing.T) {
	// input `{"hosts":["unix:///var/run/docker.sock"]}` in a temp file, --data-root t.TempDir()
	// run(["daemon-config", ...]) == 0; the output file decodes with builder.gc.policy[0].all == true and
	//   maxUsedSpace == strconv of s.TotalBytes and minFreeSpace == strconv of (resolved Space.Emergency/2 + s.ReservedBytes),
	//   where s = disk.Read(dataRoot)
	// input with builder.gc → 0; output bytes equal input bytes; stdout mentions the customer's GC rules
	// env CLEANER_ENABLED=false → 0; the output file does not exist
	// env DISABLE_CLEANER_AGENT=1 → 0; the output file does not exist
	// invalid input JSON → 1; missing --data-root directory → 1; in both cases the output file does not exist
}
func TestRunDisabledExitsZero(t *testing.T) {
	// env CLEANER_ENABLED=false → run(["run", ...]) == 0 without contacting Docker; stdout says the cleaner is disabled
}
func TestUnknownCommand(t *testing.T) { /* run(nil) == 2; run(["images"]) == 2; usage on stdout */ }
```

- [ ] **Step 2: Run to see them fail**

Run: `cd cleaner/dind-cleaner && go test ./cmd/`
Expected: FAIL.

- [ ] **Step 3: Rewrite `cmd/main.go`**

`daemon-config`: load config; if disabled, log and return 0; `s := disk.Read(dataRoot)`; `Resolve`; `daemonconfig.Generate(input, thresholds, s.TotalBytes, s.ReservedBytes)`; write the output with mode 0644; log whether the backstop was added or the customer's rules are in effect.

`run`, in order:

1. Logger: `slog.New(slog.NewTextHandler(stdout, nil)).With("component", "dind-cleaner")`.
2. Load config; log every note. If disabled, log and return 0.
3. `disk.Read(dataRoot)`, `Resolve`, log its notes. `usage.Load(<stat-dir>/cleaner/state.json, now)`; on error log it and continue with the empty log. `docker.NewClient(cfg.DockerTimeout)`. A failure of `disk.Read` or `NewClient` returns 1.
4. `hard, cancel := context.WithCancel(context.Background())`. A goroutine waits for SIGTERM or SIGINT, then calls `m.Stop()`, starts `time.AfterFunc(cfg.ShutdownTimeout, cancel)` and closes a `term` channel.
5. `m.Startup(hard, meta)`; an error returns 1.
6. `go tracker.Run(hard, client, log, client, m.Wake, podStart, cfg.EventsRetryInterval, logger)`.
7. Loop on a `time.Ticker` of `cfg.CheckInterval`: `m.Tick(hard)` on each tick; on `term`, `m.Shutdown(hard)`, then return 0.

- [ ] **Step 4: Tidy the module and run the tests**

Run: `cd cleaner/dind-cleaner && go mod tidy && go test -race ./... && grep -c glog go.mod`
Expected: tests PASS; `grep` prints `0`.

- [ ] **Step 5: Update the `Dockerfile` cleaner stage**

Replace lines 2 to 9 with:

```dockerfile
FROM octopusdeploy/dhi-golang:1.27-alpine3.24-dev@sha256:72cac473a0b802b521e23a2aed591ad166645729533d6d3db4ce96ae22c697ff AS cleaner
WORKDIR /go/src/github.com/codefresh-io/dind-cleaner/
COPY cleaner/dind-cleaner/go.mod cleaner/dind-cleaner/go.sum ./
RUN go mod download
COPY cleaner/dind-cleaner/cmd ./cmd/
COPY cleaner/dind-cleaner/internal ./internal/
RUN CGO_ENABLED=0 go build -o /usr/local/bin/dind-cleaner ./cmd \
  && rm -rf /go/pkg
```

`go mod tidy` leaves the build: the committed `go.sum` is the source of truth, and the build fails if it is incomplete.

- [ ] **Step 6: Verify the image builds and the binary answers**

Run: `make image && docker run --rm --entrypoint dind-cleaner dind-cleaner-it:local nope; echo "exit=$?"`
Expected: usage text, `exit=2`.

---

### Task 13: `run.sh`, removal of the old cleaner, and lifecycle scenarios

**Files:**
- Modify: `run.sh`
- Modify: `monitor/metrics.sh` (delete lines 14-19 and 95-154)
- Delete: `cleaner/cleaner-agent.sh`, `cleaner/docker-clean.sh`, `cleaner/docker-clean-sigterm.sh`, `cleaner/functions.sh`, `cleaner/config`, `cleaner/preserved-images`
- Create: `cleaner/dind-cleaner/integration/lifecycle_test.go`
- Modify: `cleaner/dind-cleaner/integration/harness_test.go` (`Evictions`)

**Interfaces:**
- Consumes: Task 12's command line; Task 7's log lines.
- Produces:

```go
type Eviction struct {
	Kind, ID, Reason string
	Tier             int
	LastUsed         time.Time
	DryRun           bool
}
func (p *Pod) Evictions() []Eviction // parsed from "msg=evicted" and `msg="would evict"` lines in Logs(), in order
```

- [ ] **Step 1: Write the failing lifecycle tests**

```go
func TestScenarioEffectiveDaemonConfig(t *testing.T) {
	// default pod (cleaner on):
	//   p.Exec("cat", "/run/dind-cleaner/daemon.json") decodes with builder.gc.policy[0] ==
	//     {"all": true, "minFreeSpace": "<total/20 + p.Reserved()>", "maxUsedSpace": "<total>"}  (total from p.Disk(), within 1 byte)
	//   p.Exec("ps", "-o", "args") shows dockerd with "--config-file /run/dind-cleaner/daemon.json"
	//   p.Exec("cat", "/etc/docker/daemon.json") == DefaultDaemonJSON  (the mounted file is not touched)
	//   the log has `msg="cleaner started"` after "dockerd has been started"
	// pod whose DaemonJSON has "builder":{"gc":{"enabled":false}}: the effective file equals the input byte for byte
}
func TestScenarioDisabled(t *testing.T) {
	// for env {CLEANER_ENABLED: "false"} and for env {DISABLE_CLEANER_AGENT: "1"}:
	//   no dind-cleaner process; dockerd runs with "--config-file /etc/docker/daemon.json";
	//   /run/dind-cleaner/daemon.json does not exist; the log never says "restarting"
}
func TestScenarioCleanerRestarted(t *testing.T) {
	// env CLEANER_RESTART_INTERVAL_SECONDS=2; p.Exec("pkill", "-9", "-x", "dind-cleaner")
	// Eventually(20s): the log has two `msg="cleaner started"` lines and one "restarting in 2s"
}
func TestScenarioShutdownInsideTimeout(t *testing.T) { // design test 6
	// SeedBusybox; a running container (sleep 3600), an exited container, a network "it-net";
	// an image built with LABEL io.codefresh.operationName="Exporting volume data"
	// took := p.Stop(30 * time.Second)
	// took < 25s; the host's inspect of the pod container shows ExitCode != 137
	// the log has `msg="cleaner finished"`, and it comes before "killing DOCKERD_PID"
	// a second pod on the same Env: `ps -aq` is empty; the labelled image is gone; network it-net is gone;
	//   p2.Exec("cat", "/var/lib/docker/dind-volume/cleaner/state.json") decodes with "version": 1
}
func TestScenarioOldCleanerFilesRemoved(t *testing.T) {
	// first pod with CLEANER_ENABLED=false: p.Exec creates dind-volume/events/1, last_cleaned_ts and
	// cleaner_agent_actions_images; stop it
	// second pod (cleaner on): Eventually those three are gone; dind-volume/created, last_used and pods exist
}
```

- [ ] **Step 2: Run to see them fail**

Run: `make integration ARGS='-run "TestScenario(EffectiveDaemonConfig|Disabled|CleanerRestarted|ShutdownInsideTimeout|OldCleanerFilesRemoved)"'`
Expected: FAIL (the image still runs the old scripts).

- [ ] **Step 3: Edit `run.sh`**

Line numbers below are those of `run.sh` before this task's edits.

After line 54 (`echo "${POD_NAME} ${CURRENT_TS}" >> ...`) add:

```bash
POD_START_TS=${CURRENT_TS}

seconds_or_default() {
  local value="${!1}"
  if [[ -z "${value}" ]]; then
    echo "$2"
  elif [[ "${value}" =~ ^[1-9][0-9]*$ ]]; then
    echo "${value}"
  else
    echo "Invalid $1='${value}', using default $2" >&2
    echo "$2"
  fi
}
CLEANER_RESTART_INTERVAL_SECONDS=$(seconds_or_default CLEANER_RESTART_INTERVAL_SECONDS 10)
CLEANER_SHUTDOWN_TIMEOUT_SECONDS=$(seconds_or_default CLEANER_SHUTDOWN_TIMEOUT_SECONDS 20)

cleaner_supervisor() {
  local pid="" rc=0 terminating=""
  trap 'terminating=1; [[ -n "${pid}" ]] && kill -TERM "${pid}" 2>/dev/null' TERM
  while [[ -z "${terminating}" ]]; do
    dind-cleaner run --data-root "${DOCKERD_DATA_ROOT}" --stat-dir "${DIND_VOLUME_STAT_DIR}" --pod-start "${POD_START_TS}" <&- &
    pid=$!
    [[ -n "${terminating}" ]] && kill -TERM "${pid}" 2>/dev/null
    wait "${pid}"; rc=$?
    while kill -0 "${pid}" 2>/dev/null; do wait "${pid}"; rc=$?; done
    [[ -n "${terminating}" || ${rc} -eq 0 ]] && break
    echo "dind-cleaner exited with code ${rc}, restarting in ${CLEANER_RESTART_INTERVAL_SECONDS}s"
    sleep "${CLEANER_RESTART_INTERVAL_SECONDS}" &
    wait $!
  done
}

# kill -0 would accept a reused PID, and inside a trap bash's job table can
# still list a child that has already exited, so ask /proc instead.
cleaner_supervisor_running() {
  [[ -n "${CLEANER_SUPERVISOR_PID}" ]] && grep -q 'run\.sh' "/proc/${CLEANER_SUPERVISOR_PID}/cmdline" 2>/dev/null
}
```

The line after `pid=$!` covers a SIGTERM that arrives between the loop check and the assignment. The second `wait` loop matters: a trapped SIGTERM interrupts the first `wait`, and the supervisor must not return before the cleaner's shutdown routine has finished.

In `sigterm_trap`, replace everything from `#### Saving Current Docker events` through the `find ${DOCKER_EVENTS_DIR} ...` line (lines 69-88) with:

```bash
   if cleaner_supervisor_running; then
     echo "Stopping dind-cleaner, waiting up to ${CLEANER_SHUTDOWN_TIMEOUT_SECONDS}s for its shutdown routine"
     kill -TERM "${CLEANER_SUPERVISOR_PID}" 2>/dev/null
     CNT=0
     while cleaner_supervisor_running; do
       if (( CNT >= (CLEANER_SHUTDOWN_TIMEOUT_SECONDS + 2) * 10 )); then
         echo "dind-cleaner did not stop in time, killing it"
         pkill -9 -x dind-cleaner
         kill -9 "${CLEANER_SUPERVISOR_PID}" 2>/dev/null
         break
       fi
       (( CNT++ ))
       sleep 0.1
     done
   fi
```

After `echo "DOCKERD_PARAMS = ${DOCKERD_PARAMS}"` (line 164) add:

```bash
DOCKERD_CONFIG_FILE=/etc/docker/daemon.json
DOCKERD_EFFECTIVE_CONFIG_FILE=/run/dind-cleaner/daemon.json
mkdir -p "$(dirname "${DOCKERD_EFFECTIVE_CONFIG_FILE}")"
rm -f "${DOCKERD_EFFECTIVE_CONFIG_FILE}"
if dind-cleaner daemon-config --input "${DOCKERD_CONFIG_FILE}" --output "${DOCKERD_EFFECTIVE_CONFIG_FILE}" --data-root "${DOCKERD_DATA_ROOT}"; then
  [[ -f "${DOCKERD_EFFECTIVE_CONFIG_FILE}" ]] && DOCKERD_CONFIG_FILE="${DOCKERD_EFFECTIVE_CONFIG_FILE}"
else
  echo "dind-cleaner daemon-config failed, starting dockerd with ${DOCKERD_CONFIG_FILE}"
fi
```

In both `dockerd` invocations (lines 217 and 220) add `--config-file "${DOCKERD_CONFIG_FILE}"` after `--feature containerd-snapshotter=false`.

Replace the "Starting cleaner agent" block (lines 258-262) with:

```bash
# Starting cleaner
if [[ -z "${SIGTERM}" ]]; then
  cleaner_supervisor &
  CLEANER_SUPERVISOR_PID=$!
fi
```

- [ ] **Step 4: Delete the old cleaner files and the metric blocks**

Delete the six files listed above. In `monitor/metrics.sh` delete lines 14-19 (the `LAST_*` and `CLEANER_AGENT_ACTIONS_*` variables) and lines 95-154 (the comment and the six `if [[ -f ... ]]` blocks). The disk, inode, `docker_up` and container-count metrics stay.

Run: `bash -n run.sh && bash -n monitor/metrics.sh && grep -rn -E 'cleaner-agent|docker-clean|functions\.sh|preserved-images|CLEANER_AGENT_ACTIONS|LAST_(CLEANED|PRUNED)' run.sh monitor cleaner Dockerfile; echo "grep=$?"`
Expected: no syntax error, no match, `grep=1`.

- [ ] **Step 5: Implement `Evictions` and run the lifecycle tests**

Run: `make integration ARGS='-run "TestHarnessSmoke|TestScenario(EffectiveDaemonConfig|Disabled|CleanerRestarted|ShutdownInsideTimeout|OldCleanerFilesRemoved)"'`
Expected: all PASS.

---

### Task 14: Eviction scenarios

The spec's integration tests 1 to 5 and 7 to 9. Test 6 is in Task 13.

**Files:**
- Create: `cleaner/dind-cleaner/integration/eviction_test.go`

**Interfaces:**
- Consumes: the harness from Tasks 1, 2 and 13.

Notes for every scenario:

- "Fill to X free" means calling `ImportImage("img-NN", fillerMiB)` with ascending numbers until `Disk()` free is below X. `min`, `target` and `emergency` are 20%, 25% and 10% of `total` from `Disk()`.
- A second pod sees the first pod's busybox as an old image like any other. A scenario that needs busybox in a later pod runs a container from it first, which makes it part of this build.
- `has(ref)` is `image inspect` succeeding in the pod. Use `Eventually` with 90 seconds for anything the cleaner does.

- [ ] **Step 1: Write the scenarios**

```go
func TestScenarioEvictsLeastRecentlyUsed(t *testing.T) { // design test 1, plus volumes and pins
	// Pod A: volume old-vol, 40 MiB written into it by a busybox container that is then removed;
	//        import pinned:1 (40 MiB); fill to (min + 80 MiB) free with img-01..img-N. Stop A.
	// Pod B, env CLEANER_KEEP_IMAGES="pinned:*": `tag img-01 keep:1`; import new-1, new-2, new-3.
	// Eventually free >= min.
	// has(img-01), has(pinned:1), has(img-N), has(new-1), has(new-2), has(new-3)
	// !has(img-02); volume old-vol is gone
	// B.Evictions(): all tier 1, reason below-min-free; one has kind volume and ID old-vol;
	//   LastUsed never decreases from one line to the next
}
func TestScenarioFullVolumeAtStart(t *testing.T) { // design test 2
	// Pod A, CLEANER_ENABLED=false: fill to (emergency + 20 MiB) free. Stop A.
	// Pod B (cleaner on): StartPod returns, so dockerd answered.
	// Eventually free >= min. !has(img-01); has(img-N)
	// in B's log "dockerd has been started" comes before the first msg=evicted line
}
func TestScenarioMountedVolumeFillsMidRun(t *testing.T) { // design test 3
	// One pod. Import p-1..p-6 (40 MiB each) and PushPull each, so they carry a digest and belong to this build.
	// `run -d --name filler -v work:/work <busybox> sh -c "dd if=/dev/zero of=/work/fill bs=1M count=<n>; sleep 3600"`
	//   with n chosen so that free ends below emergency if nothing is evicted
	// Eventually some eviction has Tier 2 and Reason "emergency"
	// volume work exists; container filler is running; has(<busybox>)
	// no eviction has ID "work"; every eviction is tier 2 with kind image or build-cache
}
func TestScenarioBuildCacheInQueue(t *testing.T) { // design test 4
	// Pod A, in this order: SeedBusybox; import old-1; BuildKit cache-only build (blobDockerfile(busybox, 1, 40));
	//   ClassicBuild of two 40 MiB RUN layers tagged cl:1; fill to (min + 80 MiB) free. Stop A.
	// Pod B: import new-1..new-3. Eventually free >= min.
	// B.Evictions(): old-1 is evicted before any build-cache eviction; at least one eviction has kind build-cache
	//   and tier 1, and it comes before any img-NN eviction; LastUsed never decreases
	// if cl:1 was evicted, `images -a -q` in B lists none of the IDs of cl:1's layers recorded in Pod A
}
func TestScenarioSecondPodSeesUsageLog(t *testing.T) { // design test 5
	// Pod A: import a-1, a-2, a-3 in that order, one second apart, and check a-1's Created is earlier than a-2's;
	//        then `tag a-1 again:1`; fill to (min + 80 MiB) free. Stop A.
	// Pod B: import new-1..new-3. Eventually free >= min.
	// B.Evictions()[0].ID is a-2's image ID, although a-1 was created first
}
func TestScenarioDryRun(t *testing.T) { // design test 7
	// Pod A, CLEANER_ENABLED=false: fill to (min − 40 MiB) free; record `images -q` and free. Stop A.
	// Pod B, CLEANER_DRY_RUN=1: Eventually B.Evictions() is not empty; every one has DryRun
	// after 15 more seconds: `images -q` equals A's list; free is within 5 MiB of A's
}
func TestScenarioBackstopStaysInert(t *testing.T) { // design test 8, with the generated config
	// Default pod. Four cache-only 20 MiB builds; ids := IDs of records with InUse == false.
	// time.Sleep(90 * time.Second); every id is still listed; p.Evictions() is empty
}
func TestScenarioUnpushedImageOutlives(t *testing.T) { // design test 9
	// One pod, SeedBusybox first. The order below is deliberate: l-1 is the least recently used item and the exited
	// container is older than the pulled images, so a plain oldest-first queue would fail this test.
	// l-1: ClassicBuild FROM busybox plus one 40 MiB layer, tagged, not pushed. Built first.
	// h-1: ClassicBuild FROM busybox plus one 40 MiB layer, PushPull-ed; `run --name held <h-1 ref> true` leaves an exited container.
	// p-1, p-2: imported (40 MiB each) and PushPull-ed, so they carry a digest. Created last.
	// A filler container on volume work as in test 3, sized to end 50 MiB below emergency if nothing is evicted.
	// Eventually: !has(p-1) && !has(p-2) && container held is gone && !has(h-1 ref)
	// at that moment has(l-1)
	// in the evictions: p-1 and p-2 both come before container held, held comes before h-1's image,
	// and no eviction has l-1's ID
}
```

The sizes in `TestScenarioUnpushedImageOutlives` are chosen on purpose. Ending 50 MiB below emergency leaves about 100 MiB to free (the margin is 5% of a 1 GiB disk). p-1 and p-2 free 80 MiB, which is not enough, so the pass goes on to `held` and then h-1, 120 MiB in total, and stops before l-1.

- [ ] **Step 2: Run them**

Run: `make integration ARGS='-run "TestScenario(EvictsLeastRecentlyUsed|FullVolumeAtStart|MountedVolumeFillsMidRun|BuildCacheInQueue|SecondPodSeesUsageLog|DryRun|BackstopStaysInert|UnpushedImageOutlives)"'`
Expected: all PASS. A failure here is a defect in Tasks 3 to 13; fix it there, with a unit test that reproduces it, not by loosening the scenario.

- [ ] **Step 3: Run everything**

Run: `make test && make integration`
Expected: unit tests PASS; every `TestHarness*`, `TestFact*` and `TestScenario*` PASS. This full run must pass before the stage-1 release.

---

### Task 15: README

**Files:**
- Rewrite: `cleaner/README.md`
- Modify: `README.md`

- [ ] **Step 1: Rewrite `cleaner/README.md`** with these sections, written from the spec and the code as built:

1. **What it does.** One paragraph: a space manager for the Docker data root; least recently used first, only when space is needed; images, volumes and build cache in one queue.
2. **Life in the pod.** `daemon-config` before `dockerd`, `run` after it, restart on exit, SIGTERM handling and its budget.
3. **How eviction works.** The three levels with defaults; tier 1 and tier 2 with the order of the emergency steps; what is never evicted; what "this build" means; the idle rule.
4. **Configuration.** The spec's three tables copied with the same names, defaults and meanings: main variables, timing variables, old variables. State that `5GB` means 5 × 2³⁰ bytes and that a percentage must be between 0 and 100.
5. **Pins.** The glob rules and two examples (`alpine:*`, `quay.io/codefresh/*`).
6. **BuildKit backstop.** The generated rule, and that a customer `builder.gc` wins.
7. **Reading the log.** One example of each of the four report lines from Task 7, with the meaning of `tier` and `reason`, and a note that dry run lists the whole queue.
8. **What changed for operators.** The "Trade-offs to be aware of" list from the comparison document, and that the old cleaner metrics are gone until stage 2.
9. **`local` storage.** Levels apply to the node's disk; set `CLEANER_MAX_UNUSED_AGE_HOURS`.
10. **Development.** `make test`, `make facts`, `make integration`, the prerequisites from this plan, and that the integration tests must pass before a release and after any Docker version change.

- [ ] **Step 2: Add to `README.md`** a "Cleaner" section of three or four lines that says what the cleaner is and links to `cleaner/README.md`, and a "Tests" section with the three `make` targets.

- [ ] **Step 3: Check the README against the code**

Run: `for v in $(grep -oh 'CLEANER_[A-Z_]*' cleaner/README.md | sort -u); do grep -rq "$v" cleaner/dind-cleaner/internal cleaner/dind-cleaner/cmd run.sh || echo "not in code: $v"; done; for v in $(grep -rhoE '"CLEANER_[A-Z_]+"' cleaner/dind-cleaner/internal | tr -d '"' | sort -u); do grep -q "$v" cleaner/README.md || echo "not in README: $v"; done`
Expected: no output.

---

## Spec coverage

| Spec section | Task |
|---|---|
| Parts, Life in the pod | 12, 13 |
| Usage log, sources of "used now", reconciling | 5, 9, 11 |
| Watching space, levels | 3, 4, 6, 10 |
| Eviction: tiers, never evicted, nothing left, mechanics | 6, 10 |
| Pins | 3, 6, 11 |
| Optional age limit | 6, 11 |
| BuildKit backstop | 2, 4, 12, 13, 14 |
| Startup routine, shutdown routine | 11, 12, 13 |
| Configuration, timing, old variables | 3, 13 |
| Reporting | 7 |
| Existing metrics | 13 |
| Testing: unit tests and workflow | 3 to 12 |
| Testing: integration tests 1 to 9, one command | 1, 13, 14 |
| Facts this design relies on | 2 |
| README | 15 |
