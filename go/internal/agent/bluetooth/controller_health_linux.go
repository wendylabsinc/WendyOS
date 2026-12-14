//go:build linux

package bluetooth

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/btradio"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

type hciSample struct {
	index                      int
	address                    string
	commands, events, received uint32
	busy                       bool
}

const (
	stallSamples = 10
	// ControllerCheckInterval gives the kernel time to send a command and
	// report its completion without blocking the provider.
	ControllerCheckInterval = 7 * time.Second
)

// ControllerHealth tracks silence on one adapter. Only Check, used by a
// running provider, can send a probe. Registration retries supply their own
// command traffic and must never count probe attempts toward a rebind.
type ControllerHealth struct {
	first, last           time.Time
	quietSince, lastProbe time.Time
	probeCommands         uint32
	awaiting              bool
	misses                int
	prev                  hciSample
	samples               int
	stalled               bool
}

func (h *ControllerHealth) update(now time.Time, s hciSample) bool {
	// Confirmed stalls use a longer retry interval. A late sample before
	// confirmation must never join two unrelated failures.
	gap := 15 * time.Second
	if h.stalled {
		gap = 90 * time.Second
	}
	if h.samples == 0 || now.Sub(h.last) > gap || s.index != h.prev.index ||
		s.address != h.prev.address || s.commands < h.prev.commands ||
		s.received != h.prev.received || s.events != h.prev.events {
		*h = ControllerHealth{first: now, quietSince: now}
	} else if !h.stalled && s.commands == h.prev.commands {
		// An idle interval invalidates the passive command streak, but
		// the controller has still been quiet since the last RX.
		h.first, h.samples = now, 0
	}
	h.last, h.prev = now, s
	h.samples++
	h.stalled = h.stalled || (h.samples >= stallSamples && now.Sub(h.first) >= time.Minute)
	return h.stalled
}

func stallError(index int) error {
	return fmt.Errorf("Bluetooth controller hci%d unresponsive (commands sent without replies)", index)
}

// Check is for a running provider. A stale controller degrades status only.
// It must never tear down the provider or authorize hardware recovery.
func (h *ControllerHealth) Check(ctx context.Context, index int) error {
	s, err := readController(index)
	if err != nil {
		// Losing the ability to sample is not evidence of recovery.
		if h.stalled && index == h.prev.index {
			return stallError(index)
		}
		*h = ControllerHealth{}
		return nil
	}
	if h.check(ctx, time.Now(), s, probeController) {
		return stallError(index)
	}
	return nil
}

// Allow a full sampling interval for each reply. Any received byte or
// event proves that the receive path works, even an unrelated event.
// A successful socket write only queues a command. Wait for TX progress
// before counting a miss or sending another query.
func (h *ControllerHealth) check(ctx context.Context, now time.Time, s hciSample, probe func(int) error) bool {
	h.update(now, s)
	if now.Sub(h.quietSince) < time.Minute || ctx.Err() != nil {
		return h.stalled
	}
	if h.awaiting {
		if s.commands == h.probeCommands || now.Sub(h.lastProbe) < ControllerCheckInterval {
			return h.stalled
		}
		h.awaiting = false
		h.misses++
		if h.misses >= 3 {
			h.stalled = true
		}
	}
	// Back off after diagnosis or a local socket failure. Keep checking
	// for recovery even when there is no other command traffic.
	if !h.lastProbe.IsZero() && (h.stalled || h.misses == 0) && now.Sub(h.lastProbe) < time.Minute {
		return h.stalled
	}
	h.lastProbe = now
	if err := probe(s.index); err != nil {
		h.misses = 0
		return h.stalled
	}
	h.probeCommands = s.commands
	h.awaiting = true
	return h.stalled
}

// Read Local Version Information (0x1001) asks the controller for its
// version without changing settings or transmitting over the air. Use
// Linux's normal HCI command queue. Never wait for I/O on the scan loop.
func probeController(index int) error {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.BTPROTO_HCI)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Bind(fd, &unix.SockaddrHCI{Dev: uint16(index), Channel: unix.HCI_CHANNEL_RAW}); err != nil {
		return err
	}
	return unix.Send(fd, []byte{0x01, 0x01, 0x10, 0x00}, unix.MSG_DONTWAIT)
}

// RegistrationMonitor spans serial setup attempts. It does not carry
// observations from a running provider into a decision to rebind.
type RegistrationMonitor struct {
	health      ControllerHealth
	idleSamples int
}

// Observe runs after teardown. The caller supplies -1 for any other outcome.
func (r *RegistrationMonitor) Observe(ctx context.Context, index int, cause error, logger *zap.Logger) error {
	if index < 0 || ctx.Err() != nil || cause == nil {
		*r = RegistrationMonitor{}
		return cause
	}
	return r.observe(ctx, time.Now(), index, cause, logger, readController, controllerRecovery)
}

type stalledRegistration struct {
	error
	delay time.Duration
}

func (e *stalledRegistration) CarrierRetryDelay() time.Duration { return e.delay }
func (e *stalledRegistration) Unwrap() error                    { return e.error }

func (r *RegistrationMonitor) observe(ctx context.Context, now time.Time, index int, cause error, logger *zap.Logger,
	sample func(int) (hciSample, error), recovery func(int) func(hciSample) error) error {
	s, err := sample(index)
	if err != nil {
		*r = RegistrationMonitor{}
		return cause
	}
	advanced := s.commands > r.health.prev.commands
	stalled := r.health.update(now, s)
	// A busy controller can still be unresponsive. Require a separate
	// uninterrupted run of idle observations before allowing a reset.
	if r.health.samples == 1 || !advanced || s.busy {
		r.idleSamples = 0
	}
	if !s.busy {
		r.idleSamples++
	}
	if !stalled {
		return cause
	}
	failure := &stalledRegistration{fmt.Errorf("%v: %w", stallError(index), cause), time.Minute}
	if r.idleSamples < stallSamples {
		return failure
	}
	rebind := recovery(index)
	if rebind == nil {
		return failure
	}
	// Serialize with both the management and mesh advertisers. Recheck
	// after waiting, including connections that have not received handles.
	err = btradio.WithAdvertisement(ctx, func() error {
		r.idleSamples = 0
		current, err := sample(index)
		if err != nil || current != s || ctx.Err() != nil {
			return nil
		}
		logger.Warn("Attempting Bluetooth controller recovery", zap.Int("index", index), zap.Uint32("commands", s.commands), zap.Uint32("events", s.events))
		if err := rebind(s); err != nil {
			return err
		}
		// Retry promptly. Only the next successful setup can mark us ready.
		failure.delay = 0
		logger.Info("Reattached Bluetooth controller, awaiting BLE setup", zap.Int("index", index))
		return nil
	})
	if err != nil && ctx.Err() == nil {
		logger.Warn("Bluetooth controller recovery did not complete", zap.Error(err))
	}
	return failure
}

// HCIGETDEVINFO and HCIGETCONNLIST read kernel state. Neither issues HCI
// commands. Do not filter pending links as the HID link watcher does.
func readController(index int) (hciSample, error) {
	if index < 0 || index >= 0xffff {
		return hciSample{}, unix.EINVAL
	}
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.BTPROTO_HCI)
	if err != nil {
		return hciSample{}, err
	}
	defer unix.Close(fd)
	info := make([]byte, hciDevInfoSize)
	binary.NativeEndian.PutUint16(info, uint16(index))
	if err := hciIoctl(fd, hciGetDevInfo, info); err != nil {
		return hciSample{}, err
	}
	// Do not probe an adapter that is down, initializing, exclusive or resetting.
	const up, init, raw, reset = 1 << 0, 1 << 1, 1 << 8, 1 << 9
	if binary.NativeEndian.Uint32(info[16:])&(up|init|raw|reset) != up {
		return hciSample{}, unix.ENETDOWN
	}
	list := make([]byte, hciConnListHdrSize+hciConnInfoSize)
	binary.NativeEndian.PutUint16(list, uint16(index))
	binary.NativeEndian.PutUint16(list[2:], 1)
	if err := hciIoctl(fd, hciGetConnList, list); err != nil {
		return hciSample{}, err
	}
	return controllerSample(info, list), nil
}

func controllerSample(info, list []byte) hciSample {
	// struct hci_dev_info.stat starts at byte 52. cmd_tx, evt_rx and
	// byte_rx have offsets 8, 12 and 32 within struct hci_dev_stats.
	return hciSample{
		index:    int(binary.NativeEndian.Uint16(info)),
		address:  bdaddrString(info[10:16]),
		commands: binary.NativeEndian.Uint32(info[60:]),
		events:   binary.NativeEndian.Uint32(info[64:]),
		received: binary.NativeEndian.Uint32(info[84:]),
		busy:     binary.NativeEndian.Uint16(list[2:]) != 0,
	}
}
