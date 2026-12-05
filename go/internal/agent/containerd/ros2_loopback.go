package containerd

import (
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// cycloneDDSLoopbackConfig names loopback as CycloneDDS's only interface for
// apps in scope app or device. From Iron on, rmw_cyclonedds_cpp turns multicast
// off for ROS_LOCALHOST_ONLY=1 but names no interface, so CycloneDDS binds to
// whichever network address ranks highest and the app's DDS traffic stops when
// that address goes away (WDY-4495). Humble's RMW names 127.0.0.1 itself, and
// CycloneDDS refuses a domain that selects one interface twice, so Humble apps
// keep cycloneDDSInlineConfig instead.
const cycloneDDSLoopbackConfig = `<CycloneDDS><Domain><General><Interfaces><NetworkInterface name="lo"/></Interfaces></General><SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>`

// ros2DistroPinsLoopbackItself reports whether the RMW of a distribution
// already selects 127.0.0.1 when ROS_LOCALHOST_ONLY=1.
func ros2DistroPinsLoopbackItself(distro string) bool {
	switch strings.ToLower(distro) {
	case "humble", "galactic", "foxy":
		return true
	}
	return false
}

// ros2EffectiveDistro is the distribution an app runs on. The container's own
// ROS_DISTRO (the last entry, as in the OCI environment) says what is installed
// in the image; the distribution declared in wendy.json is a fallback, and
// Humble the last one.
func ros2EffectiveDistro(containerEnv []string, declared string) string {
	for i := len(containerEnv) - 1; i >= 0; i-- {
		value, ok := strings.CutPrefix(containerEnv[i], "ROS_DISTRO=")
		if !ok {
			continue
		}
		if value = strings.ToLower(value); appconfig.ROS2DistroPattern.MatchString(value) {
			return value
		}
		break
	}
	if declared = strings.ToLower(declared); declared != "" {
		return declared
	}
	return appconfig.ROS2DefaultDistro
}
