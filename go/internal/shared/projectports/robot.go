package projectports

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Resolve only after the selected connection has a managed robot profile.
// Never guess from hostname or use these overrides on physical devices.
func applyRobotSimulationConfig(cfg *appconfig.AppConfig, kind string) (*appconfig.AppConfig, error) {
	result := *cfg
	if cfg.Services == nil {
		return &result, nil
	}
	result.Services = make(map[string]*appconfig.ServiceConfig, len(cfg.Services))
	for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[name]
		if svc == nil {
			return nil, fmt.Errorf("services.%s is null", name)
		}
		copy := *svc
		if sim := svc.Simulation; sim != nil {
			if sim.Profile != kind {
				return nil, fmt.Errorf("services.%s supports the %s simulator, but the selected VM runs %s", name, sim.Profile, kind)
			}
			copy.Entitlements = slices.Clone(sim.Entitlements)
			copy.Env = maps.Clone(svc.Env)
			if copy.Env == nil {
				copy.Env = make(map[string]string)
			}
			maps.Copy(copy.Env, sim.Env)
			copy.Simulation = nil
		}
		result.Services[name] = &copy
	}
	if err := result.Validate(); err != nil {
		return nil, err
	}
	return &result, nil
}

// PrepareRobotAppConfig applies only the selected VM's simulation profile.
// Physical devices, generic VMs and the caller's manifest stay unchanged.
// Only the managed runtime deploy itself may bypass this preparation.
func (p Policy) PrepareRobotAppConfig(conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, overrides []string) (*appconfig.AppConfig, error) {
	if cfg == nil || conn == nil || conn.SimulatorName == "" {
		return cfg, nil
	}
	store, err := p.store()
	if err != nil {
		return nil, err
	}
	profile, exists, err := store.ReadRobotProfile(conn.SimulatorName)
	if err != nil {
		return nil, err
	}
	if !exists {
		return cfg, nil
	}
	if vm.IsRobotRuntime(cfg.AppID) {
		return nil, fmt.Errorf("%s is reserved for the managed robot; use 'wendy vm robot update %s'", cfg.AppID, conn.SimulatorName)
	}
	configured, err := applyRobotSimulationConfig(cfg, profile.Kind)
	if err != nil {
		return nil, err
	}
	return normalizeRobotROSConfig(configured, overrides)
}

func normalizeRobotROSConfig(cfg *appconfig.AppConfig, overrides []string) (*appconfig.AppConfig, error) {
	result := *cfg
	configure := func(scope string, ros *appconfig.ROS2Config, entitlements []appconfig.Entitlement, env []string) (*appconfig.FrameworksConfig, []appconfig.Entitlement, error) {
		if ros == nil {
			return nil, entitlements, nil
		}
		if ros.DomainID != nil && *ros.DomainID != 0 {
			return nil, nil, fmt.Errorf("%s: managed robot requires ROS domain 0", scope)
		}
		if ros.ResolvedDistro() != "humble" {
			return nil, nil, fmt.Errorf("%s: managed robot requires ROS 2 Humble", scope)
		}
		if ros.ResolvedRMW() != "rmw_cyclonedds_cpp" {
			return nil, nil, fmt.Errorf("%s: managed robot requires CycloneDDS", scope)
		}
		rosScope := ros.ResolvedScope()
		if rosScope == "" {
			return nil, nil, fmt.Errorf("%s: invalid ROS scope", scope)
		}
		if rosScope == appconfig.ROS2ScopeApp {
			return nil, nil, fmt.Errorf("%s: ROS scope app keeps the app off the managed robot bus; use scope device or peripherals", scope)
		}
		for _, entry := range env {
			key, value, _ := strings.Cut(entry, "=")
			switch key {
			case "ROS_DOMAIN_ID":
				if value != "0" {
					return nil, nil, fmt.Errorf("%s: ROS_DOMAIN_ID conflicts with managed robot domain 0", scope)
				}
			case "RMW_IMPLEMENTATION":
				if value != "rmw_cyclonedds_cpp" {
					return nil, nil, fmt.Errorf("%s: RMW_IMPLEMENTATION conflicts with managed robot CycloneDDS", scope)
				}
			case "ROS_LOCALHOST_ONLY":
				if value != "1" {
					return nil, nil, fmt.Errorf("%s: ROS_LOCALHOST_ONLY must be 1 for managed robot applications", scope)
				}
			case "ROS_AUTOMATIC_DISCOVERY_RANGE":
				if value != "LOCALHOST" {
					return nil, nil, fmt.Errorf("%s: ROS_AUTOMATIC_DISCOVERY_RANGE must be LOCALHOST for managed robot applications", scope)
				}
			case "CYCLONEDDS_URI", "ROS_DISCOVERY_SERVER", "FASTRTPS_DEFAULT_PROFILES_FILE", "FASTDDS_DEFAULT_PROFILES_FILE", "ROS_STATIC_PEERS":
				if value != "" {
					return nil, nil, fmt.Errorf("%s: %s overrides managed robot loopback discovery", scope, key)
				}
			}
		}
		network := false
		entitlements = append([]appconfig.Entitlement(nil), entitlements...)
		for _, ent := range entitlements {
			if ent.Type == appconfig.EntitlementNetwork {
				network = true
				if ent.Mode != "host" {
					return nil, nil, fmt.Errorf("%s: managed robot ROS applications require network mode host inside the VM", scope)
				}
			}
		}
		if !network {
			entitlements = append(entitlements, appconfig.Entitlement{Type: appconfig.EntitlementNetwork, Mode: "host"})
		}
		domain := 0
		return &appconfig.FrameworksConfig{ROS2: &appconfig.ROS2Config{DomainID: &domain, Distro: "humble", RMW: "rmw_cyclonedds_cpp", Scope: appconfig.ROS2ScopeDevice}}, entitlements, nil
	}
	var err error
	if cfg.GetROS2Config() != nil {
		// Services resolve their own environment below. A non-ROS service's
		// environment must not invalidate an inherited ROS framework elsewhere.
		result.Frameworks, result.Entitlements, err = configure("frameworks.ros2", cfg.GetROS2Config(), cfg.Entitlements, projectenv.Merge(projectenv.Service(cfg, nil), overrides))
		if err != nil {
			return nil, err
		}
	}
	if len(cfg.Services) != 0 {
		result.Services = make(map[string]*appconfig.ServiceConfig, len(cfg.Services))
		for _, name := range slices.Sorted(maps.Keys(cfg.Services)) {
			service := cfg.Services[name]
			if service == nil {
				return nil, fmt.Errorf("services.%s has no service configuration", name)
			}
			copy := *service
			ros := cfg.ResolveROS2ConfigForService(name)
			if ros != nil {
				// Match the existing service entitlement inheritance rule.
				entitlements := service.Entitlements
				if len(entitlements) == 0 {
					entitlements = cfg.Entitlements
				}
				copy.Frameworks, copy.Entitlements, err = configure("services."+name+".frameworks.ros2", ros, entitlements, projectenv.Merge(projectenv.Service(cfg, service), overrides))
				if err != nil {
					return nil, err
				}
			}
			result.Services[name] = &copy
		}
	}
	return &result, nil
}
