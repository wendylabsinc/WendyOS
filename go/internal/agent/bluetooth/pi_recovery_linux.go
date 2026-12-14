//go:build linux

package bluetooth

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/board"
)

func piRecoverySupported(index int, b board.Info) bool {
	return index == 0 && b.IsRaspberryPi() &&
		(slices.Contains(b.Compatible, "raspberrypi,4-model-b") || slices.Contains(b.Compatible, "raspberrypi,5-model-b"))
}

// Only the two onboard UART configurations have a recovery handler. The
// service verifies the actual binding again before touching the driver.
func controllerRecovery(index int) func(hciSample) error {
	if !piRecoverySupported(index, board.Detect()) {
		return nil
	}
	if _, err := os.Stat("/run/wendy-ble-recovery"); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return rebindPi
}

func rebindPi(s hciSample) error {
	// systemd owns the critical section even if the Agent exits. Bound
	// the wait independently and never cancel between unbind and bind.
	wait, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(wait, "/usr/bin/systemd-run", "--wait", "--collect",
		"--unit=wendy-ble-recovery", "--expand-environment=no",
		"--property=RuntimeMaxSec=30s", "--property=TimeoutStopSec=5s",
		"/bin/sh", "-c", piRebind, "wendy-ble-recovery", s.address, strconv.FormatUint(uint64(s.received), 10),
		strconv.FormatInt(int64(int32(s.received)), 10))
	return cmd.Run()
}

//go:embed pi_rebind.sh
var piRebind string
