// Package enrollmentproxy defines the transport metadata for USB-assisted ACME
// enrollment. The regular provisioning request still carries the enrollment
// authorization and retains its existing wire format.
package enrollmentproxy

const (
	VersionHeader      = "wendy-enrollment-proxy"
	Version            = "1"
	PortHeader         = "wendy-enrollment-proxy-port"
	DirectoryHeader    = "wendy-enrollment-proxy-directory"
	StagedDeviceHeader = "wendy-enrollment-staged-device"
)
