package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/codefresh-io/dind-cleaner/internal/config"
	"github.com/codefresh-io/dind-cleaner/internal/disk"
)

func envOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertMissing(t *testing.T, path, what string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: output file %s exists or cannot be checked: %v", what, path, err)
	}
}

func TestDaemonConfigCommand(t *testing.T) {
	dir := t.TempDir()
	dataRoot := t.TempDir()
	noEnv := envOf(nil)
	daemonConfig := func(input, output string) []string {
		return []string{"daemon-config", "--input", input, "--output", output, "--data-root", dataRoot}
	}

	plain := writeFile(t, dir, "plain.json", `{"hosts":["unix:///var/run/docker.sock"]}`)
	out := filepath.Join(dir, "plain-out.json")
	var stdout bytes.Buffer
	if code := run(daemonConfig(plain, out), noEnv, &stdout); code != 0 {
		t.Fatalf("daemon-config = %d, want 0\n%s", code, stdout.String())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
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
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decoding %s: %v\n%s", out, err, data)
	}
	s, err := disk.Read(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	th, _ := config.Load(noEnv).Resolve(s.TotalBytes, s.TotalInodes)
	if len(got.Builder.GC.Policy) == 0 {
		t.Fatalf("builder.gc.policy is empty:\n%s", data)
	}
	rule := got.Builder.GC.Policy[0]
	if !rule.All {
		t.Error("builder.gc.policy[0].all = false, want true")
	}
	if want := strconv.FormatInt(s.TotalBytes, 10); rule.MaxUsedSpace != want {
		t.Errorf("maxUsedSpace = %q, want %q", rule.MaxUsedSpace, want)
	}
	if want := strconv.FormatInt(th.Space.Emergency/2+s.ReservedBytes, 10); rule.MinFreeSpace != want {
		t.Errorf("minFreeSpace = %q, want %q", rule.MinFreeSpace, want)
	}

	customerJSON := `{"builder":{"gc":{"enabled":true,"defaultKeepStorage":"10GB"}}}`
	customer := writeFile(t, dir, "customer.json", customerJSON)
	out = filepath.Join(dir, "customer-out.json")
	stdout.Reset()
	if code := run(daemonConfig(customer, out), noEnv, &stdout); code != 0 {
		t.Fatalf("daemon-config with customer GC = %d, want 0\n%s", code, stdout.String())
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != customerJSON {
		t.Errorf("output = %q, %v; want the input bytes %q", data, err, customerJSON)
	}
	if !strings.Contains(stdout.String(), "customer's GC rules") {
		t.Errorf("stdout does not mention the customer's GC rules:\n%s", stdout.String())
	}

	for name, value := range map[string]string{"CLEANER_ENABLED": "false", "DISABLE_CLEANER_AGENT": "1"} {
		out := filepath.Join(dir, "disabled-out.json")
		stdout.Reset()
		if code := run(daemonConfig(plain, out), envOf(map[string]string{name: value}), &stdout); code != 0 {
			t.Errorf("daemon-config with %s=%s = %d, want 0\n%s", name, value, code, stdout.String())
		}
		assertMissing(t, out, name+"="+value)
	}

	invalid := writeFile(t, dir, "invalid.json", `{"hosts":`)
	out = filepath.Join(dir, "invalid-out.json")
	if code := run(daemonConfig(invalid, out), noEnv, &stdout); code != 1 {
		t.Errorf("daemon-config with invalid input = %d, want 1", code)
	}
	assertMissing(t, out, "invalid input")

	out = filepath.Join(dir, "missing-root-out.json")
	args := []string{"daemon-config", "--input", plain, "--output", out, "--data-root", filepath.Join(dir, "missing")}
	if code := run(args, noEnv, &stdout); code != 1 {
		t.Errorf("daemon-config with a missing data root = %d, want 1", code)
	}
	assertMissing(t, out, "missing data root")
}

func TestRunDisabledExitsZero(t *testing.T) {
	dataRoot := t.TempDir()
	env := envOf(map[string]string{"CLEANER_ENABLED": "false"})
	var stdout bytes.Buffer
	args := []string{"run", "--data-root", dataRoot, "--stat-dir", filepath.Join(dataRoot, "dind-volume"), "--pod-start", "1700000000"}
	if code := run(args, env, &stdout); code != 0 {
		t.Fatalf("run = %d, want 0\n%s", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "cleaner is disabled") {
		t.Errorf("stdout does not say the cleaner is disabled:\n%s", stdout.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"images"}} {
		var stdout bytes.Buffer
		if code := run(args, envOf(nil), &stdout); code != 2 {
			t.Errorf("run(%q) = %d, want 2", args, code)
		}
		if !strings.Contains(stdout.String(), "Usage: dind-cleaner") {
			t.Errorf("run(%q) printed no usage:\n%s", args, stdout.String())
		}
	}
}
