//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	binaryLogPath   = "/tmp/cleaner.log"
	binaryStatePath = "/var/lib/docker/dind-volume/cleaner/state.json"
	binaryRunArgs   = "run --data-root /var/lib/docker --stat-dir /var/lib/docker/dind-volume"
	binaryWait      = 30 * time.Second
)

// binaryRun is a dind-cleaner started by the test inside a pod whose own
// cleaner is off.
type binaryRun struct {
	t *testing.T
	p *Pod
}

// startBinary runs dind-cleaner in the background in p, with env prefixed to
// the command, and logs to binaryLogPath followed by an "exit=<code>" line.
func startBinary(t *testing.T, p *Pod, env string, podStart int64) *binaryRun {
	t.Helper()
	script := fmt.Sprintf(`DISABLE_CLEANER_AGENT= %s dind-cleaner %s --pod-start %d > %s 2>&1; echo "exit=$?" >> %s`,
		env, binaryRunArgs, podStart, binaryLogPath, binaryLogPath)
	mustHostDocker(t, "exec", "-d", p.Name, "sh", "-c", script)
	return &binaryRun{t: t, p: p}
}

func (b *binaryRun) log() string {
	out, _ := hostDocker(nil, "exec", b.p.Name, "cat", binaryLogPath)
	return out
}

func (b *binaryRun) waitLog(what string, cond func(string) bool) {
	b.t.Helper()
	deadline := time.Now().Add(binaryWait)
	for !cond(b.log()) {
		if time.Now().After(deadline) {
			b.t.Fatalf("timed out after %s waiting for %s; cleaner log:\n%s", binaryWait, what, b.log())
		}
		time.Sleep(pollInterval)
	}
}

func (b *binaryRun) stop() string {
	b.t.Helper()
	b.p.Exec("pkill", "-TERM", "-x", "dind-cleaner")
	b.waitLog("the cleaner to exit", func(log string) bool { return strings.Contains(log, "exit=") })
	return b.log()
}

// podStartOf returns the pod start time run.sh recorded for p.
func podStartOf(t *testing.T, p *Pod) int64 {
	t.Helper()
	line := p.Exec("tail", "-n", "1", statDir+"/pods")
	fields := strings.Fields(line)
	if len(fields) != 2 {
		t.Fatalf("pod %s: unexpected last line in %s/pods: %q", p.Name, statDir, line)
	}
	ts, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		t.Fatalf("pod %s: pod start %q in %s/pods: %v", p.Name, fields[1], statDir, err)
	}
	return ts
}

func TestBinaryAgainstDaemon(t *testing.T) {
	env := NewEnv(t)
	p := env.StartPod(t, PodOptions{Env: map[string]string{"DISABLE_CLEANER_AGENT": "1"}})

	b := startBinary(t, p, "CLEANER_CHECK_INTERVAL_SECONDS=1 CLEANER_STATE_WRITE_INTERVAL_SECONDS=2", time.Now().Unix())
	b.waitLog(`msg="cleaner started"`, func(log string) bool { return strings.Contains(log, `msg="cleaner started"`) })

	id := p.ImportImage("dind-it-binary:1", 1)
	p.MustDocker("tag", "dind-it-binary:1", "dind-it-binary:2")
	var state struct {
		Version int                  `json:"version"`
		Images  map[string]time.Time `json:"images"`
	}
	deadline := time.Now().Add(binaryWait)
	for {
		data, err := hostDocker(nil, "exec", p.Name, "cat", binaryStatePath)
		if err == nil {
			state.Version, state.Images = 0, nil
			if err := json.Unmarshal([]byte(data), &state); err != nil {
				t.Fatalf("decoding %s: %v\n%s", binaryStatePath, err, data)
			}
			if _, ok := state.Images[id]; ok {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s with an entry for %s (last read: %v, %s); cleaner log:\n%s",
				binaryWait, binaryStatePath, id, err, data, b.log())
		}
		time.Sleep(pollInterval)
	}
	if state.Version != 1 {
		t.Errorf("state file version = %d, want 1", state.Version)
	}

	log := b.stop()
	t.Logf("cleaner log:\n%s", log)
	finished := strings.Index(log, `msg="cleaner finished"`)
	if finished < 0 {
		t.Errorf("the cleaner log has no end summary:\n%s", log)
	} else if !strings.Contains(log[finished:], "\nexit=0") {
		t.Errorf("the end summary is not followed by exit=0:\n%s", log)
	}

	start := time.Now()
	out := p.Exec("sh", "-c", `DISABLE_CLEANER_AGENT= CLEANER_ENABLED=false dind-cleaner `+binaryRunArgs+` 2>&1; echo "exit=$?"`)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the disabled cleaner took %s to exit", took)
	}
	if !strings.Contains(out, "cleaner is disabled") {
		t.Errorf("the disabled cleaner did not say it is disabled:\n%s", out)
	}
	if !strings.HasSuffix(out, "exit=0") {
		t.Errorf("the disabled cleaner did not exit 0:\n%s", out)
	}
}
