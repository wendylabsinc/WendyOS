//go:build darwin && !ios

package commands

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func TestInstallPlanPartialInventory(t *testing.T) {
	path := t.TempDir()
	t.Setenv("PATH", path)
	const script = `#!/bin/sh
case "$*" in
 "list external physical") echo "/dev/disk90 (external, physical):" ;;
 "list internal physical") exit 1 ;;
 "info /dev/disk90") echo "Disk Size: 31.9 GB (31,914,983,424 Bytes)" ;;
 *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(path, "diskutil"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	serveManifests(t, map[string]string{
		"manifests/master.json": `{"devices":{"raspberry-pi-5":{"latest":"1.0.0","manifest_path":"manifests/pi.json"}}}`,
		"manifests/pi.json":     `{"versions":{"1.0.0":{"path":"pi.img","size_bytes":1024}}}`,
	})
	var stdout, stderr bytes.Buffer
	cmd := newOSInstallPlanCmd()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--device-type", "raspberry-pi-5", "--drive", "/dev/disk90"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	const warning = "failed to list internal physical disks"
	var plan onboarding.Plan
	if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil || plan.Target == nil || plan.Target.ID != "/dev/disk90" || !strings.Contains(stderr.String(), warning) {
		t.Fatalf("stdout = %q, stderr = %q, error = %v", stdout.String(), stderr.String(), err)
	}

	stderr.Reset()
	plan.Target.ID = "/dev/disk92" // A built-in reader missing from partial inventory.
	ctx := installjobs.WithInventoryWarnings(t.Context(), &stderr)
	if _, err := installjobs.Probe(ctx, &onboarding.Job{Plan: &plan}); err == nil || !strings.Contains(stderr.String(), warning) {
		t.Fatalf("probe error = %v, stderr = %q", err, stderr.String())
	}
}
