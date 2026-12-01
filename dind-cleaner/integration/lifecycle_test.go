//go:build integration

// Scenarios for the cleaner's life in a dind container: the generated daemon.json, and
// how run.sh starts, restarts and stops the cleaner.

package integration

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	generatedDaemonJSON = "/run/dind-cleaner/daemon.json"
	mountedDaemonJSON   = "/etc/docker/daemon.json"
	statDir             = "/var/lib/docker/dind-volume"
	cleanerStartedMsg   = `msg="cleaner started"`
	lifecycleWait       = 30 * time.Second
)

func waitCleanerStarted(t *testing.T, dind *DindContainer) {
	t.Helper()
	Eventually(t, lifecycleWait, "the cleaner's start summary", func() bool {
		return strings.Contains(dind.Logs(), cleanerStartedMsg)
	})
}

func processArgs(dind *DindContainer) []string {
	dind.t.Helper()
	return strings.Split(dind.Exec("ps", "-o", "args"), "\n")
}

func dockerdArgs(t *testing.T, dind *DindContainer) string {
	t.Helper()
	for _, args := range processArgs(dind) {
		if strings.HasPrefix(args, "dockerd ") {
			return args
		}
	}
	t.Fatalf("dind container %s runs no dockerd:\n%s", dind.Name, strings.Join(processArgs(dind), "\n"))
	return ""
}

func cleanerArgs(dind *DindContainer) string {
	for _, args := range processArgs(dind) {
		if strings.HasPrefix(args, "dind-cleaner ") {
			return args
		}
	}
	return ""
}

func isCleanerRunning(dind *DindContainer) bool {
	return cleanerArgs(dind) != ""
}

func cleanerPodStart(t *testing.T, dind *DindContainer) string {
	t.Helper()
	args := cleanerArgs(dind)
	fields := strings.Fields(args)
	for i, name := range fields {
		if name == "--pod-start" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	t.Fatalf("dind container %s: no dind-cleaner process with --pod-start: %q", dind.Name, args)
	return ""
}

func TestScenarioGeneratedDaemonConfig(t *testing.T) {
	env := NewEnv(t)
	dind := env.StartDindContainer(t, DindContainerOptions{})
	waitCleanerStarted(t, dind)

	data := dind.Exec("cat", generatedDaemonJSON)
	var generated struct {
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
	if err := json.Unmarshal([]byte(data), &generated); err != nil {
		t.Fatalf("decoding %s: %v\n%s", generatedDaemonJSON, err, data)
	}
	if len(generated.Builder.GC.Policy) == 0 {
		t.Fatalf("%s has no builder.gc.policy:\n%s", generatedDaemonJSON, data)
	}
	rule := generated.Builder.GC.Policy[0]
	_, total := dind.Disk()
	wantMinFree := total/20 + dind.Reserved()
	if !rule.All {
		t.Errorf("builder.gc.policy[0].all = false, want true\n%s", data)
	}
	checkBytes := func(field, got string, want int64) {
		t.Helper()
		value, err := strconv.ParseInt(got, 10, 64)
		if err != nil {
			t.Errorf("builder.gc.policy[0].%s = %q, not a byte count", field, got)
			return
		}
		if diff := value - want; diff < -1 || diff > 1 {
			t.Errorf("builder.gc.policy[0].%s = %d, want %d within 1 byte", field, value, want)
		}
	}
	checkBytes("minFreeSpace", rule.MinFreeSpace, wantMinFree)
	checkBytes("maxUsedSpace", rule.MaxUsedSpace, total)

	if args := dockerdArgs(t, dind); !strings.Contains(args, "--config-file "+generatedDaemonJSON) {
		t.Errorf("dockerd does not use %s: %s", generatedDaemonJSON, args)
	}
	if mounted := dind.Exec("cat", mountedDaemonJSON); mounted != DefaultDaemonJSON {
		t.Errorf("%s changed:\n got %s\nwant %s", mountedDaemonJSON, mounted, DefaultDaemonJSON)
	}
	logs := dind.Logs()
	dockerdStarted := strings.Index(logs, "dockerd has been started")
	if dockerdStarted < 0 || !strings.Contains(logs[dockerdStarted:], cleanerStartedMsg) {
		t.Errorf("the log has no %s after \"dockerd has been started\":\n%s", cleanerStartedMsg, logs)
	}
	dind.Stop(30 * time.Second)

	daemonJSON := strings.TrimSuffix(DefaultDaemonJSON, "}") + `,"builder":{"gc":{"enabled":false}}}`
	dind2 := env.StartDindContainer(t, DindContainerOptions{DaemonJSON: daemonJSON})
	if got := dind2.Exec("cat", generatedDaemonJSON); got != daemonJSON {
		t.Errorf("with the customer's GC rules, %s differs from the input:\n got %s\nwant %s", generatedDaemonJSON, got, daemonJSON)
	}
}

func TestScenarioDisabled(t *testing.T) {
	env := NewEnv(t)
	for _, dindEnv := range []map[string]string{cleanerOff} {
		dind := env.StartDindContainer(t, DindContainerOptions{Env: dindEnv})
		Eventually(t, lifecycleWait, "the disabled cleaner to exit", func() bool {
			return strings.Contains(dind.Logs(), `msg="cleaner is disabled"`) && !isCleanerRunning(dind)
		})
		if args := dockerdArgs(t, dind); !strings.Contains(args, "--config-file "+mountedDaemonJSON) {
			t.Errorf("env %v: dockerd does not use %s: %s", dindEnv, mountedDaemonJSON, args)
		}
		if dind.Exists(generatedDaemonJSON) {
			t.Errorf("env %v: %s exists:\n%s", dindEnv, generatedDaemonJSON, dind.Exec("cat", generatedDaemonJSON))
		}
		if logs := dind.Logs(); strings.Contains(logs, "restarting") {
			t.Errorf("env %v: the disabled cleaner was restarted:\n%s", dindEnv, logs)
		}
		took := dind.Stop(30 * time.Second)
		logs := dind.Logs()
		if strings.Contains(logs, "Stopping dind-cleaner") {
			t.Errorf("env %v: the shutdown tried to stop a cleaner that had already exited:\n%s", dindEnv, logs)
		}
		if took >= 10*time.Second {
			t.Errorf("env %v: docker stop took %s, want well under the 20s shutdown timeout\n%s", dindEnv, took, logs)
		}
	}
}

func TestScenarioImagesLibWithoutALibrary(t *testing.T) {
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{Env: map[string]string{"USE_DIND_IMAGES_LIB": "true"}})
	saveLogsOnFailure(t, dind)
	waitCleanerStarted(t, dind)

	if args := cleanerArgs(dind); !strings.Contains(args, "--data-root /var/lib/docker ") {
		t.Errorf("the cleaner does not run on the data root dockerd uses: %s", args)
	}
	if args := dockerdArgs(t, dind); strings.Contains(args, "--data-root") || !strings.Contains(args, "--config-file "+generatedDaemonJSON) {
		t.Errorf("dockerd must run on its default root with %s: %s", generatedDaemonJSON, args)
	}
	if logs := dind.Logs(); strings.Contains(logs, "restarting") || strings.Contains(logs, "cannot read the data root") {
		t.Errorf("the cleaner failed on the data root:\n%s", logs)
	}
}

func TestScenarioCleanerRestarted(t *testing.T) {
	dind := NewEnv(t).StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_RESTART_INTERVAL_SECONDS": "2"}})
	waitCleanerStarted(t, dind)
	podStart := cleanerPodStart(t, dind)

	dind.Exec("pkill", "-9", "-x", "dind-cleaner")
	Eventually(t, 20*time.Second, "the cleaner to be restarted once", func() bool {
		logs := dind.Logs()
		return strings.Count(logs, cleanerStartedMsg) == 2 && strings.Count(logs, "restarting in 2s") == 1 && isCleanerRunning(dind)
	})
	if restarted := cleanerPodStart(t, dind); restarted != podStart {
		t.Errorf("the restarted cleaner has --pod-start %s, want %s as before the restart", restarted, podStart)
	}
}

func TestScenarioShutdownInsideTimeout(t *testing.T) {
	env := NewEnv(t)
	dind := env.StartDindContainer(t, DindContainerOptions{})
	waitCleanerStarted(t, dind)

	ref := dind.SeedBusybox()
	dind.MustDocker("run", "-d", ref, "sleep", "3600")
	dind.MustDocker("run", ref, "true")
	dind.MustDocker("network", "create", "test-net")
	exportImage := dind.ClassicBuild("FROM "+ref+"\nLABEL io.codefresh.operationName=\"Exporting volume data\"\n", "-t", "dind-test-export:1")
	if exportImage == "" {
		t.Fatal("the labelled build returned no image ID")
	}

	took := dind.Stop(30 * time.Second)
	logs := dind.Logs()
	if took >= 25*time.Second {
		t.Errorf("docker stop took %s, want under 25s\n%s", took, logs)
	}
	if code := mustHostDocker(t, "inspect", "-f", "{{.State.ExitCode}}", dind.Name); code == "137" {
		t.Errorf("the dind container exited with code 137, it was killed\n%s", logs)
	}
	finished := strings.Index(logs, `msg="cleaner finished"`)
	killing := strings.Index(logs, "killing DOCKERD_PID")
	if finished < 0 || killing < 0 || finished > killing {
		t.Errorf("the log does not have the cleaner's end summary before \"killing DOCKERD_PID\":\n%s", logs)
	}

	dind2 := env.StartDindContainer(t, DindContainerOptions{Env: cleanerOff})
	if containers := dind2.MustDocker("ps", "-aq"); containers != "" {
		t.Errorf("containers survived the shutdown:\n%s", containers)
	}
	if _, err := dind2.Docker("image", "inspect", exportImage); err == nil {
		t.Errorf("the image labelled \"Exporting volume data\" %s survived the shutdown", exportImage)
	}
	if _, err := dind2.Docker("network", "inspect", "test-net"); err == nil {
		t.Error("network test-net survived the shutdown")
	}
	statePath := statDir + "/cleaner/state.json"
	data := dind2.Exec("cat", statePath)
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
	dind := env.StartDindContainer(t, DindContainerOptions{Env: map[string]string{"CLEANER_DISABLED": "true"}})
	dind.Exec("sh", "-c", "mkdir -p "+statDir+"/events && touch "+strings.Join(oldFiles, " "))
	dind.Stop(30 * time.Second)

	dind2 := env.StartDindContainer(t, DindContainerOptions{})
	Eventually(t, lifecycleWait, "the old cleaner's files to be deleted", func() bool {
		for _, name := range oldFiles {
			if dind2.Exists(name) {
				return false
			}
		}
		return true
	})
	for _, name := range []string{"created", "last_used", "pods"} {
		if !dind2.Exists(statDir + "/" + name) {
			t.Errorf("%s/%s is missing", statDir, name)
		}
	}
}
