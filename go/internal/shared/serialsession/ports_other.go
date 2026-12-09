//go:build windows || (darwin && !ios && cgo)

package serialsession

import "go.bug.st/serial/enumerator"

func usbPorts() ([]usbPort, error) {
	list, err := enumerator.GetDetailedPortsList()
	if err != nil {
		return nil, err
	}
	var ports []usbPort
	for _, p := range list {
		if p.IsUSB {
			ports = append(ports, usbPort{p.Name, p.VID, p.SerialNumber})
		}
	}
	return ports, nil
}
