//go:build darwin || linux || windows

package commands

import (
	"strings"
	"testing"
)

func TestInstallJobCommandsHaveNoInteractiveFallback(t *testing.T) {
	cmd := newOSInstallCmd()
	for _, sub := range []string{"start", "status", "resume", "__worker"} {
		found, _, err := cmd.Find([]string{"jobs", sub})
		if err != nil || found.Name() != sub {
			t.Fatalf("missing jobs %s", sub)
		}
		if found.RunE == nil {
			t.Fatalf("jobs %s has no execution handler", sub)
		}
	}
	hooks := installationJobHooks()
	if hooks.Ready == nil || hooks.Launch == nil || hooks.Probe == nil || hooks.Verify == nil {
		t.Fatal("installer missing privilege, launcher, probe or verification operation")
	}
	backend := installationJobBackend()
	if backend.Plan == nil || backend.Drives == nil || backend.Start == nil || backend.Status == nil || backend.Resume == nil {
		t.Fatal("incomplete job backend")
	}
	status := newOSInstallJobsCmd()
	status.SetArgs([]string{"status", "--job-root", t.TempDir(), "--job-id", "../../outside"})
	if err := status.Execute(); err == nil || !strings.Contains(err.Error(), "invalid installation job ID") {
		t.Fatalf("status accepted path as job ID: %v", err)
	}
}
