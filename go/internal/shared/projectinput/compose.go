package projectinput

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	"gopkg.in/yaml.v3"
)

// ComposeConfig is a minimal representation of a docker-compose file.
type ComposeConfig struct {
	Services map[string]ComposeService `yaml:"services"`
}

// ComposeService contains the supported fields and settings we warn about.
type ComposeService struct {
	Image       string    `yaml:"image"`
	Build       yaml.Node `yaml:"build"` // string or build object
	Command     yaml.Node `yaml:"command"`
	Environment yaml.Node `yaml:"environment"` // map or list
	Ports       []string  `yaml:"ports"`
	Volumes     []string  `yaml:"volumes"`
	DependsOn   yaml.Node `yaml:"depends_on"` // list or map
	Restart     string    `yaml:"restart"`
	NetworkMode string    `yaml:"network_mode"`

	// XWendy carries Wendy-specific service extensions (readiness, hooks).
	XWendy yaml.Node `yaml:"x-wendy"`

	// Captured only for warning purposes — not used in deployment.
	Devices     yaml.Node `yaml:"devices"`
	Privileged  yaml.Node `yaml:"privileged"`
	CapAdd      yaml.Node `yaml:"cap_add"`
	SecurityOpt yaml.Node `yaml:"security_opt"`
	IPC         string    `yaml:"ipc"`
	PID         string    `yaml:"pid"`
	ShmSize     string    `yaml:"shm_size"`
	HealthCheck yaml.Node `yaml:"healthcheck"`
	Profiles    yaml.Node `yaml:"profiles"`
	Secrets     yaml.Node `yaml:"secrets"`
	ExtraHosts  yaml.Node `yaml:"extra_hosts"`
}

// UnsupportedComposeWarnings returns field names from svc that Wendy does not
// honour during deployment. The caller should print these to the user.
func UnsupportedComposeWarnings(svc ComposeService) []string {
	type check struct {
		name  string
		empty bool
	}
	checks := []check{
		{"devices", svc.Devices.IsZero()},
		{"privileged", svc.Privileged.IsZero()},
		{"cap_add", svc.CapAdd.IsZero()},
		{"security_opt", svc.SecurityOpt.IsZero()},
		{"ipc", svc.IPC == ""},
		{"pid", svc.PID == ""},
		{"shm_size", svc.ShmSize == ""},
		{"healthcheck", svc.HealthCheck.IsZero()},
		{"profiles", svc.Profiles.IsZero()},
		{"secrets", svc.Secrets.IsZero()},
		{"extra_hosts", svc.ExtraHosts.IsZero()},
	}
	var warned []string
	for _, c := range checks {
		if !c.empty {
			warned = append(warned, c.name)
		}
	}
	return warned
}

type composeBuildConfig struct {
	Context    string            `yaml:"context"`
	Dockerfile string            `yaml:"dockerfile"`
	Args       map[string]string `yaml:"args"`
}

var composeFileNames = [...]string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"}

// ParseComposeFile reads and parses the first Compose file in priority order.
func ParseComposeFile(dir string) (*ComposeConfig, string, error) {
	return ReadComposeFile(dir, os.ReadFile)
}

// ReadComposeFile uses the caller's reader so offline validation can impose
// its own file size and regular file checks without loading the input twice.
func ReadComposeFile(dir string, read func(string) ([]byte, error)) (*ComposeConfig, string, error) {
	for _, name := range composeFileNames {
		path := filepath.Join(dir, name)
		data, err := read(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, name, fmt.Errorf("reading %s: %w", name, err)
		}
		var cfg ComposeConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, "", fmt.Errorf("parsing %s: %w", name, err)
		}
		return &cfg, name, nil
	}
	return nil, "", fmt.Errorf("no docker-compose file found in %s", dir)
}

// DefaultComposeBuildFile mirrors single-service build-file precedence for a
// compose service that doesn't name a dockerfile explicitly: a Stagefile in
// the build context wins over the conventional "Dockerfile".
func DefaultComposeBuildFile(ctxDir string) string {
	// SourceNames is canonical-first, so a context carrying build.stagefile.yaml
	// resolves to it. A context holding ONLY variants has no conventional default;
	// leaving it to "Dockerfile" would silently ignore the Stagefiles that are
	// plainly there, so the first variant wins and the service can name another
	// with an explicit `dockerfile:`.
	if names := stagefile.SourceNames(ctxDir); len(names) > 0 {
		return names[0]
	}
	return "Dockerfile"
}

// ComposeBuildContext returns the build context dir and Dockerfile for a service.
// Returns ("", "", nil) when the service uses a pre-built image.
func ComposeBuildContext(svc ComposeService, projectDir string) (ctxDir, dockerfile string, buildArgs map[string]string, err error) {
	if svc.Build.IsZero() {
		return "", "", nil, nil
	}

	switch svc.Build.Kind {
	case yaml.ScalarNode:
		// build: ./path
		ctxDir = filepath.Join(projectDir, svc.Build.Value)
		return ctxDir, DefaultComposeBuildFile(ctxDir), nil, nil

	case yaml.MappingNode:
		var bc composeBuildConfig
		if err := svc.Build.Decode(&bc); err != nil {
			return "", "", nil, fmt.Errorf("decoding build config: %w", err)
		}
		ctxDir = projectDir
		if bc.Context != "" {
			ctxDir = filepath.Join(projectDir, bc.Context)
		}
		df := DefaultComposeBuildFile(ctxDir)
		if bc.Dockerfile != "" {
			if err := ValidateComposeDockerfileName(bc.Dockerfile); err != nil {
				return "", "", nil, fmt.Errorf("compose dockerfile: %w", err)
			}
			if _, err := ConfinedDockerfilePath(ctxDir, bc.Dockerfile); err != nil {
				return "", "", nil, fmt.Errorf("compose dockerfile: %w", err)
			}
			df = bc.Dockerfile
		}
		return ctxDir, df, bc.Args, nil
	}

	return "", "", nil, fmt.Errorf("unsupported build directive (yaml kind %d); expected a path string or a mapping", svc.Build.Kind)
}

// ParseComposeVolume parses a docker-compose short volume spec into its
// (source, target, mode) parts. Handles three forms:
//
//	target                       — anonymous volume
//	source:target                — named volume or bind mount
//	source:target:options        — with options like "ro" or "rw"
//
// Windows-style absolute paths (e.g. "C:\\data:/in") are detected when the
// first segment is a single drive letter and merged back with the second.
// Returns empty strings when the input cannot be parsed.
func ParseComposeVolume(v string) (source, target, mode string) {
	parts := strings.Split(v, ":")
	// Re-merge a leading "<letter>:<path>" Windows-style drive prefix.
	if len(parts) >= 2 && len(parts[0]) == 1 {
		c := parts[0][0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			parts = append([]string{parts[0] + ":" + parts[1]}, parts[2:]...)
		}
	}
	switch len(parts) {
	case 1:
		return "", parts[0], ""
	case 2:
		return parts[0], parts[1], ""
	case 3:
		return parts[0], parts[1], parts[2]
	default:
		return "", "", ""
	}
}

// ComposeAppConfig builds an AppConfig for a compose service.
// It synthesises network entitlements from ports/network_mode and persist
// entitlements from named volumes.
//
// numServices is the total number of services in the compose file. When
// numServices > 1 and no companion wendy.json overrides the appID, all
// services are grouped under the project name (appID = projectName,
// ServiceName = serviceName). Single-service apps keep the legacy
// "projectName-serviceName" appID so existing deployments are unaffected.
func ComposeAppConfig(projectName, serviceName string, svc ComposeService, numServices int) *appconfig.AppConfig {
	var appID string
	var svcName string
	if numServices > 1 {
		appID = projectName
		svcName = serviceName
	} else {
		appID = projectName + "-" + serviceName
	}

	var entitlements []appconfig.Entitlement

	// Network entitlement.
	if svc.NetworkMode == "host" || svc.NetworkMode == "none" || svc.NetworkMode == "bridge" {
		entitlements = append(entitlements, appconfig.Entitlement{
			Type: appconfig.EntitlementNetwork,
			Mode: svc.NetworkMode,
		})
	} else if len(svc.Ports) > 0 {
		var ports []appconfig.PortMapping
		for _, p := range svc.Ports {
			// Parse "host:container" or "container" format.
			parts := strings.SplitN(p, ":", 2)
			var pm appconfig.PortMapping
			if len(parts) == 2 {
				fmt.Sscanf(parts[0], "%d", &pm.Host)
				fmt.Sscanf(parts[1], "%d", &pm.Container)
			} else {
				fmt.Sscanf(parts[0], "%d", &pm.Container)
				pm.Host = pm.Container
			}
			if pm.Host > 0 && pm.Container > 0 {
				ports = append(ports, pm)
			}
		}
		if len(ports) > 0 {
			entitlements = append(entitlements, appconfig.Entitlement{
				Type:  appconfig.EntitlementNetwork,
				Ports: ports,
			})
		}
	}

	// Persist entitlements from named volumes (skip host-bind mounts ./path:).
	for _, v := range svc.Volumes {
		source, target, _ := ParseComposeVolume(v)
		if source == "" || target == "" {
			continue
		}
		// Named volumes start with a letter; bind mounts start with . or /
		// (or, on Windows, a drive letter like "C:\\…" — already merged into source).
		if strings.HasPrefix(source, ".") || strings.HasPrefix(source, "/") {
			continue
		}
		if len(source) >= 2 && source[1] == ':' {
			// Windows-style absolute path bind mount.
			continue
		}
		entitlements = append(entitlements, appconfig.Entitlement{
			Type: appconfig.EntitlementPersist,
			Name: source,
			Path: target,
		})
	}

	return &appconfig.AppConfig{
		AppID:        appID,
		ServiceName:  svcName,
		Entitlements: entitlements,
	}
}

// ParseXWendy decodes a compose service's x-wendy extension into appconfig
// types via a YAML→map→JSON roundtrip, so wendy.json's exact camelCase keys
// (readiness.tcpSocket.port, timeoutSeconds, hooks.postStart.openURL/cli/agent)
// apply verbatim. yaml.v3 does not read json struct tags, hence the roundtrip.
func ParseXWendy(node yaml.Node, serviceName string) (*appconfig.ReadinessConfig, *appconfig.HooksConfig, []string, error) {
	if node.IsZero() {
		return nil, nil, nil, nil
	}

	var raw map[string]any
	if err := node.Decode(&raw); err != nil {
		return nil, nil, nil, fmt.Errorf("service %q: x-wendy: %w", serviceName, err)
	}

	var unknown []string
	for k := range raw {
		if k != "readiness" && k != "hooks" {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	var warnings []string
	for _, k := range unknown {
		warnings = append(warnings, fmt.Sprintf("service %q: unknown x-wendy key %q (supported: readiness, hooks)", serviceName, k))
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("service %q: x-wendy: %w", serviceName, err)
	}
	var parsed struct {
		Readiness *appconfig.ReadinessConfig `json:"readiness"`
		Hooks     *appconfig.HooksConfig     `json:"hooks"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, nil, nil, fmt.Errorf("service %q: x-wendy: %w", serviceName, err)
	}

	if err := appconfig.ValidateReadiness(fmt.Sprintf("services.%s.x-wendy.readiness", serviceName), parsed.Readiness); err != nil {
		return nil, nil, nil, err
	}
	warnings = append(warnings, appconfig.LintHooks(parsed.Hooks, fmt.Sprintf("services.%s.x-wendy.hooks", serviceName))...)

	return parsed.Readiness, parsed.Hooks, warnings, nil
}

// ComposeCompanionWarnings returns warnings for service names declared in the
// companion wendy.json that have no matching service in the compose file.
// A nil companion produces no warnings.
func ComposeCompanionWarnings(companion *appconfig.AppConfig, composeCfg *ComposeConfig) []string {
	if companion == nil || len(companion.Services) == 0 {
		return nil
	}
	var warnings []string
	for name := range companion.Services {
		if _, ok := composeCfg.Services[name]; !ok {
			warnings = append(warnings, fmt.Sprintf("wendy.json: service %q is not defined in the compose file", name))
		}
	}
	sort.Strings(warnings)
	return warnings
}

// ApplyComposeCompanion merges Wendy-specific config from a companion wendy.json
// into an AppConfig synthesised from compose fields. companion may be nil (no
// wendy.json present).
//
// Merge rules:
//   - AppID and ServiceName are set from the companion so the agent creates the
//     container as "{appId}_{serviceName}" (WDY-878) and injects WENDY_APP_ID /
//     WENDY_HOSTNAME correctly.
//   - Top-level isolation and frameworks from the companion are applied to every service.
//   - Top-level entitlements from the companion are appended to every service's
//     entitlements (compose-derived network/persist entitlements are preserved).
//   - Per-service entitlements are appended on top of the shared ones.
//   - Per-service frameworks override the group-level frameworks for that service.
//   - Duplicate entitlements (same type+name+mode) are removed; the first
//     occurrence wins so compose-synthesised entitlements take precedence.
//   - Per-service readiness/hooks from the companion replace (not merge with)
//     any x-wendy-derived values for that service, wholesale per field.
//   - The companion's *top-level* readiness/hooks are deliberately never
//     copied onto per-service configs: they are an app-level fallback
//     reserved for a later stage, and copying hooks.postStart.agent
//     per-service would run it in every container.
func ApplyComposeCompanion(appCfg *appconfig.AppConfig, companion *appconfig.AppConfig, serviceName string) {
	if companion == nil {
		return
	}
	appCfg.AppID = companion.AppID
	appCfg.ServiceName = serviceName
	appCfg.Isolation = companion.Isolation
	appCfg.Frameworks = companion.Frameworks
	svc := companion.Services[serviceName]
	wendyEntitlements := companion.ContainerEntitlements(svc)
	if _, virtual := appconfig.VirtualNetwork(wendyEntitlements); virtual {
		// The companion owns peer publication. Importing Compose host ports
		// here would silently publish them to Wendy peers.
		appCfg.Entitlements = slices.DeleteFunc(appCfg.Entitlements, func(e appconfig.Entitlement) bool {
			return e.Type == appconfig.EntitlementNetwork && (e.Mode == "bridge" || e.Mode == "")
		})
	}
	appCfg.Entitlements = append(appCfg.Entitlements, wendyEntitlements...)
	if svc != nil {
		if svc.Frameworks != nil {
			appCfg.Frameworks = svc.Frameworks
		}
		if svc.Readiness != nil {
			appCfg.Readiness = svc.Readiness
		}
		if svc.Hooks != nil {
			appCfg.Hooks = svc.Hooks
		}
	}
	appCfg.Entitlements = DeduplicateEntitlements(appCfg.Entitlements)
}

// BuildComposeServiceConfigs synthesizes the per-service AppConfig for every
// compose service once: compose-derived fields, then x-wendy lifecycle config,
// then companion overrides. Returned warnings are printed once by the caller.
func BuildComposeServiceConfigs(projectName string, cfg *ComposeConfig, companion *appconfig.AppConfig) (map[string]*appconfig.AppConfig, []string, error) {
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	svcCfgs := make(map[string]*appconfig.AppConfig, len(cfg.Services))
	var warnings []string
	for _, name := range names {
		svc := cfg.Services[name]
		appCfg := ComposeAppConfig(projectName, name, svc, len(cfg.Services))

		readiness, hooks, xWendyWarnings, err := ParseXWendy(svc.XWendy, name)
		if err != nil {
			return nil, nil, err
		}
		appCfg.Readiness, appCfg.Hooks = readiness, hooks
		warnings = append(warnings, xWendyWarnings...)

		ApplyComposeCompanion(appCfg, companion, name)
		if err := appconfig.ValidateVirtualNetwork(appCfg.Entitlements); err != nil {
			return nil, nil, fmt.Errorf("Compose service %q: %w", name, err)
		}

		svcCfgs[name] = appCfg
	}
	return svcCfgs, warnings, nil
}

// DeduplicateEntitlements returns a copy of ents with duplicates removed.
// Two entitlements are considered duplicates when their type and complete
// canonical annotation value are equal; the first occurrence is kept. This
// covers the common cases without collapsing parameterized same-type grants:
//   - GPU declared in both shared and per-service sections
//   - Network mode declared in both compose (network_mode:host) and companion
//   - Persist volumes declared multiple times with the same name and path
//
// Device, GPIO, allowlist, port, and every other entitlement parameter is part
// of EntitlementAnnotationValue, so (for example) ttyUSB0 and ttyUSB1 remain
// two serial entitlements.
func DeduplicateEntitlements(ents []appconfig.Entitlement) []appconfig.Entitlement {
	seen := make(map[string]bool, len(ents))
	out := make([]appconfig.Entitlement, 0, len(ents))
	for _, e := range ents {
		key := e.Type + "\x00" + appconfig.EntitlementAnnotationValue(e)
		if !seen[key] {
			seen[key] = true
			out = append(out, e)
		}
	}
	return out
}

// ServiceOrder resolves Compose dependencies with the same topology rules
// used for multi-service Wendy manifests. It accepts list and mapping forms.
func ServiceOrder(cfg *ComposeConfig) ([]string, error) {
	services := make(map[string]*appconfig.ServiceConfig, len(cfg.Services))
	for name, svc := range cfg.Services {
		var deps []string
		switch svc.DependsOn.Kind {
		case yaml.SequenceNode:
			if err := svc.DependsOn.Decode(&deps); err != nil {
				return nil, fmt.Errorf("service %q depends_on: %w", name, err)
			}
		case yaml.MappingNode:
			var mapping map[string]yaml.Node
			if err := svc.DependsOn.Decode(&mapping); err != nil {
				return nil, fmt.Errorf("service %q depends_on: %w", name, err)
			}
			for dep := range mapping {
				deps = append(deps, dep)
			}
			sort.Strings(deps)
		case 0:
		default:
			return nil, fmt.Errorf("service %q depends_on must be a list or mapping", name)
		}
		services[name] = &appconfig.ServiceConfig{DependsOn: deps}
	}
	return appconfig.ServiceTopoOrder(services)
}
