//go:build integration

// The test environment the other files share; it holds no tests. An Env is a
// network, a registry and a 1 GiB ext4 disk. A DindContainer is a container of
// the image under test that mounts that disk as the Docker data root and runs
// run.sh, as the dind pod of one build does.

package integration

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/client"
)

const fillerMiB = 40

const DefaultDaemonJSON = `{"hosts":["unix:///var/run/docker.sock","tcp://0.0.0.0:1300"],"storage-driver":"overlay2","insecure-registries":["registry:5000"],"tls":false}`

const (
	registryImage  = "registry:2"
	busyboxImage   = "busybox:1.37"
	diskSize       = "1G"
	dindAPITimeout = 120 * time.Second
	pollInterval   = 500 * time.Millisecond
)

const bootstrap = `set -e
mount -o loop /test-disk/disk.img /var/lib/docker
mkdir -p /etc/docker
printf '%s' "$TEST_DAEMON_JSON" > /etc/docker/daemon.json
exec /dind/run.sh
`

type Env struct {
	image    string
	suffix   string
	network  string
	registry string
	disk     string
	// ownContainer is the container the tests run in, or empty when they run
	// on the Docker daemon's host.
	ownContainer string

	mu             sync.Mutex
	dindContainers []*DindContainer
}

func NewEnv(t *testing.T) *Env {
	t.Helper()
	image := os.Getenv("DIND_TEST_IMAGE")
	if image == "" {
		t.Skip("DIND_TEST_IMAGE is not set; run the integration tests with `make integration`")
	}
	suffix := randomSuffix(t)
	env := &Env{
		image:    image,
		suffix:   suffix,
		network:  "dind-test-net-" + suffix,
		registry: "dind-test-registry-" + suffix,
		disk:     "dind-test-disk-" + suffix,
	}
	t.Cleanup(func() { env.cleanup(t) })

	for _, img := range []string{registryImage, busyboxImage} {
		if _, err := hostDocker(nil, "image", "inspect", img); err != nil {
			mustHostDocker(t, "pull", img)
		}
	}
	mustHostDocker(t, "network", "create", env.network)
	// From inside a container a port published on the daemon's loopback
	// address is out of reach, so the container joins the test network and
	// reaches each dind container at its address there.
	if hostname, err := os.Hostname(); err == nil {
		if id, err := hostDocker(nil, "container", "inspect", "-f", "{{.Id}}", hostname); err == nil {
			mustHostDocker(t, "network", "connect", env.network, id)
			env.ownContainer = id
		}
	}
	mustHostDocker(t, "volume", "create", env.disk)
	mustHostDocker(t, "run", "--rm", "--name", "dind-test-mkfs-"+suffix, "-v", env.disk+":/test-disk", "--entrypoint", "/bin/sh", image,
		"-c", "truncate -s "+diskSize+" /test-disk/disk.img && mkfs.ext4 -q -F /test-disk/disk.img")
	mustHostDocker(t, "run", "-d", "--name", env.registry, "--network", env.network, "--network-alias", "registry", registryImage)
	return env
}

func (env *Env) cleanup(t *testing.T) {
	env.mu.Lock()
	dindContainers := env.dindContainers
	env.mu.Unlock()
	bestEffort := func(args ...string) {
		if _, err := hostDocker(nil, args...); err != nil {
			t.Logf("cleanup: %v", err)
		}
	}
	for _, dind := range dindContainers {
		if dind.API != nil {
			dind.API.Close()
		}
		bestEffort("rm", "-f", "-v", dind.Name)
	}
	bestEffort("rm", "-f", "-v", env.registry)
	if env.ownContainer != "" {
		bestEffort("network", "disconnect", "-f", env.network, env.ownContainer)
	}
	bestEffort("network", "rm", env.network)
	bestEffort("volume", "rm", env.disk)
}

type DindContainerOptions struct {
	Env        map[string]string
	DaemonJSON string
}

type DindContainer struct {
	Name string
	API  *client.Client

	t    *testing.T
	host string
}

func (env *Env) StartDindContainer(t *testing.T, options DindContainerOptions) *DindContainer {
	t.Helper()
	daemonJSON := options.DaemonJSON
	if daemonJSON == "" {
		daemonJSON = DefaultDaemonJSON
	}

	env.mu.Lock()
	dind := &DindContainer{Name: fmt.Sprintf("dind-test-container-%s-%d", env.suffix, len(env.dindContainers)+1), t: t}
	env.dindContainers = append(env.dindContainers, dind)
	env.mu.Unlock()

	args := []string{"run", "-d", "--privileged", "--name", dind.Name, "--network", env.network, "-p", "127.0.0.1::1300",
		"--tmpfs", "/var/lib/docker", "-v", env.disk + ":/test-disk", "-e", "TEST_DAEMON_JSON=" + daemonJSON}
	keys := make([]string, 0, len(options.Env))
	for key := range options.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "-e", key+"="+options.Env[key])
	}
	args = append(args, "--entrypoint", "/bin/sh", env.image, "-c", bootstrap)
	mustHostDocker(t, args...)

	var addr string
	if env.ownContainer != "" {
		format := fmt.Sprintf("{{(index .NetworkSettings.Networks %q).IPAddress}}", env.network)
		addr = net.JoinHostPort(mustHostDocker(t, "container", "inspect", "-f", format, dind.Name), "1300")
	} else {
		addr = mustHostDocker(t, "port", dind.Name, "1300/tcp")
		addr = strings.TrimSpace(strings.SplitN(addr, "\n", 2)[0])
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("dind container %s: unexpected address %q: %v", dind.Name, addr, err)
	}
	dind.host = "tcp://" + addr
	api, err := client.New(client.WithHost(dind.host))
	if err != nil {
		t.Fatalf("dind container %s: creating Docker client for %s: %v", dind.Name, dind.host, err)
	}
	dind.API = api

	deadline := time.Now().Add(dindAPITimeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err = api.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
		cancel()
		if err == nil {
			return dind
		}
		if running, inspectErr := hostDocker(nil, "inspect", "-f", "{{.State.Running}}", dind.Name); inspectErr == nil && running != "true" {
			t.Fatalf("dind container %s exited before its Docker API answered: %v\n%s", dind.Name, err, dind.Logs())
		}
		if time.Now().After(deadline) {
			t.Fatalf("dind container %s: Docker API on %s did not answer within %s: %v\n%s", dind.Name, dind.host, dindAPITimeout, err, dind.Logs())
		}
		time.Sleep(pollInterval)
	}
}

func (dind *DindContainer) Host() string {
	return dind.host
}

func (dind *DindContainer) Docker(args ...string) (string, error) {
	return dind.docker(nil, args...)
}

func (dind *DindContainer) MustDocker(args ...string) string {
	dind.t.Helper()
	out, err := dind.Docker(args...)
	if err != nil {
		dind.t.Fatalf("dind container %s: %v", dind.Name, err)
	}
	return out
}

func (dind *DindContainer) docker(stdin io.Reader, args ...string) (string, error) {
	return hostDocker(stdin, append([]string{"-H", dind.host}, args...)...)
}

func (dind *DindContainer) Exec(args ...string) string {
	dind.t.Helper()
	return mustHostDocker(dind.t, append([]string{"exec", dind.Name}, args...)...)
}

func (dind *DindContainer) Logs() string {
	out, err := exec.Command("docker", "logs", dind.Name).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker logs %s: %v\n%s", dind.Name, err, out)
	}
	return string(out)
}

type Eviction struct {
	Kind, ID, Reason string
	Tier             int
	LastUsed         time.Time
	DryRun           bool
}

func (dind *DindContainer) Evictions() []Eviction {
	dind.t.Helper()
	return parseEvictions(dind.t, dind.Logs())
}

func parseEvictions(t *testing.T, logs string) []Eviction {
	t.Helper()
	var evictions []Eviction
	for _, line := range strings.Split(logs, "\n") {
		attrs, err := parseLogLine(line)
		if err != nil || attrs["component"] != "dind-cleaner" || (attrs["msg"] != "evicted" && attrs["msg"] != "would evict") {
			continue
		}
		eviction := Eviction{Kind: attrs["kind"], ID: attrs["id"], Reason: attrs["reason"], DryRun: attrs["msg"] == "would evict"}
		if eviction.Tier, err = strconv.Atoi(attrs["tier"]); err != nil {
			t.Fatalf("eviction line with an invalid tier: %v\n%s", err, line)
		}
		if eviction.LastUsed, err = time.Parse(time.RFC3339Nano, attrs["last_used"]); err != nil {
			t.Fatalf("eviction line with an invalid last_used: %v\n%s", err, line)
		}
		evictions = append(evictions, eviction)
	}
	return evictions
}

// parseLogLine reads the key=value pairs of a log/slog text line, whose
// quoted values use Go string syntax.
func parseLogLine(line string) (map[string]string, error) {
	attrs := map[string]string{}
	rest := strings.TrimSpace(line)
	for rest != "" {
		equals := strings.IndexByte(rest, '=')
		if equals <= 0 || strings.ContainsAny(rest[:equals], " \"") {
			return nil, fmt.Errorf("not a key=value pair at %q", rest)
		}
		key := rest[:equals]
		rest = rest[equals+1:]
		var value string
		if strings.HasPrefix(rest, `"`) {
			end := 1
			for end < len(rest) && rest[end] != '"' {
				if rest[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(rest) {
				return nil, fmt.Errorf("unterminated quoted value for %s", key)
			}
			var err error
			if value, err = strconv.Unquote(rest[:end+1]); err != nil {
				return nil, fmt.Errorf("value for %s: %w", key, err)
			}
			rest = rest[end+1:]
		} else {
			end := strings.IndexByte(rest, ' ')
			if end < 0 {
				end = len(rest)
			}
			value = rest[:end]
			rest = rest[end:]
		}
		attrs[key] = value
		rest = strings.TrimLeft(rest, " ")
	}
	return attrs, nil
}

func (dind *DindContainer) Exists(path string) bool {
	_, err := hostDocker(nil, "exec", dind.Name, "test", "-e", path)
	return err == nil
}

func (dind *DindContainer) Stop(grace time.Duration) time.Duration {
	dind.t.Helper()
	start := time.Now()
	mustHostDocker(dind.t, "stop", "-t", strconv.Itoa(int(grace.Seconds())), dind.Name)
	return time.Since(start)
}

func (dind *DindContainer) Disk() (free, total int64) {
	dind.t.Helper()
	figures := dind.statfs("%a %b %S")
	return figures[0] * figures[2], figures[1] * figures[2]
}

func (dind *DindContainer) Reserved() int64 {
	dind.t.Helper()
	figures := dind.statfs("%f %a %S")
	return max(figures[0]-figures[1], 0) * figures[2]
}

func (dind *DindContainer) statfs(format string) [3]int64 {
	dind.t.Helper()
	out := dind.Exec("stat", "-f", "-c", format, "/var/lib/docker")
	fields := strings.Fields(out)
	if len(fields) != 3 {
		dind.t.Fatalf("dind container %s: unexpected stat output %q", dind.Name, out)
	}
	var figures [3]int64
	for i, field := range fields {
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			dind.t.Fatalf("dind container %s: unexpected stat output %q: %v", dind.Name, out, err)
		}
		figures[i] = value
	}
	return figures
}

func (dind *DindContainer) ImportImage(ref string, mib int) string {
	dind.t.Helper()
	content := make([]byte, mib<<20)
	if _, err := rand.Read(content); err != nil {
		dind.t.Fatalf("generating %d MiB of random content: %v", mib, err)
	}
	var archive bytes.Buffer
	tarWriter := tar.NewWriter(&archive)
	header := &tar.Header{Name: "filler", Mode: 0o644, Size: int64(len(content)), ModTime: time.Now()}
	if err := tarWriter.WriteHeader(header); err != nil {
		dind.t.Fatalf("writing tar header: %v", err)
	}
	if _, err := tarWriter.Write(content); err != nil {
		dind.t.Fatalf("writing tar content: %v", err)
	}
	if err := tarWriter.Close(); err != nil {
		dind.t.Fatalf("closing tar: %v", err)
	}
	id, err := dind.docker(&archive, "import", "-", ref)
	if err != nil {
		dind.t.Fatalf("dind container %s: %v", dind.Name, err)
	}
	return id
}

func (dind *DindContainer) SeedBusybox() string {
	dind.t.Helper()
	ref := "registry:5000/" + busyboxImage
	archive, err := exec.Command("docker", "save", busyboxImage).Output()
	if err != nil {
		dind.t.Fatalf("host: docker save %s: %v", busyboxImage, describe(err))
	}
	if _, err := dind.docker(bytes.NewReader(archive), "load"); err != nil {
		dind.t.Fatalf("dind container %s: %v", dind.Name, err)
	}
	dind.MustDocker("tag", busyboxImage, ref)
	dind.MustDocker("push", ref)
	return ref
}

func (dind *DindContainer) PushPull(ref string) string {
	dind.t.Helper()
	remote := "registry:5000/" + ref
	dind.MustDocker("tag", ref, remote)
	dind.MustDocker("push", remote)
	dind.MustDocker("rmi", ref, remote)
	dind.MustDocker("pull", remote)
	return remote
}

func (dind *DindContainer) BuildKit(dockerfile string, args ...string) string {
	dind.t.Helper()
	return dind.build(nil, append([]string{"buildx", "build", "--builder", "default"}, args...), dockerfile)
}

func (dind *DindContainer) ClassicBuild(dockerfile string, args ...string) string {
	dind.t.Helper()
	return dind.build([]string{"DOCKER_BUILDKIT=0"}, append([]string{"build"}, args...), dockerfile)
}

func (dind *DindContainer) build(env, args []string, dockerfile string) string {
	dind.t.Helper()
	contextDir := dind.t.TempDir()
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		dind.t.Fatalf("writing Dockerfile: %v", err)
	}
	iidFile := filepath.Join(dind.t.TempDir(), "iid")
	args = append(append([]string{"-H", dind.host}, args...), "--iidfile", iidFile, contextDir)
	if _, err := hostDockerEnv(env, nil, args...); err != nil {
		dind.t.Fatalf("dind container %s: %v", dind.Name, err)
	}
	id, err := os.ReadFile(iidFile)
	if err != nil && !os.IsNotExist(err) {
		dind.t.Fatalf("reading %s: %v", iidFile, err)
	}
	return strings.TrimSpace(string(id))
}

func (dind *DindContainer) BuildCache() []build.CacheRecord {
	dind.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	diskUsage, err := dind.API.DiskUsage(ctx, client.DiskUsageOptions{BuildCache: true, Verbose: true})
	if err != nil {
		dind.t.Fatalf("dind container %s: build cache disk usage: %v", dind.Name, err)
	}
	return diskUsage.BuildCache.Items
}

func blobDockerfile(base string, n, mib int) string {
	return fmt.Sprintf("FROM %s\nRUN dd if=/dev/urandom of=/blob bs=1M count=%d && echo blob-%d\n", base, mib, n)
}

func Eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(pollInterval)
	}
}

func hostDocker(stdin io.Reader, args ...string) (string, error) {
	return hostDockerEnv(nil, stdin, args...)
}

func hostDockerEnv(env []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(stdout.String()), fmt.Errorf("docker %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

func mustHostDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := hostDocker(nil, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func describe(err error) error {
	if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
		return fmt.Errorf("%v\n%s", err, exitErr.Stderr)
	}
	return err
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("generating a random suffix: %v", err)
	}
	return hex.EncodeToString(b)
}
