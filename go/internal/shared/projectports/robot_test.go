package projectports

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

func TestSimulationBackendIsExplicitAndDoesNotChangeHardwareConfig(t *testing.T) {
	svc := &appconfig.ServiceConfig{Context: "./camera", Entitlements: []appconfig.Entitlement{{Type: "usb"}}, Env: map[string]string{"KEEP": "yes"}, Simulation: &appconfig.SimulationConfig{Profile: "rosmaster-r2", Entitlements: []appconfig.Entitlement{{Type: "network", Mode: "host"}}, Env: map[string]string{"R2_SIMULATOR_URL": "http://127.0.0.1:8890"}}}
	cfg := &appconfig.AppConfig{AppID: "test", Services: map[string]*appconfig.ServiceConfig{"camera": svc}}
	got, err := applyRobotSimulationConfig(cfg, "rosmaster-r2")
	if err != nil {
		t.Fatal(err)
	}
	camera := got.Services["camera"]
	if camera.Entitlements[0].Type != "network" || camera.Env["KEEP"] != "yes" || camera.Env["R2_SIMULATOR_URL"] == "" || camera.Simulation != nil {
		t.Fatalf("backend not resolved: %+v", camera)
	}
	camera.Env["KEEP"] = "changed"
	camera.Entitlements[0].Mode = "none"
	if svc.Env["KEEP"] != "yes" || len(svc.Env) != 1 || svc.Entitlements[0].Type != "usb" || svc.Simulation.Entitlements[0].Mode != "host" {
		t.Fatal("source config mutated")
	}
	if _, err := applyRobotSimulationConfig(cfg, "g1"); err == nil {
		t.Fatal("wrong robot accepted")
	}
	physical, err := (Policy{}).PrepareRobotAppConfig(&grpcclient.AgentConnection{Host: "car.local"}, cfg, nil)
	if err != nil || physical != cfg {
		t.Fatal("physical deployment changed")
	}
}

func TestRobotROSNormalizesHardwareDiscoveryWithoutChangingSource(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "example.go2", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{DiscoveryScope: "host"}},
		Services: map[string]*appconfig.ServiceConfig{"driver": {Context: "driver", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{DiscoveryScope: "host"}}}}}
	got, err := normalizeRobotROSConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetROS2Config().Scope != "device" || got.ResolveROS2ConfigForService("driver").Scope != "device" {
		t.Fatal("hardware manifest escaped the guest loopback bus")
	}
	if cfg.GetROS2Config().DiscoveryScope != "host" || cfg.ResolveROS2ConfigForService("driver").DiscoveryScope != "host" {
		t.Fatal("source manifest was changed")
	}
}

func TestRobotROSMapsPeripheralsToTheGuestBus(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "example.go2", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{Scope: "peripherals"}}}
	got, err := normalizeRobotROSConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetROS2Config().Scope != "device" || cfg.GetROS2Config().Scope != "peripherals" {
		t.Fatalf("scope = %q (source %q), want device on the guest bus and the source unchanged", got.GetROS2Config().Scope, cfg.GetROS2Config().Scope)
	}
}

func TestRobotROSRejectsExplicitConflictsBeforeBuild(t *testing.T) {
	for name, change := range map[string]func(*appconfig.AppConfig){
		"domain":     func(c *appconfig.AppConfig) { n := 42; c.Frameworks.ROS2.DomainID = &n },
		"distro":     func(c *appconfig.AppConfig) { c.Frameworks.ROS2.Distro = "jazzy" },
		"middleware": func(c *appconfig.AppConfig) { c.Frameworks.ROS2.RMW = "fastdds" },
		"discovery":  func(c *appconfig.AppConfig) { c.Frameworks.ROS2.DiscoveryScope = "invalid" },
		"scope":      func(c *appconfig.AppConfig) { c.Frameworks.ROS2.Scope = "invalid" },
		"scope app":  func(c *appconfig.AppConfig) { c.Frameworks.ROS2.Scope = "app" },
		"network": func(c *appconfig.AppConfig) {
			c.Entitlements = []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "bridge"}}
		},
		"service environment": func(c *appconfig.AppConfig) {
			c.Services = map[string]*appconfig.ServiceConfig{"nav": {Context: ".", Env: map[string]string{"CYCLONEDDS_URI": "file:///etc/dds.xml"}}}
		},
		"service domain": func(c *appconfig.AppConfig) {
			n := 1
			c.Services = map[string]*appconfig.ServiceConfig{"nav": {Context: ".", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{DomainID: &n}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &appconfig.AppConfig{AppID: "example.nav", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{}}}
			change(cfg)
			if _, err := normalizeRobotROSConfig(cfg, nil); err == nil {
				t.Fatal("accepted conflicting robot configuration")
			}
		})
	}
	for _, env := range []string{"ROS_DOMAIN_ID=42", "RMW_IMPLEMENTATION=rmw_fastrtps_cpp", "ROS_LOCALHOST_ONLY=0", "ROS_AUTOMATIC_DISCOVERY_RANGE=SUBNET", "CYCLONEDDS_URI=file:///etc/dds.xml", "ROS_DISCOVERY_SERVER=192.0.2.1:11811", "ROS_STATIC_PEERS=192.0.2.1", "FASTDDS_DEFAULT_PROFILES_FILE=/etc/dds.xml"} {
		t.Run(env, func(t *testing.T) {
			cfg := &appconfig.AppConfig{AppID: "example.nav", Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{}}}
			if _, err := normalizeRobotROSConfig(cfg, []string{env}); err == nil {
				t.Fatal("accepted conflicting run environment")
			}
		})
	}
}

func TestRobotROSAutoConfigurationPreservesManifestAndServices(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "example.navigation",
		Frameworks:   &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{}},
		Entitlements: []appconfig.Entitlement{{Type: "camera"}},
		Services: map[string]*appconfig.ServiceConfig{
			"navigator":  {Context: "nav", Env: map[string]string{"ROLE": "navigation"}},
			"perception": {Context: "vision", Entitlements: []appconfig.Entitlement{{Type: "gpu"}}, Frameworks: &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{Distro: "Humble", RMW: "CycloneDDS"}}},
		},
	}
	before, _ := json.Marshal(cfg)
	got, err := normalizeRobotROSConfig(cfg, []string{"ROS_DOMAIN_ID=0", "ROS_LOCALHOST_ONLY=1"})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(cfg)
	if string(before) != string(after) {
		t.Fatal("normalization changed the source manifest")
	}
	for name, ros := range map[string]*appconfig.ROS2Config{"app": got.GetROS2Config(), "navigator": got.ResolveROS2ConfigForService("navigator"), "perception": got.ResolveROS2ConfigForService("perception")} {
		if ros.DomainID == nil || *ros.DomainID != 0 || ros.ResolvedRMW() != "rmw_cyclonedds_cpp" || ros.ResolvedDistro() != "humble" || ros.Scope != "device" || ros.DiscoveryScope != "" {
			t.Fatalf("%s resolved off the robot bus: %+v", name, ros)
		}
	}
	for name, ents := range map[string][]appconfig.Entitlement{"app": got.Entitlements, "navigator": got.Services["navigator"].Entitlements, "perception": got.Services["perception"].Entitlements} {
		if len(ents) != 2 || ents[1].Type != appconfig.EntitlementNetwork || ents[1].Mode != "host" {
			t.Fatalf("%s did not retain permissions and join guest networking: %+v", name, ents)
		}
	}
	if got.Services["navigator"].Context != "nav" || got.Services["perception"].Context != "vision" || got.Services["navigator"].Env["ROLE"] != "navigation" {
		t.Fatal("normalization lost service configuration")
	}
}

func TestPolicyResolvesRobotAfterServiceOverrides(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	store, err := vm.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	pin, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "policy")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateFromWithRobotProfile("robot", strings.NewReader("disk"), 4, 4096, vm.Meta{}, &pin); err != nil {
		t.Fatal(err)
	}
	target := &grpcclient.AgentConnection{SimulatorName: "robot"}
	service := &appconfig.ServiceConfig{
		Context:      "control",
		Frameworks:   &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{Scope: "peripherals"}},
		Entitlements: []appconfig.Entitlement{{Type: "usb"}},
		Simulation: &appconfig.SimulationConfig{
			Profile:      vm.RobotKindGo2,
			Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "host"}},
			Env:          map[string]string{"ROS_DOMAIN_ID": "3"},
		},
	}
	manifest := &appconfig.AppConfig{AppID: "robot.control", Services: map[string]*appconfig.ServiceConfig{"control": service}}
	var p Policy
	if _, err := p.PrepareRobotAppConfig(target, manifest, nil); err == nil || !strings.Contains(err.Error(), "ROS_DOMAIN_ID") {
		t.Fatalf("accepted incompatible simulation domain: %v", err)
	}
	got, err := p.PrepareRobotAppConfig(target, manifest, []string{"ROS_DOMAIN_ID=0"})
	if err != nil {
		t.Fatal(err)
	}
	resolved := got.Services["control"]
	if resolved.Simulation != nil || resolved.Frameworks.ROS2.Scope != appconfig.ROS2ScopeDevice || resolved.Entitlements[0].Mode != "host" {
		t.Fatalf("unresolved robot app: %+v", resolved)
	}
	if service.Simulation == nil || service.Frameworks.ROS2.Scope != "peripherals" || service.Entitlements[0].Type != "usb" {
		t.Fatal("modified the hardware service")
	}
}
