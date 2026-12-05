package containerd

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestCycloneDDSLoopbackConfigNamesOnlyLoopback(t *testing.T) {
	want := `<CycloneDDS><Domain><General><Interfaces><NetworkInterface name="lo"/></Interfaces></General><SharedMemory><Enable>false</Enable></SharedMemory></Domain></CycloneDDS>`
	if cycloneDDSLoopbackConfig != want {
		t.Errorf("cycloneDDSLoopbackConfig = %q, want %q", cycloneDDSLoopbackConfig, want)
	}
}

func TestROS2DistroPinsLoopbackItself(t *testing.T) {
	for distro, want := range map[string]bool{
		"humble": true, "Humble": true, "galactic": true, "foxy": true,
		"iron": false, "jazzy": false, "kilted": false, "rolling": false, "lyrical": false,
	} {
		if got := ros2DistroPinsLoopbackItself(distro); got != want {
			t.Errorf("ros2DistroPinsLoopbackItself(%q) = %v, want %v", distro, got, want)
		}
	}
}

// Humble's RMW names 127.0.0.1 itself when ROS_LOCALHOST_ONLY=1, and CycloneDDS
// refuses a domain that selects one interface twice. Later RMWs name none, and
// CycloneDDS then binds to a network address (WDY-4495).
func TestBuildROS2Env_LoopbackScopesByDistro(t *testing.T) {
	for _, tc := range []struct {
		name         string
		declared     string
		containerEnv []string
		want         string
	}{
		{"nothing known means Humble", "", nil, cycloneDDSInlineConfig},
		{"declared Humble", "humble", nil, cycloneDDSInlineConfig},
		{"declared Jazzy", "jazzy", nil, cycloneDDSLoopbackConfig},
		{"declared Iron", "iron", nil, cycloneDDSLoopbackConfig},
		{"declared Kilted", "kilted", nil, cycloneDDSLoopbackConfig},
		{"image says Jazzy, nothing declared", "", []string{"PATH=/bin", "ROS_DISTRO=jazzy"}, cycloneDDSLoopbackConfig},
		{"image says Humble, Jazzy declared", "jazzy", []string{"ROS_DISTRO=humble"}, cycloneDDSInlineConfig},
		{"last ROS_DISTRO wins", "", []string{"ROS_DISTRO=humble", "ROS_DISTRO=jazzy"}, cycloneDDSLoopbackConfig},
		{"malformed ROS_DISTRO is ignored", "jazzy", []string{"ROS_DISTRO=../x"}, cycloneDDSLoopbackConfig},
	} {
		for _, scope := range []string{"app", "device"} {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				cfg := &appconfig.AppConfig{Frameworks: &appconfig.FrameworksConfig{
					ROS2: &appconfig.ROS2Config{Scope: scope, Distro: tc.declared}}}
				env, err := buildROS2Env(cfg, "com.example.app", "", tc.containerEnv)
				if err != nil {
					t.Fatal(err)
				}
				if got := lastEnv(env, "CYCLONEDDS_URI"); got != tc.want {
					t.Errorf("CYCLONEDDS_URI = %q, want %q", got, tc.want)
				}
				if lastEnv(env, "ROS_LOCALHOST_ONLY") != "1" || lastEnv(env, "ROS_AUTOMATIC_DISCOVERY_RANGE") != "LOCALHOST" {
					t.Errorf("discovery variables changed: %v", env)
				}
			})
		}
	}
}

func TestBuildROS2Env_FastDDSGetsNoCycloneDDSConfig(t *testing.T) {
	cfg := &appconfig.AppConfig{Frameworks: &appconfig.FrameworksConfig{
		ROS2: &appconfig.ROS2Config{Scope: "device", Distro: "jazzy", RMW: "rmw_fastrtps_cpp"}}}
	env, err := buildROS2Env(cfg, "com.example.app", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := lastEnv(env, "CYCLONEDDS_URI"); got != "" {
		t.Errorf("CYCLONEDDS_URI = %q, want none", got)
	}
}
