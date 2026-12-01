//go:build integration

// Checks the test environment itself: the disk, the storage driver, and that
// the data root survives from one dind container to the next.

package integration

import (
	"strings"
	"testing"
	"time"
)

func TestEnvironmentSmoke(t *testing.T) {
	env := NewEnv(t)
	off := cleanerOff
	dind := env.StartDindContainer(t, DindContainerOptions{Env: off})

	free, total := dind.Disk()
	if total < 850<<20 || total > 1<<30 {
		t.Errorf("data root total = %d bytes, want between %d and %d", total, int64(850<<20), int64(1<<30))
	}
	if free > total {
		t.Errorf("data root free = %d bytes, more than total %d", free, total)
	}
	if mounts := dind.Exec("cat", "/proc/mounts"); !strings.Contains(mounts, " /var/lib/docker ext4 ") {
		t.Errorf("/var/lib/docker is not an ext4 mount:\n%s", mounts)
	}
	if driver := dind.MustDocker("info", "--format", "{{.Driver}}"); driver != "overlay2" {
		t.Errorf("storage driver = %q, want overlay2", driver)
	}

	ref := dind.SeedBusybox()
	dind.MustDocker("run", "--rm", ref, "true")
	dind.ImportImage("filler:1", fillerMiB)
	free2, _ := dind.Disk()
	if free-free2 < 35<<20 {
		t.Errorf("importing a %d MiB image used %d bytes, want at least %d", fillerMiB, free-free2, int64(35<<20))
	}

	if took := dind.Stop(30 * time.Second); took >= 30*time.Second {
		t.Errorf("docker stop took %s, want under 30s\n%s", took, dind.Logs())
	}

	dind2 := env.StartDindContainer(t, DindContainerOptions{Env: off})
	if _, err := dind2.Docker("image", "inspect", "filler:1"); err != nil {
		t.Errorf("filler:1 is missing in the second dind container, the data root did not survive: %v", err)
	}
}
