//go:build darwin || linux

package installjobs

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
)

func listInstallJobRecoveryDevices() ([]rcm.RecoveryDevice, error) { return rcm.ListRecoveryDevices() }

func installJobDriveIdentity(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.CommandContext(ctx, "diskutil", "info", path)
	} else {
		cmd = exec.CommandContext(ctx, "lsblk", "--nodeps", "--noheadings", "--output", "SERIAL,WWN", path)
	}
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("reading drive identity: %w", err)
	}
	if runtime.GOOS == "darwin" {
		// Retain stable device fields only. Mount state and free space change
		// between preparation and the final pre-write probe.
		var identity []string
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			for _, key := range []string{"Device / Media Name:", "Device Location:", "Protocol:", "Disk / Partition UUID:", "Media UUID:", "Device Tree Path:", "Serial Number:"} {
				if strings.HasPrefix(line, key) {
					identity = append(identity, line)
					break
				}
			}
		}
		if len(identity) == 0 {
			return "", fmt.Errorf("diskutil returned no target identity")
		}
		return strings.Join(identity, "; "), nil
	}
	identity := strings.TrimSpace(string(b))
	if identity == "" {
		return "No hardware serial exposed; identity is limited to drive path, model, capacity and removable status.", nil
	}
	return "Serial/WWN: " + identity, nil
}
