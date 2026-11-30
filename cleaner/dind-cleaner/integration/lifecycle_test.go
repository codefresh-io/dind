//go:build integration

package integration

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	effectiveDaemonJSON = "/run/dind-cleaner/daemon.json"
	mountedDaemonJSON   = "/etc/docker/daemon.json"
	statDir             = "/var/lib/docker/dind-volume"
	cleanerStartedMsg   = `msg="cleaner started"`
	lifecycleWait       = 30 * time.Second
)

func waitCleanerStarted(t *testing.T, p *Pod, n int) {
	t.Helper()
	Eventually(t, lifecycleWait, "the cleaner's start summary", func() bool {
		return strings.Count(p.Logs(), cleanerStartedMsg) >= n
	})
}

func processArgs(p *Pod) []string {
	p.t.Helper()
	return strings.Split(p.Exec("ps", "-o", "args"), "\n")
}

func dockerdArgs(t *testing.T, p *Pod) string {
	t.Helper()
	for _, args := range processArgs(p) {
		if strings.HasPrefix(args, "dockerd ") {
			return args
		}
	}
	t.Fatalf("pod %s runs no dockerd:\n%s", p.Name, strings.Join(processArgs(p), "\n"))
	return ""
}

func cleanerArgs(p *Pod) string {
	for _, args := range processArgs(p) {
		if strings.HasPrefix(args, "dind-cleaner ") {
			return args
		}
	}
	return ""
}

func cleanerRunning(p *Pod) bool {
	return cleanerArgs(p) != ""
}

func cleanerPodStart(t *testing.T, p *Pod) string {
	t.Helper()
	args := cleanerArgs(p)
	fields := strings.Fields(args)
	for i, f := range fields {
		if f == "--pod-start" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	t.Fatalf("pod %s: no dind-cleaner process with --pod-start: %q", p.Name, args)
	return ""
}

func TestScenarioEffectiveDaemonConfig(t *testing.T) {
	env := NewEnv(t)
	p := env.StartPod(t, PodOptions{})
	waitCleanerStarted(t, p, 1)

	data := p.Exec("cat", effectiveDaemonJSON)
	var effective struct {
		Builder struct {
			GC struct {
				Policy []struct {
					All          bool   `json:"all"`
					MinFreeSpace string `json:"minFreeSpace"`
					MaxUsedSpace string `json:"maxUsedSpace"`
				} `json:"policy"`
			} `json:"gc"`
		} `json:"builder"`
	}
	if err := json.Unmarshal([]byte(data), &effective); err != nil {
		t.Fatalf("decoding %s: %v\n%s", effectiveDaemonJSON, err, data)
	}
	if len(effective.Builder.GC.Policy) == 0 {
		t.Fatalf("%s has no builder.gc.policy:\n%s", effectiveDaemonJSON, data)
	}
	rule := effective.Builder.GC.Policy[0]
	_, total := p.Disk()
	wantMinFree := total/20 + p.Reserved()
	if !rule.All {
		t.Errorf("builder.gc.policy[0].all = false, want true\n%s", data)
	}
	checkBytes := func(field, got string, want int64) {
		t.Helper()
		n, err := strconv.ParseInt(got, 10, 64)
		if err != nil {
			t.Errorf("builder.gc.policy[0].%s = %q, not a byte count", field, got)
			return
		}
		if d := n - want; d < -1 || d > 1 {
			t.Errorf("builder.gc.policy[0].%s = %d, want %d within 1 byte", field, n, want)
		}
	}
	checkBytes("minFreeSpace", rule.MinFreeSpace, wantMinFree)
	checkBytes("maxUsedSpace", rule.MaxUsedSpace, total)

	if args := dockerdArgs(t, p); !strings.Contains(args, "--config-file "+effectiveDaemonJSON) {
		t.Errorf("dockerd does not use %s: %s", effectiveDaemonJSON, args)
	}
	if mounted := p.Exec("cat", mountedDaemonJSON); mounted != DefaultDaemonJSON {
		t.Errorf("%s changed:\n got %s\nwant %s", mountedDaemonJSON, mounted, DefaultDaemonJSON)
	}
	logs := p.Logs()
	dockerdStarted := strings.Index(logs, "dockerd has been started")
	if dockerdStarted < 0 || !strings.Contains(logs[dockerdStarted:], cleanerStartedMsg) {
		t.Errorf("the log has no %s after \"dockerd has been started\":\n%s", cleanerStartedMsg, logs)
	}
	p.Stop(30 * time.Second)

	daemonJSON := strings.TrimSuffix(DefaultDaemonJSON, "}") + `,"builder":{"gc":{"enabled":false}}}`
	p2 := env.StartPod(t, PodOptions{DaemonJSON: daemonJSON})
	if got := p2.Exec("cat", effectiveDaemonJSON); got != daemonJSON {
		t.Errorf("with the customer's GC rules, %s differs from the input:\n got %s\nwant %s", effectiveDaemonJSON, got, daemonJSON)
	}
}

func TestScenarioDisabled(t *testing.T) {
	env := NewEnv(t)
	for _, podEnv := range []map[string]string{{"CLEANER_ENABLED": "false"}, {"DISABLE_CLEANER_AGENT": "1"}} {
		p := env.StartPod(t, PodOptions{Env: podEnv})
		Eventually(t, lifecycleWait, "the disabled cleaner to exit", func() bool {
			return strings.Contains(p.Logs(), `msg="cleaner is disabled"`) && !cleanerRunning(p)
		})
		if args := dockerdArgs(t, p); !strings.Contains(args, "--config-file "+mountedDaemonJSON) {
			t.Errorf("env %v: dockerd does not use %s: %s", podEnv, mountedDaemonJSON, args)
		}
		if p.Exists(effectiveDaemonJSON) {
			t.Errorf("env %v: %s exists:\n%s", podEnv, effectiveDaemonJSON, p.Exec("cat", effectiveDaemonJSON))
		}
		if logs := p.Logs(); strings.Contains(logs, "restarting") {
			t.Errorf("env %v: the disabled cleaner was restarted:\n%s", podEnv, logs)
		}
		took := p.Stop(30 * time.Second)
		logs := p.Logs()
		if strings.Contains(logs, "Stopping dind-cleaner") {
			t.Errorf("env %v: the shutdown tried to stop a cleaner that had already exited:\n%s", podEnv, logs)
		}
		if took >= 10*time.Second {
			t.Errorf("env %v: docker stop took %s, want well under the 20s shutdown timeout\n%s", podEnv, took, logs)
		}
	}
}

func TestScenarioImagesLibWithoutALibrary(t *testing.T) {
	p := NewEnv(t).StartPod(t, PodOptions{Env: map[string]string{"USE_DIND_IMAGES_LIB": "true"}})
	saveLogsOnFailure(t, p)
	waitCleanerStarted(t, p, 1)

	if args := cleanerArgs(p); !strings.Contains(args, "--data-root /var/lib/docker ") {
		t.Errorf("the cleaner does not run on the data root dockerd uses: %s", args)
	}
	if args := dockerdArgs(t, p); strings.Contains(args, "--data-root") || !strings.Contains(args, "--config-file "+effectiveDaemonJSON) {
		t.Errorf("dockerd must run on its default root with %s: %s", effectiveDaemonJSON, args)
	}
	if logs := p.Logs(); strings.Contains(logs, "restarting") || strings.Contains(logs, "cannot read the data root") {
		t.Errorf("the cleaner failed on the data root:\n%s", logs)
	}
}

func TestScenarioCleanerRestarted(t *testing.T) {
	p := NewEnv(t).StartPod(t, PodOptions{Env: map[string]string{"CLEANER_RESTART_INTERVAL_SECONDS": "2"}})
	waitCleanerStarted(t, p, 1)
	podStart := cleanerPodStart(t, p)

	p.Exec("pkill", "-9", "-x", "dind-cleaner")
	Eventually(t, 20*time.Second, "the cleaner to be restarted once", func() bool {
		logs := p.Logs()
		return strings.Count(logs, cleanerStartedMsg) == 2 && strings.Count(logs, "restarting in 2s") == 1 && cleanerRunning(p)
	})
	if restarted := cleanerPodStart(t, p); restarted != podStart {
		t.Errorf("the restarted cleaner has --pod-start %s, want %s as before the restart", restarted, podStart)
	}
}

func TestScenarioShutdownInsideTimeout(t *testing.T) {
	env := NewEnv(t)
	p := env.StartPod(t, PodOptions{})
	waitCleanerStarted(t, p, 1)

	ref := p.SeedBusybox()
	p.MustDocker("run", "-d", ref, "sleep", "3600")
	p.MustDocker("run", ref, "true")
	p.MustDocker("network", "create", "it-net")
	exportImage := p.ClassicBuild("FROM "+ref+"\nLABEL io.codefresh.operationName=\"Exporting volume data\"\n", "-t", "dind-it-export:1")
	if exportImage == "" {
		t.Fatal("the labelled build returned no image ID")
	}

	took := p.Stop(30 * time.Second)
	logs := p.Logs()
	if took >= 25*time.Second {
		t.Errorf("docker stop took %s, want under 25s\n%s", took, logs)
	}
	if code := mustHostDocker(t, "inspect", "-f", "{{.State.ExitCode}}", p.Name); code == "137" {
		t.Errorf("the pod exited with code 137, it was killed\n%s", logs)
	}
	finished := strings.Index(logs, `msg="cleaner finished"`)
	killing := strings.Index(logs, "killing DOCKERD_PID")
	if finished < 0 || killing < 0 || finished > killing {
		t.Errorf("the log does not have the cleaner's end summary before \"killing DOCKERD_PID\":\n%s", logs)
	}

	p2 := env.StartPod(t, PodOptions{Env: cleanerOff})
	if ps := p2.MustDocker("ps", "-aq"); ps != "" {
		t.Errorf("containers survived the shutdown:\n%s", ps)
	}
	if _, err := p2.Docker("image", "inspect", exportImage); err == nil {
		t.Errorf("the image labelled \"Exporting volume data\" %s survived the shutdown", exportImage)
	}
	if _, err := p2.Docker("network", "inspect", "it-net"); err == nil {
		t.Error("network it-net survived the shutdown")
	}
	statePath := statDir + "/cleaner/state.json"
	data := p2.Exec("cat", statePath)
	var state struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		t.Fatalf("decoding %s: %v\n%s", statePath, err, data)
	}
	if state.Version != 1 {
		t.Errorf("state file version = %d, want 1", state.Version)
	}
}

func TestScenarioOldCleanerFilesRemoved(t *testing.T) {
	env := NewEnv(t)
	oldFiles := []string{statDir + "/events/1", statDir + "/last_cleaned_ts", statDir + "/cleaner_agent_actions_images"}
	p := env.StartPod(t, PodOptions{Env: map[string]string{"CLEANER_ENABLED": "false"}})
	p.Exec("sh", "-c", "mkdir -p "+statDir+"/events && touch "+strings.Join(oldFiles, " "))
	p.Stop(30 * time.Second)

	p2 := env.StartPod(t, PodOptions{})
	Eventually(t, lifecycleWait, "the old cleaner's files to be deleted", func() bool {
		for _, f := range oldFiles {
			if p2.Exists(f) {
				return false
			}
		}
		return true
	})
	for _, f := range []string{"created", "last_used", "pods"} {
		if !p2.Exists(statDir + "/" + f) {
			t.Errorf("%s/%s is missing", statDir, f)
		}
	}
}
