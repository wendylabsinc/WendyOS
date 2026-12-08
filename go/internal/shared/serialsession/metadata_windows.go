package serialsession

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// GUID_DEVCLASS_PORTS is the Windows setup class for COM and LPT ports.
var portsClass = windows.GUID{Data1: 0x4d36e978, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 8, 0, 0x2b, 0xe1, 3, 0x18}}

// DEVPKEY_Device_LastArrivalDate from devpkey.h. Its FILETIME changes on
// reattachment even when the persistent PnP ID and COM port are reused.
var lastArrivalDateKey = windows.DEVPROPKEY{
	FmtID: windows.DEVPROPGUID{Data1: 0x83da6326, Data2: 0x97a6, Data3: 0x4088, Data4: [8]byte{0x94, 0x53, 0xa1, 0x92, 0x3f, 0x57, 0x3b, 0x29}},
	PID:   102,
}
var getDeviceProperty = windows.NewLazySystemDLL("setupapi.dll").NewProc("SetupDiGetDevicePropertyW")

var comPortName = regexp.MustCompile(`^COM[0-9]+$`)

// WindowsUSBPort identifies one currently present USB COM attachment by
// reading device metadata without opening or resetting the serial port.
type WindowsUSBPort struct {
	Name, InstanceID string
	LastArrival      uint64
}

func WindowsUSBPorts() ([]WindowsUSBPort, error) {
	devices, err := windows.SetupDiGetClassDevsEx(&portsClass, "USB", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, fmt.Errorf("enumerating USB COM ports: %w", err)
	}
	defer devices.Close()
	var result []WindowsUSBPort
	for i := 0; ; i++ {
		dev, err := devices.EnumDeviceInfo(i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		id, err := devices.DeviceInstanceID(dev)
		if err != nil {
			continue
		}
		key, err := devices.OpenDevRegKey(dev, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DEV, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		port, _, err := registry.Key(key).GetStringValue("PortName")
		registry.Key(key).Close()
		if err == nil && comPortName.MatchString(port) {
			result = append(result, WindowsUSBPort{Name: port, InstanceID: strings.ToUpper(id), LastArrival: lastWindowsArrival(devices, dev)})
		}
	}
}

func lastWindowsArrival(devices windows.DevInfo, dev *windows.DevInfoData) uint64 {
	// x/sys/windows.SetupDiGetDeviceProperty only decodes string properties.
	var typ windows.DEVPROPTYPE
	var ticks uint64
	var size uint32
	ok, _, _ := getDeviceProperty.Call(
		uintptr(devices), uintptr(unsafe.Pointer(dev)), uintptr(unsafe.Pointer(&lastArrivalDateKey)),
		uintptr(unsafe.Pointer(&typ)), uintptr(unsafe.Pointer(&ticks)), unsafe.Sizeof(ticks),
		uintptr(unsafe.Pointer(&size)), 0,
	)
	if ok == 0 || typ != windows.DEVPROP_TYPE_FILETIME || uintptr(size) != unsafe.Sizeof(ticks) {
		return 0
	}
	return ticks
}

func readPortInstance(path string) (portInstance, error) {
	if !comPortName.MatchString(path) {
		info, err := os.Stat(path)
		return portInstance{node: info}, err
	}
	// A COM port is a device alias, not a filesystem node. A missing or
	// ambiguous USB serial must be pinned to this specific PnP arrival.
	attachment := portInstance{com: true}
	ports, err := WindowsUSBPorts()
	if err != nil {
		return attachment, err
	}
	for _, p := range ports {
		if p.Name == path {
			attachment.deviceID, attachment.arrival = p.InstanceID, p.LastArrival
			if attachment.arrival == 0 {
				return attachment, fmt.Errorf("cannot identify the USB attachment on %s", path)
			}
			return attachment, nil
		}
	}
	return attachment, fmt.Errorf("selected USB port %s is absent: %w", path, os.ErrNotExist)
}
