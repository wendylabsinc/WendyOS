//go:build windows

package discovery

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
)

var serialInterfaceRegex = regexp.MustCompile(`(?i)&MI_([0-9a-f]{2})(?:\\|&)`)
var comPortRegex = regexp.MustCompile(`^COM[0-9]+$`)

func resolveESP32SerialPorts() ([]SerialPortInfo, error) {
	ports, err := serialsession.WindowsUSBPorts()
	if err != nil {
		return nil, err
	}
	var result []SerialPortInfo
	for _, port := range ports {
		if info, ok := windowsSerialPort(port.InstanceID, port.Name); ok {
			info.lastArrival = port.LastArrival
			result = append(result, info)
		}
	}
	return result, nil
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
