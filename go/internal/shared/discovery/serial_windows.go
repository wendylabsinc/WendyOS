//go:build windows

package discovery

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// GUID_DEVCLASS_PORTS is the Windows setup class for COM and LPT ports.
var portsClass = windows.GUID{Data1: 0x4d36e978, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 8, 0, 0x2b, 0xe1, 3, 0x18}}
var serialInterfaceRegex = regexp.MustCompile(`(?i)&MI_([0-9a-f]{2})(?:\\|&)`)
var comPortRegex = regexp.MustCompile(`^COM[0-9]+$`)

func resolveESP32SerialPorts() ([]SerialPortInfo, error) {
	devices, err := windows.SetupDiGetClassDevsEx(&portsClass, "USB", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, fmt.Errorf("enumerating USB COM ports: %w", err)
	}
	defer devices.Close()
	var result []SerialPortInfo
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
		if info, ok := windowsSerialPort(id, port); err == nil && ok {
			result = append(result, info)
		}
	}
}

func windowsSerialPort(id, port string) (SerialPortInfo, bool) {
	vid, pid := parseVIDPID(id)
	v, vidErr := parseUSBID(vid)
	p, pidErr := parseUSBID(pid)
	usbID, ok := supportedESP32SerialUSBID(v, p)
	if vidErr != nil || pidErr != nil || !ok || !comPortRegex.MatchString(port) {
		return SerialPortInfo{}, false
	}
	iface := -1
	if match := serialInterfaceRegex.FindStringSubmatch(id); match != nil {
		n, _ := strconv.ParseInt(match[1], 16, 32)
		iface = int(n)
	}
	return SerialPortInfo{Port: port, Transport: usbID.transport, instanceID: strings.ToUpper(id)}, serialUSBInterfaceAllowed(usbID, iface)
}
