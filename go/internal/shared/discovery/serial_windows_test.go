//go:build windows

package discovery

import "testing"

func TestWindowsUSBSerialPort(t *testing.T) {
	for _, tc := range []struct {
		id, port  string
		transport SerialTransport
		ok        bool
	}{
		{`USB\VID_303A&PID_1001\A`, "COM7", SerialTransportNativeUSB, true},
		{`USB\VID_10C4&PID_EA60\B`, "COM12", SerialTransportUARTBridge, true},
		{`USB\VID_0403&PID_6001\A`, "COM4", 0, false},
		{`USB\VID_303A&PID_1001\A`, "LPT1", 0, false},
		{`USB\VID_303A&PID_4002&MI_00\A`, "COM3", SerialTransportNativeUSB, true},
		{`USB\VID_303A&PID_4002&MI_02\A`, "COM4", 0, false},
	} {
		port, ok := windowsSerialPort(tc.id, tc.port)
		if ok != tc.ok || (ok && (port.Port != tc.port || port.Transport != tc.transport || port.instanceID != tc.id)) {
			t.Errorf("%s %s: %+v, %v", tc.id, tc.port, port, ok)
		}
	}
}
