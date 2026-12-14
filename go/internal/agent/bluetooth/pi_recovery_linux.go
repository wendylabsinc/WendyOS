//go:build linux

package bluetooth

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/board"
	"github.com/wendylabsinc/wendy/go/internal/agent/btradio"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// PiRecovery belongs to one serial BLE supervisor. A hung Pi 4 UART can
// still report Powered=true while every advertising command times out.
// Never infer that condition from the BlueZ registration error alone.
type PiRecovery struct {
	first, last time.Time
	prev        hciSample
	failures    int
}

type hciSample struct {
	address                    string
	commands, events, received uint32
}

func (r *PiRecovery) stalled(now time.Time, s hciSample) bool {
	// The supervisor retries after five seconds. A long gap, controller
	// replacement, counter reset or any reply invalidates the evidence.
	if r.failures == 0 || now.Sub(r.last) > 15*time.Second ||
		s.address != r.prev.address || s.commands <= r.prev.commands ||
		s.received != r.prev.received || s.events != r.prev.events {
		*r = PiRecovery{first: now}
	}
	r.last, r.prev = now, s
	r.failures++
	return r.failures >= 10 && now.Sub(r.first) >= time.Minute
}

// Observe runs after provider teardown and before the normal retry delay.
func (r *PiRecovery) Observe(ctx context.Context, registrationFailed bool, logger *zap.Logger) {
	if !registrationFailed || ctx.Err() != nil || !slices.Contains(board.Detect().Compatible, "raspberrypi,4-model-b") {
		*r = PiRecovery{}
		return
	}
	if _, err := os.Stat("/run/wendy-ble-recovery"); !errors.Is(err, os.ErrNotExist) {
		*r = PiRecovery{}
		return
	}
	r.observe(ctx, logger, time.Now(), idlePrimaryController, rebindPi)
}

func (r *PiRecovery) observe(ctx context.Context, logger *zap.Logger, now time.Time, sample func() (hciSample, error), rebind func(hciSample) error) {
	s, err := sample()
	if err != nil {
		*r = PiRecovery{}
		return
	}
	if !r.stalled(now, s) {
		return
	}
	*r = PiRecovery{}
	// Serialize with both the management and mesh advertisers. Waiters must
	// still be able to cancel while the controller is being re-enumerated.
	err = btradio.WithAdvertisement(ctx, func() error {
		current, err := sample()
		if err != nil || current != s || ctx.Err() != nil {
			return nil
		}
		logger.Warn("BLE controller did not respond during repeated advertisement attempts", zap.Uint32("commands", s.commands), zap.Uint32("events", s.events))
		if err := rebind(s); err != nil {
			return err
		}
		logger.Info("Reattached Pi Bluetooth controller, awaiting BLE setup")
		return nil
	})
	if err != nil && ctx.Err() == nil {
		logger.Warn("Pi Bluetooth recovery did not complete", zap.Error(err))
	}
}

func rebindPi(s hciSample) error {
	// systemd owns the critical section even if the Agent exits. Bound
	// the wait independently and never cancel between unbind and bind.
	wait, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(wait, "/usr/bin/systemd-run", "--wait", "--collect",
		"--unit=wendy-ble-recovery", "--expand-environment=no",
		"--property=RuntimeMaxSec=30s", "--property=TimeoutStopSec=5s",
		"/bin/sh", "-c", piRebind, "wendy-ble-recovery", s.address, strconv.FormatUint(uint64(s.received), 10))
	return cmd.Run()
}

//go:embed pi_rebind.sh
var piRebind string

// Read kernel counters without sending commands to the controller. Include
// pending connections, which the normal link watcher intentionally filters out.
func idlePrimaryController() (hciSample, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.BTPROTO_HCI)
	if err != nil {
		return hciSample{}, err
	}
	defer unix.Close(fd)
	info := make([]byte, hciDevInfoSize) // dev_id = 0
	if err := hciIoctl(fd, hciGetDevInfo, info); err != nil {
		return hciSample{}, err
	}
	list := make([]byte, hciConnListHdrSize+hciConnInfoSize)
	binary.LittleEndian.PutUint16(list[2:], 1)
	if err := hciIoctl(fd, hciGetConnList, list); err != nil {
		return hciSample{}, err
	}
	return controllerSample(info, list)
}

func controllerSample(info, list []byte) (hciSample, error) {
	if binary.LittleEndian.Uint16(list[2:]) != 0 {
		return hciSample{}, errors.New("Bluetooth controller in use")
	}
	// Linux struct hci_dev_info.stat starts at byte 52 (cmd_tx, evt_rx,
	// byte_rx are at offsets 8, 12 and 32 within struct hci_dev_stats).
	return hciSample{
		address:  bdaddrString(info[10:16]),
		commands: binary.LittleEndian.Uint32(info[60:]),
		events:   binary.LittleEndian.Uint32(info[64:]),
		received: binary.LittleEndian.Uint32(info[84:]),
	}, nil
}
