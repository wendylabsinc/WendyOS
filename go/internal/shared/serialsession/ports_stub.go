//go:build !linux && !windows && (!darwin || ios || !cgo)

package serialsession

func usbPorts() ([]usbPort, error) { return nil, nil }
