// Package robotarm discovers USB serial metadata and persists host-local arm
// bindings. It deliberately contains no serial I/O or motor-control code.
package robotarm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const (
	// arphrdCAN is Linux ARPHRD_CAN (280) exposed in /sys/class/net/<iface>/type.
	arphrdCAN = "280"
)

func isSO101Candidate(vid, pid string) bool {
	return vid == "1a86" && (pid == "55d3" || pid == "55d4" || pid == "7523")
}

// IsUSBCANCandidate reports whether the USB IDs match a known gs_usb adapter.
func IsUSBCANCandidate(vid, pid string) bool {
	// 1d50:606f is OpenMoko / CANable / CANable2 / CandleLight gs_usb.
	return vid == "1d50" && pid == "606f"
}

// HasSerialDevicePath reports whether the target supplied a serial device node.
// Linux USB-CAN entries carry a SocketCAN interface name or an empty path.
func HasSerialDevicePath(d *pb.RobotArm) bool {
	return strings.HasPrefix(d.GetDevicePath(), "/")
}

// Identify derives an endpoint identity from USB metadata, never a tty number.
// A serial number is adapter identity, not proof of the attached arm's model.
func Identify(d *pb.RobotArm) {
	identify(d, false)
}

func identify(d *pb.RobotArm, socketCAN bool) {
	d.IdentityKind = "usb_serial"
	key, kind := d.SerialNumber, "s"
	if key == "" {
		d.IdentityKind, key, kind = "usb_location", d.UsbLocation, "l"
	}
	d.Id = fmt.Sprintf("usb:%s:%s:%s:%s:%s", d.VendorId, d.ProductId, kind, hex.EncodeToString([]byte(key)), d.UsbInterface)
	d.Candidate = isSO101Candidate(d.VendorId, d.ProductId) || IsUSBCANCandidate(d.VendorId, d.ProductId)
	d.Connected, d.ConnectionStatus, d.AccessStatus = true, "present", "unknown"
	switch {
	case !socketCAN && isSO101Candidate(d.VendorId, d.ProductId):
		d.Note = "SO-101 adapter candidate (shared USB adapter IDs); attached arm is unverified."
	case IsUSBCANCandidate(d.VendorId, d.ProductId):
		if d.DevicePath != "" {
			d.Note = "USB-CAN (gs_usb) adapter candidate (e.g. YAM arm); attached arm is unverified."
		} else {
			d.Note = "USB-CAN (gs_usb) adapter candidate (e.g. YAM arm); no SocketCAN interface bound (gs_usb driver may not be loaded)."
		}
	case socketCAN:
		d.Note = "USB-CAN device (SocketCAN); attached arm is unverified."
	default:
		d.Note = "USB serial device; arm model, motor power, port access and busy state are unverified."
	}
	if d.IdentityKind == "usb_location" {
		d.Note += " No serial ID: binding follows this USB port; replacement devices cannot be distinguished."
	}
}

var ErrUnsupported = errors.New("USB arm inventory requires a Linux Agent or the native Mac Agent")

func Discover(ctx context.Context) ([]*pb.RobotArm, error) {
	if runtime.GOOS != "linux" {
		return nil, ErrUnsupported
	}
	return DiscoverLinuxAll(ctx, "/sys/class/tty", "/dev", "/sys/class/net", "/sys/bus/usb/devices")
}

// DiscoverLinux only reads sysfs and node metadata. Roots are injectable for tests.
func DiscoverLinux(ctx context.Context, ttyRoot, devRoot string) ([]*pb.RobotArm, error) {
	entries, err := os.ReadDir(ttyRoot)
	if err != nil {
		return nil, err
	}
	devices := make([]*pb.RobotArm, 0)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		endpoint, err := filepath.EvalSymlinks(filepath.Join(ttyRoot, entry.Name(), "device"))
		if err != nil {
			continue
		} // Includes unplug during enumeration.
		// A USB serial tty's device is its CDC ACM interface ("usb") or a
		// usb-serial port. Other ttys can still sit below a USB device, such
		// as Bluetooth rfcomm ports on a USB controller.
		subsystem, err := os.Readlink(filepath.Join(endpoint, "subsystem"))
		if err != nil || filepath.Base(subsystem) != "usb" && filepath.Base(subsystem) != "usb-serial" {
			continue
		}
		path := filepath.Join(devRoot, entry.Name())
		// No serial node is opened; an unpowered arm can still expose its adapter.
		if d, ok := readUSBDeviceFromEndpoint(endpoint, path, false, func() bool {
			_, statErr := os.Stat(path)
			return statErr == nil
		}); ok {
			devices = append(devices, d)
		}
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].DevicePath < devices[j].DevicePath })
	return devices, nil
}

// DiscoverLinuxAll discovers USB serial arm endpoints and Linux USB-CAN
// (gs_usb) adapters—both SocketCAN-bound interfaces under netRoot and unbound
// USB-CAN devices under usbRoot (e.g. when the gs_usb module is not loaded).
func DiscoverLinuxAll(ctx context.Context, ttyRoot, devRoot, netRoot, usbRoot string) ([]*pb.RobotArm, error) {
	devices, err := DiscoverLinux(ctx, ttyRoot, devRoot)
	if err != nil {
		return nil, err
	}

	seenLocations := make(map[string]bool)
	canDevices, err := discoverLinuxUSBCANNet(ctx, netRoot)
	if err != nil {
		return nil, err
	}
	for _, d := range canDevices {
		if d.UsbLocation != "" {
			seenLocations[d.UsbLocation] = true
		}
		devices = append(devices, d)
	}

	unboundCAN, err := discoverLinuxUnboundUSBCAN(ctx, usbRoot, seenLocations)
	if err != nil {
		return nil, err
	}
	devices = append(devices, unboundCAN...)

	sort.Slice(devices, func(i, j int) bool {
		if devices[i].DevicePath == devices[j].DevicePath {
			return devices[i].Id < devices[j].Id
		}
		return devices[i].DevicePath < devices[j].DevicePath
	})
	return devices, nil
}

func discoverLinuxUSBCANNet(ctx context.Context, netRoot string) ([]*pb.RobotArm, error) {
	if netRoot == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(netRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var devices []*pb.RobotArm
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if readSysfsTrimmed(filepath.Join(netRoot, entry.Name()), "type") != arphrdCAN {
			continue
		}
		endpoint, err := filepath.EvalSymlinks(filepath.Join(netRoot, entry.Name(), "device"))
		if err != nil {
			continue
		}
		// Ignore onboard/non-USB CAN controllers (e.g. Jetson mttcan on platform bus).
		subsystem, err := os.Readlink(filepath.Join(endpoint, "subsystem"))
		if err != nil || filepath.Base(subsystem) != "usb" {
			continue
		}
		if d, ok := readUSBDeviceFromEndpoint(endpoint, entry.Name(), true, nil); ok {
			devices = append(devices, d)
		}
	}
	return devices, nil
}

func discoverLinuxUnboundUSBCAN(ctx context.Context, usbRoot string, seenLocations map[string]bool) ([]*pb.RobotArm, error) {
	if usbRoot == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(usbRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var devices []*pb.RobotArm
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Skip USB interface entries (<bus>-<port>:<cfg>.<iface>); inspect device dirs.
		if strings.Contains(entry.Name(), ":") {
			continue
		}
		devDir, err := filepath.EvalSymlinks(filepath.Join(usbRoot, entry.Name()))
		if err != nil {
			continue
		}
		vid := strings.ToLower(readSysfsTrimmed(devDir, "idVendor"))
		pid := strings.ToLower(readSysfsTrimmed(devDir, "idProduct"))
		if !IsUSBCANCandidate(vid, pid) {
			continue
		}
		loc := filepath.Base(devDir)
		if seenLocations[loc] {
			continue
		}
		seenLocations[loc] = true
		iface := firstUSBInterfaceNumber(devDir, loc)
		d := &pb.RobotArm{
			DevicePath:   "",
			VendorId:     vid,
			ProductId:    pid,
			SerialNumber: readSysfsTrimmed(devDir, "serial"),
			Manufacturer: readSysfsTrimmed(devDir, "manufacturer"),
			Product:      readSysfsTrimmed(devDir, "product"),
			UsbLocation:  loc,
			UsbInterface: iface,
		}
		Identify(d)
		devices = append(devices, d)
	}
	return devices, nil
}

func firstUSBInterfaceNumber(devDir, loc string) string {
	entries, err := os.ReadDir(devDir)
	if err != nil {
		return "0"
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), loc+":") {
			continue
		}
		if iface, ok := parseInterfaceNumber(readSysfsTrimmed(filepath.Join(devDir, e.Name()), "bInterfaceNumber")); ok {
			return iface
		}
	}
	return "0"
}

func parseInterfaceNumber(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	n, err := strconv.ParseUint(value, 16, 8)
	if err != nil {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

func readSysfsTrimmed(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b))
}

func readUSBDeviceFromEndpoint(endpoint, devicePath string, socketCAN bool, validateNode func() bool) (*pb.RobotArm, bool) {
	iface := ""
	for dir := endpoint; dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		if parsed, ok := parseInterfaceNumber(readSysfsTrimmed(dir, "bInterfaceNumber")); ok {
			iface = parsed
		}
		vid, pid := readSysfsTrimmed(dir, "idVendor"), readSysfsTrimmed(dir, "idProduct")
		if vid == "" || pid == "" {
			continue
		}
		if validateNode != nil && !validateNode() {
			return nil, false
		}
		d := &pb.RobotArm{
			DevicePath:   devicePath,
			VendorId:     strings.ToLower(vid),
			ProductId:    strings.ToLower(pid),
			SerialNumber: readSysfsTrimmed(dir, "serial"),
			Manufacturer: readSysfsTrimmed(dir, "manufacturer"),
			Product:      readSysfsTrimmed(dir, "product"),
			UsbLocation:  filepath.Base(dir),
			UsbInterface: iface,
		}
		identify(d, socketCAN)
		return d, true
	}
	return nil, false
}
