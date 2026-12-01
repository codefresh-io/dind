//go:build integration

// Tests the dind-cleaner binary, started by the test in a dind container whose
// own cleaner is off: it starts, writes its state file, and exits cleanly on
// SIGTERM and when disabled.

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

// binaryRun is a dind-cleaner started by the test inside a dind container
// whose own cleaner is off.
type binaryRun struct {
	t    *testing.T
	dind *DindContainer
}

// startBinary runs dind-cleaner in the background in the dind container, with
// env prefixed to the command, and logs to binaryLogPath followed by an
// "exit=<code>" line.
func startBinary(t *testing.T, dind *DindContainer, env string, podStart int64) *binaryRun {
	t.Helper()
	script := fmt.Sprintf(`CLEANER_DISABLED= %s dind-cleaner %s --pod-start %d > %s 2>&1; echo "exit=$?" >> %s`,
		env, binaryRunArgs, podStart, binaryLogPath, binaryLogPath)
	mustHostDocker(t, "exec", "-d", dind.Name, "sh", "-c", script)
	return &binaryRun{t: t, dind: dind}
}

func (run *binaryRun) log() string {
	out, _ := hostDocker(nil, "exec", run.dind.Name, "cat", binaryLogPath)
	return out
}

func (run *binaryRun) waitLog(what string, cond func(string) bool) {
	run.t.Helper()
	deadline := time.Now().Add(binaryWait)
	for !cond(run.log()) {
		if time.Now().After(deadline) {
			run.t.Fatalf("timed out after %s waiting for %s; cleaner log:\n%s", binaryWait, what, run.log())
		}
		time.Sleep(pollInterval)
	}
}

func (run *binaryRun) stop() string {
	run.t.Helper()
	run.dind.Exec("pkill", "-TERM", "-x", "dind-cleaner")
	run.waitLog("the cleaner to exit", func(log string) bool { return strings.Contains(log, "exit=") })
	return run.log()
}

func podStartOf(t *testing.T, dind *DindContainer) int64 {
	t.Helper()
	line := dind.Exec("tail", "-n", "1", statDir+"/pods")
	fields := strings.Fields(line)
	if len(fields) != 2 {
		t.Fatalf("dind container %s: unexpected last line in %s/pods: %q", dind.Name, statDir, line)
	}
	timestamp, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		t.Fatalf("dind container %s: pod start %q in %s/pods: %v", dind.Name, fields[1], statDir, err)
	}
	return timestamp
}

func TestBinaryAgainstDaemon(t *testing.T) {
	env := NewEnv(t)
	dind := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff})

	run := startBinary(t, dind, "CLEANER_CHECK_INTERVAL_SECONDS=1 CLEANER_STATE_WRITE_INTERVAL_SECONDS=2", time.Now().Unix())
	run.waitLog(`msg="cleaner started"`, func(log string) bool { return strings.Contains(log, `msg="cleaner started"`) })

	id := dind.ImportImage("dind-test-binary:1", 1)
	dind.MustDocker("tag", "dind-test-binary:1", "dind-test-binary:2")
	var state struct {
		Version int                  `json:"version"`
		Images  map[string]time.Time `json:"images"`
	}
	deadline := time.Now().Add(binaryWait)
	for {
		data, err := hostDocker(nil, "exec", dind.Name, "cat", binaryStatePath)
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
				binaryWait, binaryStatePath, id, err, data, run.log())
		}
		time.Sleep(pollInterval)
	}
	if state.Version != 1 {
		t.Errorf("state file version = %d, want 1", state.Version)
	}

	log := run.stop()
	t.Logf("cleaner log:\n%s", log)
	finished := strings.Index(log, `msg="cleaner finished"`)
	if finished < 0 {
		t.Errorf("the cleaner log has no end summary:\n%s", log)
	} else if !strings.Contains(log[finished:], "\nexit=0") {
		t.Errorf("the end summary is not followed by exit=0:\n%s", log)
	}

	start := time.Now()
	out := dind.Exec("sh", "-c", `CLEANER_DISABLED=true dind-cleaner `+binaryRunArgs+` 2>&1; echo "exit=$?"`)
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
