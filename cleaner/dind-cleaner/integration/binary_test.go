//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestBinaryAgainstDaemon(t *testing.T) {
	const (
		logPath   = "/tmp/cleaner.log"
		statePath = "/var/lib/docker/dind-volume/cleaner/state.json"
		runArgs   = "run --data-root /var/lib/docker --stat-dir /var/lib/docker/dind-volume"
		waitFor   = 30 * time.Second
	)
	env := NewEnv(t)
	p := env.StartPod(t, PodOptions{Env: map[string]string{"DISABLE_CLEANER_AGENT": "1"}})

	script := fmt.Sprintf(`DISABLE_CLEANER_AGENT= CLEANER_CHECK_INTERVAL_SECONDS=1 CLEANER_STATE_WRITE_INTERVAL_SECONDS=2 dind-cleaner %s --pod-start %d > %s 2>&1; echo "exit=$?" >> %s`,
		runArgs, time.Now().Unix(), logPath, logPath)
	mustHostDocker(t, "exec", "-d", p.Name, "sh", "-c", script)
	cleanerLog := func() string {
		out, _ := hostDocker(nil, "exec", p.Name, "cat", logPath)
		return out
	}
	waitLog := func(what string, cond func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(waitFor)
		for !cond(cleanerLog()) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out after %s waiting for %s; cleaner log:\n%s", waitFor, what, cleanerLog())
			}
			time.Sleep(pollInterval)
		}
	}

	waitLog(`msg="cleaner started"`, func(log string) bool { return strings.Contains(log, `msg="cleaner started"`) })

	id := p.ImportImage("dind-it-binary:1", 1)
	p.MustDocker("tag", "dind-it-binary:1", "dind-it-binary:2")
	var state struct {
		Version int                  `json:"version"`
		Images  map[string]time.Time `json:"images"`
	}
	deadline := time.Now().Add(waitFor)
	for {
		data, err := hostDocker(nil, "exec", p.Name, "cat", statePath)
		if err == nil {
			state.Version, state.Images = 0, nil
			if err := json.Unmarshal([]byte(data), &state); err != nil {
				t.Fatalf("decoding %s: %v\n%s", statePath, err, data)
			}
			if _, ok := state.Images[id]; ok {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s with an entry for %s (last read: %v, %s); cleaner log:\n%s",
				waitFor, statePath, id, err, data, cleanerLog())
		}
		time.Sleep(pollInterval)
	}
	if state.Version != 1 {
		t.Errorf("state file version = %d, want 1", state.Version)
	}

	p.Exec("pkill", "-TERM", "-x", "dind-cleaner")
	waitLog("the cleaner to exit", func(log string) bool { return strings.Contains(log, "exit=") })
	log := cleanerLog()
	t.Logf("cleaner log:\n%s", log)
	finished := strings.Index(log, `msg="cleaner finished"`)
	if finished < 0 {
		t.Errorf("the cleaner log has no end summary:\n%s", log)
	} else if !strings.Contains(log[finished:], "\nexit=0") {
		t.Errorf("the end summary is not followed by exit=0:\n%s", log)
	}

	start := time.Now()
	out := p.Exec("sh", "-c", `DISABLE_CLEANER_AGENT= CLEANER_ENABLED=false dind-cleaner `+runArgs+` 2>&1; echo "exit=$?"`)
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
