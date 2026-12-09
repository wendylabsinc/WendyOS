//go:build !linux && !windows && (!darwin || !cgo)

package serialsession

func usbPorts() ([]usbPort, error) { return nil, nil }
