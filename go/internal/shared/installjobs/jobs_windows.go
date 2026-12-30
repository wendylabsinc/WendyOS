//go:build windows

package installjobs

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/env"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/winusb"
)

func listInstallJobRecoveryDevices() ([]rcm.RecoveryDevice, error) {
	devices, err := winusb.ListDevices()
	if err != nil {
		return nil, err
	}
	var out []rcm.RecoveryDevice
	for _, d := range devices {
		if d.IsThor() || d.IsT234() {
			out = append(out, d.RecoveryDevice())
		}
	}
	return out, nil
}

func installJobDriveIdentity(ctx context.Context, path string) (string, error) {
	prefix := `\\.\PhysicalDrive`
	if !strings.HasPrefix(path, prefix) {
		return "", fmt.Errorf("invalid physical drive path")
	}
	n, err := strconv.Atoi(strings.TrimPrefix(path, prefix))
	if err != nil || n < 0 {
		return "", fmt.Errorf("invalid physical drive number")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	script := fmt.Sprintf("Get-Disk -Number %d | Select-Object SerialNumber,UniqueId,Path | ConvertTo-Json -Compress", n)
	b, err := exec.CommandContext(ctx, env.PowershellExe(), "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("Get-Disk returned no drive identity")
	}
	return strings.TrimSpace(string(b)), nil
}
