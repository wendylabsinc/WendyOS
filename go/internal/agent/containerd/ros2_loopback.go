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

// migrateROS2LoopbackEnv moves the stored environment of an app created before
// WDY-4495 onto cycloneDDSLoopbackConfig, so that it keeps discovering apps
// created after it (a loopback-only CycloneDDS participant never meets one bound
// to a network address). It only touches an environment this package wrote: the
// last CYCLONEDDS_URI is exactly cycloneDDSInlineConfig, the scope is app or
// device (ROS_LOCALHOST_ONLY=1), and the app's distribution does not name
// loopback itself. The input is not modified.
func migrateROS2LoopbackEnv(env []string, declaredDistro string) ([]string, bool) {
	uri, localhost := -1, ""
	for i, entry := range env {
		switch key, value, _ := strings.Cut(entry, "="); key {
		case "CYCLONEDDS_URI":
			uri = i
		case "ROS_LOCALHOST_ONLY":
			localhost = value
		}
	}
	if uri < 0 || env[uri] != "CYCLONEDDS_URI="+cycloneDDSInlineConfig || localhost != "1" ||
		ros2DistroPinsLoopbackItself(ros2EffectiveDistro(env, declaredDistro)) {
		return env, false
	}
	migrated := append([]string(nil), env...)
	migrated[uri] = "CYCLONEDDS_URI=" + cycloneDDSLoopbackConfig
	return migrated, true
}
