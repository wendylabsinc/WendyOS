//go:build darwin || linux || windows

package liteinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildlog"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/espflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/litecompanion"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/processoutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"github.com/wendylabsinc/wendy/go/litebuild"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

type target struct {
	info  discovery.SerialPortInfo
	board serialsession.Board
}

func (t target) selection() string {
	transport := "Native USB"
	if t.info.Transport == discovery.SerialTransportUARTBridge {
		transport = "USB-UART (flash only)"
	}
	// Factory USB serial numbers can be shared by several bridges.
	return fmt.Sprintf("%s · %s · %s · attached %d", t.info.Port, transport, t.board.ID, t.info.AttachmentStamp())
}

func targets() ([]target, error) {
	ports, err := discovery.ResolveESP32InstallSerialPorts()
	if err != nil {
		return nil, err
	}
	result := make([]target, 0, len(ports))
	for _, port := range ports {
		board := serialsession.Resolve(port.Port)
		if port.AttachmentStamp() == 0 {
			continue
		}
		result = append(result, target{port, board})
	}
	return result, nil
}

// Port keeps the complete attachment identifier separate from the short
// label shown in the USB picker. Only ID is accepted by Install.
type Port struct {
	ID, Label string
}

func (t target) port() Port {
	transport := "USB"
	if t.info.Transport == discovery.SerialTransportUARTBridge {
		transport = "USB-UART"
	}
	label := strings.TrimPrefix(t.info.Port, "/dev/") + " · " + transport
	if strings.HasPrefix(t.board.ID, "usb:") {
		_, serial, ok := strings.Cut(strings.TrimPrefix(t.board.ID, "usb:"), ":")
		if ok && serial != "" {
			label += " · " + serial
		}
	}
	return Port{ID: t.selection(), Label: label}
}

// Ports identifies the current USB attachments without opening them.
func Ports() ([]Port, error) {
	available, err := targets()
	if err != nil {
		return nil, err
	}
	ports := make([]Port, 0, len(available))
	for _, t := range available {
		ports = append(ports, t.port())
	}
	return ports, nil
}

// NativeUSB checks whether the reviewed attachment supports boot verification.
// A USB-UART bridge can flash but cannot query the running firmware.
func NativeUSB(selection string) (bool, error) {
	available, err := targets()
	if err != nil {
		return false, err
	}
	t, err := selectTarget(available, selection)
	if err != nil {
		return false, err
	}
	return t.info.Transport == discovery.SerialTransportNativeUSB, nil
}

func selectTarget(available []target, selection string) (target, error) {
	for _, t := range available {
		if t.selection() == selection {
			return t, nil
		}
	}
	return target{}, errors.New("the selected ESP32 is no longer attached. Refresh USB devices and confirm the board again")
}

// Install builds at the commit and with the answers returned by Next. Only
// after the complete build does it reserve the selected board and inject
// device credentials into the in-memory image. EIM may provision a missing
// toolchain. Hosts must obtain confirmation before calling Install.
func Install(ctx context.Context, answers map[string]string, version, port, name, ssid, password string, report func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if version == "" || port == "" {
		return errors.New("configure the build and confirm a USB board first")
	}
	if ssid == "" && password != "" {
		return errors.New("enter the Wi-Fi network name")
	}
	if report == nil {
		report = func(string) {}
	}
	available, err := targets()
	if err != nil {
		return err
	}
	t, err := selectTarget(available, port)
	if err != nil {
		return err
	}
	report("Preparing Wendy Lite sources…")
	fw, err := build(ctx, version, answers, t.info.Transport, report)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A build can take minutes. Refuse a replacement even when it has
	// claimed the same USB serial number and the same device path.
	available, err = targets()
	if err != nil {
		return err
	}
	if err := t.recheck(available); err != nil {
		return err
	}
	if err := configureImage(fw.image, name, ssid, password); err != nil {
		return err
	}
	return fw.flash(ctx, t, report)
}

// Build validates and caches the host and optional companion images without
// opening a serial device or handling credentials. A later install reuses
// the incremental build cache and checks the selected board separately.
func Build(ctx context.Context, answers map[string]string, version string, report func(string)) error {
	if version == "" {
		return errors.New("configure the build first")
	}
	if report == nil {
		report = func(string) {}
	}
	report("Preparing Wendy Lite sources…")
	_, err := build(ctx, version, answers, discovery.SerialTransportNativeUSB, report)
	return err
}

type firmware struct {
	version, profile string
	image            *litefirmware.Image
	chip             espflash.Chip
	companion        *litecompanion.Image
}

func build(ctx context.Context, version string, answers map[string]string, transport discovery.SerialTransport, report func(string)) (_ *firmware, err error) {
	dir, src, release, err := open(ctx, version)
	if err != nil {
		return nil, err
	}
	defer release()
	if src.Commit != version {
		return nil, errors.New("the firmware version changed. Restart configuration")
	}
	model, err := litebuild.LoadFile(litebuild.MasterConfPath(dir))
	if err != nil {
		return nil, err
	}
	q, c, err := configure(model, version, answers)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("the build still needs an answer for %s", q.Title)
	}
	if c.plan.CompanionIDF != "" && transport != discovery.SerialTransportNativeUSB {
		return nil, errors.New("the companion update requires the P4 native USB port")
	}
	if err := litefirmware.WriteConfig(dir, model, c.result); err != nil {
		return nil, err
	}
	// Capture subprocess output and cancel the whole compiler tree. The log
	// is private, exists only for failed builds and never sees provisioning data.
	warn := func(err error) { report(err.Error()) }
	log, err := buildlog.Create(warn)
	if err != nil {
		return nil, err
	}
	capture := processoutput.New(io.Discard, io.Discard, log, false, nil)
	defer func() {
		err = errors.Join(err, capture.Finish(err != nil))
		err = errors.Join(err, buildlog.Finish(log, err == nil, warn))
		if err != nil && !errors.Is(err, context.Canceled) {
			err = fmt.Errorf("%w (build log: %s)", err, log.Name())
		}
	}()
	options := litefirmware.CompileOptions{Out: capture, EnsureToolchain: espidftoolchain.EnsureEIMToolchain}
	active := espidftoolchain.ActiveEnvironment()
	if active != nil {
		options.EnsureToolchain = active.Check
		options.PythonPath = active.Python
	} else if err := espidftoolchain.CheckEIM(ctx); err != nil {
		return nil, err
	}
	options.RunCommand = func(ctx context.Context, _ io.Writer, dir, version, name string, args ...string) error {
		var cmd *exec.Cmd
		switch {
		case active != nil:
			cmd = active.CommandContext(ctx, name, args...)
		case name == litecompanion.Script:
			cmd = espidftoolchain.EIMScriptCommandContext(ctx, version, name, args...)
		default:
			cmd = espidftoolchain.EIMCommandContext(ctx, version, name, args...)
		}
		cmd.Dir = dir
		return capture.Run(ctx, cmd)
	}
	companionBuilder := func(ctx context.Context, out io.Writer, dir, version, staging string) error {
		if err := options.EnsureToolchain(ctx, espidftoolchain.EIMToolchain{Version: version, Target: "esp32c6"}, out); err != nil {
			return err
		}
		return options.RunCommand(ctx, out, dir, version, litecompanion.Script, litecompanion.Source, staging)
	}
	report("Building " + q.Title + "…")
	profile := model.BuildProfile(c.result.Inputs)
	img, err := c.plan.Compile(ctx, dir, profile, options)
	if err != nil {
		return nil, err
	}
	sourceVersion, err := litebuild.SourceVersion(ctx, dir)
	if err != nil {
		return nil, err
	}
	fw := &firmware{image: img, chip: c.chip, version: sourceVersion, profile: profile}
	if c.plan.CompanionIDF != "" {
		report("Building the ESP-Hosted companion…")
		fw.companion, err = litecompanion.Build(ctx, capture, dir, c.plan.CompanionIDF, companionBuilder)
		if err != nil {
			return nil, err
		}
	}
	return fw, nil
}

func configureImage(img *litefirmware.Image, name, ssid, password string) error {
	conf := &litepb.WendyConf{}
	if name != "" {
		conf.DeviceName = &name
	}
	if ssid != "" {
		conf.Wifi = &litepb.WendyConfWifi{Networks: []*litepb.WendyConfWifiNetwork{{Ssid: ssid, Password: password}}}
	}
	payload, err := litefirmware.ConfigPayload(conf)
	if err != nil {
		return err
	}
	return img.SetPartition("wendy_conf", payload)
}

func (t target) recheck(available []target) error {
	current, err := selectTarget(available, t.selection())
	if err != nil {
		return err
	}
	if !t.info.SameAttachment(current.info) || !t.info.ConnectionTime.Equal(current.info.ConnectionTime) {
		return errors.New("the USB attachment changed before flashing. Confirm the board again")
	}
	return nil
}

func (fw *firmware) verify(info *liteclient.BuildInfo) error {
	if info.OSVersion != fw.version {
		return fmt.Errorf("the board booted version %q, expected %q", info.OSVersion, fw.version)
	}
	if info.BuildProfile != fw.profile {
		return errors.New("the board booted with a different build configuration")
	}
	return nil
}

// Check again under the exclusive lease. Only a reset we initiate may
// legitimately move the device to a different port or attachment.
func (t target) checkReserved(port string, scan func() ([]target, error)) error {
	if port != t.info.Port {
		return errors.New("the reserved USB port changed, confirm the board again")
	}
	available, err := scan()
	if err != nil {
		return err
	}
	return t.recheck(available)
}

func (fw *firmware) flash(ctx context.Context, t target, report func(string)) error {
	report("Reserving the selected USB board…")
	ctx, lease, err := serialsession.ReserveFlash(ctx, t.board)
	if err != nil {
		return fmt.Errorf("reserving the selected board: %w", err)
	}
	defer lease.Close()
	port, err := lease.Board.CurrentPort()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report("Verifying the connected ESP32…")
	if err := t.checkReserved(port, targets); err != nil {
		return err
	}
	last := -1
	beforeReset := func() error {
		current, err := lease.Board.CurrentPort()
		if err != nil {
			return err
		}
		return t.checkReserved(current, targets)
	}
	err = espflash.FlashChecked(ctx, t.info.Port, fw.image.Bytes(), t.info.Transport, fw.chip, beforeReset, func(fraction float64) {
		percent := int(fraction * 100)
		if percent != last {
			last = percent
			report(fmt.Sprintf("Writing Wendy Lite… %d%%", percent))
		}
	})
	if err != nil {
		return fmt.Errorf("flashing Wendy Lite: %w", err)
	}
	if t.info.Transport != discovery.SerialTransportNativeUSB {
		report("Image written. A USB-UART bridge cannot verify the running firmware.")
		return nil
	}
	report("Verifying the running firmware over native USB…")
	wait := func(port discovery.SerialPortInfo) (discovery.SerialPortInfo, error) {
		return WaitUSB(ctx, lease.Board, port, 30*time.Second, func(probe context.Context, path string) error {
			client := liteclient.NewWendyLiteClient()
			defer client.Close()
			if err := client.ConnectToSerialContext(probe, path); err != nil {
				return err
			}
			if !lease.Board.MatchesPort(path) {
				return errors.New("the selected USB board changed while reconnecting")
			}
			info, err := client.GetBuildInfoContext(probe, 3*time.Second)
			if err != nil {
				return err
			}
			return fw.verify(info)
		})
	}
	if fw.companion == nil {
		if _, err := wait(t.info); err != nil {
			return fmt.Errorf("firmware was written but startup could not be verified: %w", err)
		}
		report("Verified Wendy Lite " + fw.version + " and the selected build configuration.")
		return nil
	}

	var file string
	defer func() {
		if file != "" {
			os.Remove(file)
		}
	}()
	download := litecompanion.Download{BuildID: fw.companion.BuildID, File: func(context.Context) (string, error) {
		if file == "" {
			path, err := litecompanion.WriteImage(fw.companion.Data)
			if err != nil {
				return "", err
			}
			file = path
		}
		return file, nil
	}}
	_, err = litecompanion.Install(ctx, t.info, wait, download, func(format string, args ...any) { report(fmt.Sprintf(format, args...)) })
	if err != nil {
		return fmt.Errorf("the host was flashed but the companion update could not be verified: %w", err)
	}
	return nil
}

// WaitUSB follows only the reserved board across USB re-enumeration.
func WaitUSB(ctx context.Context, board serialsession.Board, port discovery.SerialPortInfo, timeout time.Duration, probeDevice func(context.Context, string) error) (discovery.SerialPortInfo, error) {
	boot, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		current, err := board.CurrentPort()
		if err == nil {
			probe, stop := context.WithTimeout(boot, 3*time.Second)
			err = probeDevice(probe, current)
			stop()
			if err == nil {
				port.Port = current
				return port, nil
			}
		}
		select {
		case <-boot.Done():
			return discovery.SerialPortInfo{}, fmt.Errorf("waiting for the selected board after flashing: %w (last probe: %v)", boot.Err(), err)
		case <-time.After(time.Second):
		}
	}
}
