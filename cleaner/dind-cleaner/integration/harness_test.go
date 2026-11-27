//go:build integration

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
	registryImage    = "registry:2"
	busyboxImage     = "busybox:1.37"
	defaultMkfsImage = "dind-it-mkfs:local"
	diskSize         = "1G"
	podAPITimeout    = 120 * time.Second
	pollInterval     = 500 * time.Millisecond
)

const bootstrap = `set -e
mount -o loop /it-disk/disk.img /var/lib/docker
mkdir -p /etc/docker
printf '%s' "$IT_DAEMON_JSON" > /etc/docker/daemon.json
exec /dind/run.sh
`

type Env struct {
	image    string
	suffix   string
	network  string
	registry string
	disk     string

	mu   sync.Mutex
	pods []*Pod
}

func NewEnv(t *testing.T) *Env {
	t.Helper()
	image := os.Getenv("DIND_IT_IMAGE")
	if image == "" {
		t.Skip("DIND_IT_IMAGE is not set; run the integration tests with `make integration`")
	}
	mkfsImage := os.Getenv("DIND_IT_MKFS_IMAGE")
	if mkfsImage == "" {
		mkfsImage = defaultMkfsImage
	}
	suffix := randomSuffix(t)
	e := &Env{
		image:    image,
		suffix:   suffix,
		network:  "dind-it-net-" + suffix,
		registry: "dind-it-registry-" + suffix,
		disk:     "dind-it-disk-" + suffix,
	}
	t.Cleanup(func() { e.cleanup(t) })

	for _, img := range []string{registryImage, busyboxImage} {
		if _, err := hostDocker(nil, "image", "inspect", img); err != nil {
			mustHostDocker(t, "pull", img)
		}
	}
	mustHostDocker(t, "network", "create", e.network)
	mustHostDocker(t, "volume", "create", e.disk)
	mustHostDocker(t, "run", "--rm", "--name", "dind-it-mkfs-"+suffix, "-v", e.disk+":/it-disk", "--entrypoint", "/bin/sh", mkfsImage,
		"-c", "truncate -s "+diskSize+" /it-disk/disk.img && mkfs.ext4 -q -F /it-disk/disk.img")
	mustHostDocker(t, "run", "-d", "--name", e.registry, "--network", e.network, "--network-alias", "registry", registryImage)
	return e
}

func (e *Env) cleanup(t *testing.T) {
	e.mu.Lock()
	pods := e.pods
	e.mu.Unlock()
	bestEffort := func(args ...string) {
		if _, err := hostDocker(nil, args...); err != nil {
			t.Logf("cleanup: %v", err)
		}
	}
	for _, p := range pods {
		if p.API != nil {
			p.API.Close()
		}
		bestEffort("rm", "-f", "-v", p.Name)
	}
	bestEffort("rm", "-f", "-v", e.registry)
	bestEffort("network", "rm", e.network)
	bestEffort("volume", "rm", e.disk)
}

type PodOptions struct {
	Env        map[string]string
	DaemonJSON string
}

type Pod struct {
	Name string
	API  *client.Client

	t    *testing.T
	host string
}

func (e *Env) StartPod(t *testing.T, o PodOptions) *Pod {
	t.Helper()
	daemonJSON := o.DaemonJSON
	if daemonJSON == "" {
		daemonJSON = DefaultDaemonJSON
	}

	e.mu.Lock()
	p := &Pod{Name: fmt.Sprintf("dind-it-pod-%s-%d", e.suffix, len(e.pods)+1), t: t}
	e.pods = append(e.pods, p)
	e.mu.Unlock()

	args := []string{"run", "-d", "--privileged", "--name", p.Name, "--network", e.network, "-p", "127.0.0.1::1300",
		"--tmpfs", "/var/lib/docker", "-v", e.disk + ":/it-disk", "-e", "IT_DAEMON_JSON=" + daemonJSON}
	keys := make([]string, 0, len(o.Env))
	for k := range o.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k+"="+o.Env[k])
	}
	args = append(args, "--entrypoint", "/bin/sh", e.image, "-c", bootstrap)
	mustHostDocker(t, args...)

	addr := mustHostDocker(t, "port", p.Name, "1300/tcp")
	addr = strings.TrimSpace(strings.SplitN(addr, "\n", 2)[0])
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("pod %s: unexpected published address %q: %v", p.Name, addr, err)
	}
	p.host = "tcp://" + addr
	api, err := client.New(client.WithHost(p.host))
	if err != nil {
		t.Fatalf("pod %s: creating Docker client for %s: %v", p.Name, p.host, err)
	}
	p.API = api

	deadline := time.Now().Add(podAPITimeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err = api.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
		cancel()
		if err == nil {
			return p
		}
		if running, inspectErr := hostDocker(nil, "inspect", "-f", "{{.State.Running}}", p.Name); inspectErr == nil && running != "true" {
			t.Fatalf("pod %s exited before its Docker API answered: %v\n%s", p.Name, err, p.Logs())
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s: Docker API on %s did not answer within %s: %v\n%s", p.Name, p.host, podAPITimeout, err, p.Logs())
		}
		time.Sleep(pollInterval)
	}
}

func (p *Pod) Host() string {
	return p.host
}

func (p *Pod) Docker(args ...string) (string, error) {
	return p.docker(nil, args...)
}

func (p *Pod) MustDocker(args ...string) string {
	p.t.Helper()
	out, err := p.Docker(args...)
	if err != nil {
		p.t.Fatalf("pod %s: %v", p.Name, err)
	}
	return out
}

func (p *Pod) docker(stdin io.Reader, args ...string) (string, error) {
	return hostDocker(stdin, append([]string{"-H", p.host}, args...)...)
}

func (p *Pod) Exec(args ...string) string {
	p.t.Helper()
	return mustHostDocker(p.t, append([]string{"exec", p.Name}, args...)...)
}

func (p *Pod) Logs() string {
	out, err := exec.Command("docker", "logs", p.Name).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker logs %s: %v\n%s", p.Name, err, out)
	}
	return string(out)
}

type Eviction struct {
	Kind, ID, Reason string
	Tier             int
	LastUsed         time.Time
	DryRun           bool
}

func (p *Pod) Evictions() []Eviction {
	p.t.Helper()
	return parseEvictions(p.t, p.Logs())
}

func parseEvictions(t *testing.T, logs string) []Eviction {
	t.Helper()
	var evictions []Eviction
	for _, line := range strings.Split(logs, "\n") {
		attrs, err := parseLogLine(line)
		if err != nil || attrs["component"] != "dind-cleaner" || (attrs["msg"] != "evicted" && attrs["msg"] != "would evict") {
			continue
		}
		e := Eviction{Kind: attrs["kind"], ID: attrs["id"], Reason: attrs["reason"], DryRun: attrs["msg"] == "would evict"}
		if e.Tier, err = strconv.Atoi(attrs["tier"]); err != nil {
			t.Fatalf("eviction line with an invalid tier: %v\n%s", err, line)
		}
		if e.LastUsed, err = time.Parse(time.RFC3339Nano, attrs["last_used"]); err != nil {
			t.Fatalf("eviction line with an invalid last_used: %v\n%s", err, line)
		}
		evictions = append(evictions, e)
	}
	return evictions
}

// parseLogLine reads the key=value pairs of a log/slog text line, whose
// quoted values use Go string syntax.
func parseLogLine(line string) (map[string]string, error) {
	attrs := map[string]string{}
	rest := strings.TrimSpace(line)
	for rest != "" {
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 || strings.ContainsAny(rest[:eq], " \"") {
			return nil, fmt.Errorf("not a key=value pair at %q", rest)
		}
		key := rest[:eq]
		rest = rest[eq+1:]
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

func (p *Pod) Exists(path string) bool {
	_, err := hostDocker(nil, "exec", p.Name, "test", "-e", path)
	return err == nil
}

func (p *Pod) Stop(grace time.Duration) time.Duration {
	p.t.Helper()
	start := time.Now()
	mustHostDocker(p.t, "stop", "-t", strconv.Itoa(int(grace.Seconds())), p.Name)
	return time.Since(start)
}

func (p *Pod) Disk() (free, total int64) {
	p.t.Helper()
	n := p.statfs("%a %b %S")
	return n[0] * n[2], n[1] * n[2]
}

func (p *Pod) Reserved() int64 {
	p.t.Helper()
	n := p.statfs("%f %a %S")
	return max(n[0]-n[1], 0) * n[2]
}

func (p *Pod) statfs(format string) [3]int64 {
	p.t.Helper()
	out := p.Exec("stat", "-f", "-c", format, "/var/lib/docker")
	fields := strings.Fields(out)
	if len(fields) != 3 {
		p.t.Fatalf("pod %s: unexpected stat output %q", p.Name, out)
	}
	var n [3]int64
	for i, f := range fields {
		v, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			p.t.Fatalf("pod %s: unexpected stat output %q: %v", p.Name, out, err)
		}
		n[i] = v
	}
	return n
}

func (p *Pod) ImportImage(ref string, mib int) string {
	p.t.Helper()
	content := make([]byte, mib<<20)
	if _, err := rand.Read(content); err != nil {
		p.t.Fatalf("generating %d MiB of random content: %v", mib, err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	hdr := &tar.Header{Name: "filler", Mode: 0o644, Size: int64(len(content)), ModTime: time.Now()}
	if err := tw.WriteHeader(hdr); err != nil {
		p.t.Fatalf("writing tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		p.t.Fatalf("writing tar content: %v", err)
	}
	if err := tw.Close(); err != nil {
		p.t.Fatalf("closing tar: %v", err)
	}
	id, err := p.docker(&archive, "import", "-", ref)
	if err != nil {
		p.t.Fatalf("pod %s: %v", p.Name, err)
	}
	return id
}

func (p *Pod) SeedBusybox() string {
	p.t.Helper()
	ref := "registry:5000/" + busyboxImage
	archive, err := exec.Command("docker", "save", busyboxImage).Output()
	if err != nil {
		p.t.Fatalf("host: docker save %s: %v", busyboxImage, describe(err))
	}
	if _, err := p.docker(bytes.NewReader(archive), "load"); err != nil {
		p.t.Fatalf("pod %s: %v", p.Name, err)
	}
	p.MustDocker("tag", busyboxImage, ref)
	p.MustDocker("push", ref)
	return ref
}

func (p *Pod) PushPull(ref string) string {
	p.t.Helper()
	remote := "registry:5000/" + ref
	p.MustDocker("tag", ref, remote)
	p.MustDocker("push", remote)
	p.MustDocker("rmi", ref, remote)
	p.MustDocker("pull", remote)
	return remote
}

func (p *Pod) BuildKit(dockerfile string, args ...string) string {
	p.t.Helper()
	return p.build(nil, append([]string{"buildx", "build", "--builder", "default"}, args...), dockerfile)
}

func (p *Pod) ClassicBuild(dockerfile string, args ...string) string {
	p.t.Helper()
	return p.build([]string{"DOCKER_BUILDKIT=0"}, append([]string{"build"}, args...), dockerfile)
}

func (p *Pod) build(env, args []string, dockerfile string) string {
	p.t.Helper()
	contextDir := p.t.TempDir()
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		p.t.Fatalf("writing Dockerfile: %v", err)
	}
	iidFile := filepath.Join(p.t.TempDir(), "iid")
	args = append(append([]string{"-H", p.host}, args...), "--iidfile", iidFile, contextDir)
	if _, err := hostDockerEnv(env, nil, args...); err != nil {
		p.t.Fatalf("pod %s: %v", p.Name, err)
	}
	id, err := os.ReadFile(iidFile)
	if err != nil && !os.IsNotExist(err) {
		p.t.Fatalf("reading %s: %v", iidFile, err)
	}
	return strings.TrimSpace(string(id))
}

func (p *Pod) BuildCache() []build.CacheRecord {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	du, err := p.API.DiskUsage(ctx, client.DiskUsageOptions{BuildCache: true, Verbose: true})
	if err != nil {
		p.t.Fatalf("pod %s: build cache disk usage: %v", p.Name, err)
	}
	return du.BuildCache.Items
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
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		return fmt.Errorf("%v\n%s", err, ee.Stderr)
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
