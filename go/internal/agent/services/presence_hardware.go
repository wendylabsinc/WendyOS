package services

import (
	"os"
	"strings"

	relaypb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
)

// PresenceHardware reports the versions an OS update changes, which Cloud
// refreshes in its inventory on every presence lease. Cloud keeps the values
// from enrollment for the fields left out here.
//
// A slow answer delays the lease and can take the device offline in Cloud, so
// this only reads local files. GetDeviceInfo also runs nvidia-smi and inspects
// every mounted filesystem, either of which can hang.
func PresenceHardware() *relaypb.DeviceHardware {
	return &relaypb.DeviceHardware{
		OsVersion:     reportedOSVersion(),
		KernelVersion: kernelVersion(),
		L4TVersion:    reportedL4TVersion(),
	}
}

// The readers below return nil when the device cannot tell.

func reportedOSVersion() *string {
	if v, ok := wendyOSVersion(); ok {
		return &v
	}
	_, v := detectDistro()
	return nonEmpty(v)
}

func kernelVersion() *string {
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return nil
	}
	return nonEmpty(strings.TrimSpace(string(data)))
}

func reportedL4TVersion() *string { return nonEmpty(detectL4TVersion()) }

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
