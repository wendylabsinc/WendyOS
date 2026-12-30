package discovery

import "testing"

func TestConnectableLiteMDNSService(t *testing.T) {
	tests := []struct {
		name string
		svc  MDNSService
		want bool
	}{
		{name: "resolved", svc: MDNSService{IPAddress: "192.0.2.10", Port: 5054}, want: true},
		{name: "stale record without address", svc: MDNSService{Hostname: "old.local", Port: 5054}, want: false},
		{name: "missing port", svc: MDNSService{IPAddress: "192.0.2.10"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ConnectableLiteService(tt.svc); got != tt.want {
				t.Errorf("ConnectableLiteService(%+v) = %v, want %v", tt.svc, got, tt.want)
			}
		})
	}
}

func TestContendedPortsError(t *testing.T) {
	tests := []struct {
		name  string
		ports []string
		want  string
	}{
		{
			name:  "single port",
			ports: []string{"/dev/cu.usbmodem101"},
			want:  "found an ESP32 serial port but couldn't open it: /dev/cu.usbmodem101 is in use by another process (e.g. a running `wendy device camera view` or `wendy run`) — stop it and try again",
		},
		{
			name:  "multiple ports",
			ports: []string{"/dev/cu.usbmodem101", "/dev/cu.usbmodem201"},
			want:  "found 2 ESP32 serial ports but couldn't open them: /dev/cu.usbmodem101, /dev/cu.usbmodem201 are in use by another process (e.g. a running `wendy device camera view` or `wendy run`) — stop it and try again",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contendedPortsError(tt.ports).Error(); got != tt.want {
				t.Errorf("contendedPortsError(%v) = %q, want %q", tt.ports, got, tt.want)
			}
		})
	}
}
