package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
	if code := dispatch(daemonConfig(plain, out), noEnv, &stdout); code != 0 {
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
	stat, err := disk.Read(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(noEnv)
	thresholds, _ := cfg.Resolve(stat.TotalBytes, stat.TotalInodes)
	if len(got.Builder.GC.Policy) == 0 {
		t.Fatalf("builder.gc.policy is empty:\n%s", data)
	}
	rule := got.Builder.GC.Policy[0]
	if !rule.All {
		t.Error("builder.gc.policy[0].all = false, want true")
	}
	if want := strconv.FormatInt(stat.TotalBytes, 10); rule.MaxUsedSpace != want {
		t.Errorf("maxUsedSpace = %q, want %q", rule.MaxUsedSpace, want)
	}
	if want := strconv.FormatInt(thresholds.Space.Emergency/2+stat.ReservedBytes, 10); rule.MinFreeSpace != want {
		t.Errorf("minFreeSpace = %q, want %q", rule.MinFreeSpace, want)
	}

	customerJSON := `{"builder":{"gc":{"enabled":true,"defaultKeepStorage":"10GB"}}}`
	customer := writeFile(t, dir, "customer.json", customerJSON)
	out = filepath.Join(dir, "customer-out.json")
	stdout.Reset()
	if code := dispatch(daemonConfig(customer, out), noEnv, &stdout); code != 0 {
		t.Fatalf("daemon-config with customer GC = %d, want 0\n%s", code, stdout.String())
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != customerJSON {
		t.Errorf("output = %q, %v; want the input bytes %q", data, err, customerJSON)
	}
	if !strings.Contains(stdout.String(), "customer's GC rules") {
		t.Errorf("stdout does not mention the customer's GC rules:\n%s", stdout.String())
	}

	dryRun := envOf(map[string]string{"CLEANER_DRY_RUN": "1"})
	out = filepath.Join(dir, "dry-run-out.json")
	stdout.Reset()
	if code := dispatch(daemonConfig(plain, out), dryRun, &stdout); code != 0 {
		t.Fatalf("daemon-config in dry run = %d, want 0\n%s", code, stdout.String())
	}
	assertMissing(t, out, "dry run")
	for _, want := range []string{"would add the BuildKit GC backstop", "minFreeSpace", rule.MinFreeSpace} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("dry-run stdout does not contain %q:\n%s", want, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "docker.sock") {
		t.Errorf("dry-run stdout shows more of daemon.json than the added section:\n%s", stdout.String())
	}

	out = filepath.Join(dir, "dry-run-customer-out.json")
	stdout.Reset()
	if code := dispatch(daemonConfig(customer, out), dryRun, &stdout); code != 0 {
		t.Fatalf("daemon-config in dry run with customer GC = %d, want 0\n%s", code, stdout.String())
	}
	assertMissing(t, out, "dry run with customer GC")
	if !strings.Contains(stdout.String(), "customer's GC rules") || strings.Contains(stdout.String(), "defaultKeepStorage") {
		t.Errorf("dry-run stdout must mention the customer's GC rules without showing them:\n%s", stdout.String())
	}

	for name, value := range map[string]string{"CLEANER_ENABLED": "false", "DISABLE_CLEANER_AGENT": "1"} {
		out := filepath.Join(dir, "disabled-out.json")
		stdout.Reset()
		if code := dispatch(daemonConfig(plain, out), envOf(map[string]string{name: value}), &stdout); code != 0 {
			t.Errorf("daemon-config with %s=%s = %d, want 0\n%s", name, value, code, stdout.String())
		}
		assertMissing(t, out, name+"="+value)
	}

	invalid := writeFile(t, dir, "invalid.json", `{"hosts":`)
	out = filepath.Join(dir, "invalid-out.json")
	if code := dispatch(daemonConfig(invalid, out), noEnv, &stdout); code != 1 {
		t.Errorf("daemon-config with invalid input = %d, want 1", code)
	}
	assertMissing(t, out, "invalid input")

	out = filepath.Join(dir, "missing-root-out.json")
	args := []string{"daemon-config", "--input", plain, "--output", out, "--data-root", filepath.Join(dir, "missing")}
	if code := dispatch(args, noEnv, &stdout); code != 1 {
		t.Errorf("daemon-config with a missing data root = %d, want 1", code)
	}
	assertMissing(t, out, "missing data root")
}

func TestRunDisabledExitsZero(t *testing.T) {
	dataRoot := t.TempDir()
	env := envOf(map[string]string{"CLEANER_ENABLED": "false"})
	for _, podStart := range [][]string{{"--pod-start", "1700000000"}, nil, {"--pod-start", "soon"}} {
		var stdout bytes.Buffer
		args := append([]string{"run", "--data-root", dataRoot, "--stat-dir", filepath.Join(dataRoot, "dind-volume")}, podStart...)
		if code := dispatch(args, env, &stdout); code != 0 {
			t.Fatalf("run %q = %d, want 0\n%s", args, code, stdout.String())
		}
		if !strings.Contains(stdout.String(), "cleaner is disabled") {
			t.Errorf("run %q: stdout does not say the cleaner is disabled:\n%s", args, stdout.String())
		}
	}
}

func TestRunNeedsPodStart(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "missing")
	for _, tc := range []struct {
		name, want string
		flag       []string
	}{
		{"missing", "--pod-start is required", nil},
		{"empty", "--pod-start is required", []string{"--pod-start", ""}},
		{"not a number", `--pod-start "soon" is not a positive whole number`, []string{"--pod-start", "soon"}},
		{"zero", `--pod-start "0" is not a positive whole number`, []string{"--pod-start", "0"}},
		{"negative", `--pod-start "-5" is not a positive whole number`, []string{"--pod-start=-5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			args := append([]string{"run", "--data-root", missingRoot}, tc.flag...)
			if code := dispatch(args, envOf(nil), &stdout); code != 2 {
				t.Errorf("run %q = %d, want 2\n%s", args, code, stdout.String())
			}
			out := stdout.String()
			if !strings.Contains(out, tc.want) || !strings.Contains(out, "Usage: dind-cleaner") {
				t.Errorf("run %q printed no %q and usage:\n%s", args, tc.want, out)
			}
			if strings.Contains(out, "cannot read the data root") {
				t.Errorf("run %q went on after the usage error:\n%s", args, out)
			}
		})
	}
}

func TestParsePodStart(t *testing.T) {
	got, err := parsePodStart("1700000000")
	if err != nil || !got.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("parsePodStart(1700000000) = %v, %v, want %v", got, err, time.Unix(1700000000, 0))
	}
	for _, value := range []string{"", "0", "-1", "1.5", "17e8", " 1700000000"} {
		if _, err := parsePodStart(value); err == nil {
			t.Errorf("parsePodStart(%q) returned no error", value)
		}
	}
}

func TestFlagErrors(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"run", "--no-such-flag"},
		{"run", "--pod-start", "1700000000", "extra"},
		{"daemon-config", "--input", filepath.Join(dir, "in.json")},
		{"daemon-config", "--output", filepath.Join(dir, "out.json"), "extra"},
		{"daemon-config", "--no-such-flag"},
	} {
		var stdout bytes.Buffer
		if code := dispatch(args, envOf(nil), &stdout); code != 2 {
			t.Errorf("run %q = %d, want 2\n%s", args, code, stdout.String())
		}
		if !strings.Contains(stdout.String(), "Usage: dind-cleaner") {
			t.Errorf("run %q printed no usage:\n%s", args, stdout.String())
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"images"}} {
		var stdout bytes.Buffer
		if code := dispatch(args, envOf(nil), &stdout); code != 2 {
			t.Errorf("dispatch(%q) = %d, want 2", args, code)
		}
		if !strings.Contains(stdout.String(), "Usage: dind-cleaner") {
			t.Errorf("dispatch(%q) printed no usage:\n%s", args, stdout.String())
		}
	}
}

func TestLoadUsageStartsEmptyOnAnUnusableStateFile(t *testing.T) {
	path := writeFile(t, t.TempDir(), "state.json", `{"version":`)
	var logged bytes.Buffer
	usageLog, meta := loadUsage(path, slog.New(slog.NewTextHandler(&logged, nil)))
	if usageLog == nil {
		t.Fatal("no usage log returned for an unusable state file")
	}
	if view := usageLog.View(); len(view.Images) != 0 || len(view.Volumes) != 0 || meta.IsFound {
		t.Errorf("usage log = %+v, meta = %+v; want an empty log and no state found", view, meta)
	}
	if !strings.Contains(logged.String(), "starting empty") {
		t.Errorf("the failure is not logged:\n%s", logged.String())
	}
}
