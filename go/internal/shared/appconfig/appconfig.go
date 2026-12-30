// Package appconfig provides parsing and validation of wendy.json application configuration files.
package appconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// appIDPattern restricts appId to characters that are safe to embed in
// container env vars, OTEL_RESOURCE_ATTRIBUTES (key=value,… format), container
// labels, and the OTel service.name resource attribute. A stray comma, '=',
// space, or newline in appId would otherwise corrupt those downstream uses.
var appIDPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,253}$`)

// serviceNamePattern validates serviceName: a lowercase letter as the first
// character, lowercase letters, digits, or hyphens in the middle, and a letter
// or digit as the last character (RFC 1123 DNS label — no trailing hyphens).
// Capped at 57 chars so the derived mDNS hostname "{serviceName}.local" stays
// within 63 chars total (applying the RFC 1123 label limit conservatively to
// the full hostname rather than just the serviceName component).
var serviceNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,55}[a-z0-9])?$`)

// EntitlementType enumerates the supported entitlement types.
const (
	VirtualNetworkFeature = "virtual-network"
	// ServiceDiscoveryFeature marks agents that apply publish, browse,
	// expose and bindAddress network rules.
	ServiceDiscoveryFeature = "service-discovery"
	EntitlementNetwork      = "network"
	EntitlementBluetooth    = "bluetooth"
	// EntitlementAvahi grants an app its own Avahi mDNS stack: the agent
	// runs a per-container avahi-daemon inside the app network namespace
	// and exposes only that instance over a filtered D-Bus socket. Apps use
	// stock avahi-compat (dns_sd.h) or native Avahi clients with no special
	// socket handling; the daemon multicasts on the app bridge exactly like
	// any other speaker, so the existing catalog bridge picks publications
	// up transparently.
	EntitlementAvahi = "avahi"
	// EntitlementNAN grants direct control of the host's NAN management socket.
	// Network access for NDP traffic is a separate entitlement.
	EntitlementNAN     = "nan"
	EntitlementVideo   = "video"
	EntitlementGPU     = "gpu"
	EntitlementNPU     = "npu"
	EntitlementPersist = "persist"
	EntitlementAudio   = "audio"
	EntitlementCamera  = "camera"
	EntitlementUSB     = "usb"
	EntitlementI2C     = "i2c"
	EntitlementGPIO    = "gpio"
	EntitlementSPI     = "spi"
	EntitlementInput   = "input"
	EntitlementSerial  = "serial"
	EntitlementMCP     = "mcp"
	EntitlementDisplay = "display"
	// EntitlementEpisodeWrite grants write access to the device's episode
	// recorder through the app-private episode event socket, and nothing else.
	// The app pushes its own event and prediction records into whatever
	// episodes are active, so it writes into the recorded training corpus. It
	// is stronger than "may log something": campaign triggers match on
	// application event names and prediction attributes, so an app holding this
	// entitlement can start recordings. It grants no read access to sensors:
	// reading is native, through the agent-fed node the camera entitlement
	// grants.
	EntitlementEpisodeWrite = "episode-write"
	// EntitlementNotifications grants access only to the app-attributed Wendy
	// System Notification API. It does not expose the Agent control plane.
	EntitlementNotifications = "notifications"
	// EntitlementLTEModem lets the app manage the device's LTE modem binding
	// through its private System API socket, including the modem passwords
	// (WDY-4690). Like notifications it exposes no Agent control plane.
	EntitlementLTEModem = "lte-modem"
	// EntitlementAdmin grants full, unauthenticated local control of the agent
	// via its local unix socket — the most security-sensitive entitlement.
	// See entitlements.md for the blast radius.
	EntitlementAdmin = "admin"
	// EntitlementSensorRead grants read-only access to paired generic sensor
	// samples, without provisioning, container control, or credential access.
	EntitlementSensorRead = "sensor-read"
	// EntitlementBuild grants the namespace/mount privileges a nested container
	// builder (BuildKit) needs — CAP_SYS_ADMIN plus the unshare/userns-clone
	// syscalls the default seccomp profile denies. It is privileged-equivalent
	// (container→host escape surface); grant only to fully-trusted first-party
	// apps. See entitlements.md for the blast radius.
	EntitlementBuild = "build"
	// EntitlementHTTP grants no additional container privileges by itself; it
	// declares the app's primary HTTP port so clients (wendy run, remote
	// management apps) can discover and open it. See entitlements.md.
	EntitlementHTTP = "http"
	// EntitlementArduinoBridge reaches the microcontroller's sketch through
	// Arduino's router: the agent mounts its socket directory and sets APP_SOCKET.
	EntitlementArduinoBridge = "arduino-bridge"
	// EntitlementDevice grants CDI devices provided by driver add-ons.
	EntitlementDevice = "device"
)

// ValidEntitlementTypes is the set of all recognized entitlement type strings.
var ValidEntitlementTypes = []string{
	EntitlementNetwork,
	EntitlementBluetooth,
	EntitlementAvahi,
	EntitlementNAN,
	EntitlementVideo,
	EntitlementGPU,
	EntitlementNPU,
	EntitlementPersist,
	EntitlementAudio,
	EntitlementCamera,
	EntitlementUSB,
	EntitlementI2C,
	EntitlementGPIO,
	EntitlementSPI,
	EntitlementInput,
	EntitlementSerial,
	EntitlementMCP,
	EntitlementDisplay,
	EntitlementEpisodeWrite,
	EntitlementNotifications,
	EntitlementLTEModem,
	EntitlementAdmin,
	EntitlementSensorRead,
	EntitlementBuild,
	EntitlementHTTP,
	EntitlementArduinoBridge,
	EntitlementDevice,
}

// FrameworkROS2 is the "ros2" key under wendy.json's "frameworks" object.
const FrameworkROS2 = "ros2"

// ValidFrameworkTypes is the set of all recognized top-level keys under the
// "frameworks" object in wendy.json (currently just ROS 2 — see
// FrameworksConfig). Kept alongside ValidEntitlementTypes so both surfaces
// give the same quality of "here's what's actually valid" feedback.
var ValidFrameworkTypes = []string{FrameworkROS2}

var deprecatedEntitlementReplacements = map[string]string{
	EntitlementVideo: EntitlementCamera,
}

// allowedKeys maps each entitlement type to the set of JSON keys that are valid for it.
var allowedKeys = map[string][]string{
	EntitlementNetwork:       {"type", "mode", "ports", "serviceCIDR", "internet", "publish", "browse"},
	EntitlementBluetooth:     {"type", "mode"},
	EntitlementAvahi:         {"type"},
	EntitlementNAN:           {"type"},
	EntitlementVideo:         {"type", "mode", "allowlist", "format", "stamp", "preset", "size"},
	EntitlementGPU:           {"type"},
	EntitlementNPU:           {"type"},
	EntitlementPersist:       {"type", "name", "path"},
	EntitlementAudio:         {"type"},
	EntitlementCamera:        {"type", "mode", "allowlist", "format", "stamp", "preset", "size", "user", "password"},
	EntitlementUSB:           {"type"},
	EntitlementI2C:           {"type", "device"},
	EntitlementGPIO:          {"type", "pins"},
	EntitlementSPI:           {"type"},
	EntitlementInput:         {"type"},
	EntitlementSerial:        {"type", "device"},
	EntitlementMCP:           {"type", "port"},
	EntitlementDisplay:       {"type"},
	EntitlementEpisodeWrite:  {"type", "streams"},
	EntitlementNotifications: {"type"},
	EntitlementLTEModem:      {"type"},
	EntitlementAdmin:         {"type"},
	EntitlementSensorRead:    {"type"},
	EntitlementBuild:         {"type"},
	EntitlementHTTP:          {"type", "port"},
	EntitlementArduinoBridge: {"type"},
	EntitlementDevice:        {"type", "cdi"},
}

// Platform constants identify the target hardware family.
const (
	PlatformLinux     = "linux"
	PlatformWendyOS   = "wendyos"
	PlatformWendyLite = "wendy-lite"
	PlatformDarwin    = "darwin"
)

// FileSyncEntry describes a file or directory to sync to the device's app
// working directory before the app starts. Path is relative to wendy.json.
// To is the destination path relative to the app working directory; it
// defaults to Path (with any leading ./ stripped) when omitted.
type FileSyncEntry struct {
	Path string `json:"path"`
	To   string `json:"to,omitempty"`
}

// RunConfig holds runtime configuration applied when the app is started.
type RunConfig struct {
	Command string   `json:"command,omitempty"`
	Cwd     string   `json:"cwd,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// ROS2Config holds ROS 2 runtime configuration for a container.
type ROS2Config struct {
	// DomainID is the explicit ROS_DOMAIN_ID. When nil, a stable hash of
	// the appId in the range 0–232 is injected instead (WDY-884).
	DomainID *int `json:"domainId,omitempty"`
	// RMW selects the ROS middleware implementation. Accepts short names
	// ("cyclonedds", "fastrtps") or full identifiers ("rmw_cyclonedds_cpp").
	// Defaults to CycloneDDS.
	RMW string `json:"rmw,omitempty"`
	// Distro is the ROS 2 distribution the app targets (e.g. "humble",
	// "jazzy"). The agent uses it to pick the matching CLI sidecar image.
	// Defaults to "humble".
	Distro string `json:"distro,omitempty"`
	// Scope says who can see the app's ROS 2 topics: only the app ("app"),
	// every app on the device ("device", the default), the device plus its
	// directly attached hardware ("peripherals"), or the network ("network").
	Scope string `json:"scope,omitempty"`
	// DiscoveryScope is the deprecated predecessor of Scope: "app" behaves as
	// scope "device" and "host" as scope "network". When both are set, scope
	// wins; discoveryScope is only read by agents that predate scope.
	DiscoveryScope string `json:"discoveryScope,omitempty"`
}

// FrameworksConfig holds optional framework-level configuration (e.g. ROS 2).
// It is nested under the "frameworks" key in wendy.json (WDY-1339).
type FrameworksConfig struct {
	ROS2 *ROS2Config `json:"ros2,omitempty"`
}

// SimulationConfig selects an app-authored backend only on a matching managed
// robot VM. Entitlements replace the hardware grants; Env overlays service Env.
// It does not claim USB/firmware emulation.
type SimulationConfig struct {
	Profile      string            `json:"profile"`
	Entitlements []Entitlement     `json:"entitlements"`
	Env          map[string]string `json:"env,omitempty"`
}

func (sim *SimulationConfig) validate(prefix string) error {
	if sim == nil {
		return nil
	}
	if sim.Profile != "rosmaster-r2" && sim.Profile != "go2" && sim.Profile != "g1" && sim.Profile != "so101" {
		return fmt.Errorf("%s.profile: expected rosmaster-r2, go2, g1 or so101", prefix)
	}
	if len(sim.Entitlements) == 0 {
		return fmt.Errorf("%s.entitlements: explicitly declare the simulator grants", prefix)
	}
	if err := validateManifestEntitlements(sim.Entitlements, prefix+".entitlement"); err != nil {
		return err
	}
	return ValidateEnv(prefix+".env", sim.Env)
}

// ServiceConfig holds the per-service build and runtime configuration for a
// multi-service wendy.json (the services map).
type ServiceConfig struct {
	Simulation *SimulationConfig `json:"simulation,omitempty"`

	// Context is the build context directory, relative to wendy.json.
	// Required for standalone multi-service apps; omitted in compose companion files.
	Context      string            `json:"context"`
	Entitlements []Entitlement     `json:"entitlements,omitempty"`
	DependsOn    []string          `json:"dependsOn,omitempty"`
	Frameworks   *FrameworksConfig `json:"frameworks,omitempty"`
	// Env are environment variables injected into this service's container.
	// Values may reference host env vars via ${VAR}; `wendy run` expands them
	// at deploy time (see resolveServiceEnv) and sends the result in the
	// CreateContainerRequest, which the agent validates and applies.
	Env map[string]string `json:"env,omitempty"`
	// Resources optionally caps this service's CPU/memory/PID usage, overriding
	// any app-level resources wholesale.
	Resources *ResourceLimits `json:"resources,omitempty"`
	// Readiness gates only this service's postStart hooks — it never delays
	// other services' startup order (that is dependsOn/WDY-879 territory).
	Readiness *ReadinessConfig `json:"readiness,omitempty"`
	Hooks     *HooksConfig     `json:"hooks,omitempty"`
}

// ComponentConfig references one app of a fleet (WDY-1755/1776). The fleet
// manifest describes topology, not app config: each component points at an app
// directory (Path) whose own wendy.json defines the app's build/runtime config,
// and lists the device Tags the app deploys to. There is no group/central
// distinction — "central" is just a conventional tag.
type ComponentConfig struct {
	// Path is the app directory, relative to wendy-fleet.json. It must contain a
	// wendy.json defining the app. Required.
	Path string `json:"path"`
	// Tags select the devices this component deploys to: a device matches when
	// any tag matches its name (glob, e.g. "camera-*"). Required, non-empty.
	Tags []string `json:"tags"`
	// Expose declares the endpoint this component serves, for cross-component
	// discovery. Interim — WDY-1777 moves discovery to mDNS advertising.
	Expose *ComponentExpose `json:"expose,omitempty"`
	// Discovers wires another component's live endpoints into this one.
	Discovers []DiscoverRef `json:"discovers,omitempty"`
}

// ComponentExpose declares the network endpoint a component serves so the
// platform can advertise it for cross-device discovery. Named "expose" rather
// than "service" to avoid collision with the multi-container Services map.
type ComponentExpose struct {
	Name string `json:"name,omitempty"`
	Port int    `json:"port"`
	Path string `json:"path,omitempty"`
}

// DiscoverRef wires one component's live endpoints into another. The resolved
// peer list is injected into the consuming container as a JSON snapshot under
// the env var named by As, plus a live discovery API under WENDY_DISCOVERY_URL.
type DiscoverRef struct {
	Component string `json:"component"`
	As        string `json:"as"`
}

// DiscoveryURLEnvVar is the env var the platform auto-injects into any component
// that declares a "discovers" entry, pointing at a local discovery API the app
// can poll/subscribe to for live membership. It is reserved: a discovers[].as
// may not reuse it.
const DiscoveryURLEnvVar = "WENDY_DISCOVERY_URL"

// envVarNamePattern matches a POSIX-portable environment variable name.
var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ReservedEnvPrefixes are environment variable prefixes a caller may never
// set: the dynamic linkers' (code injection) and the agent's own WENDY_*
// variables (device and app identity the agent sets).
var ReservedEnvPrefixes = []string{"LD_", "DYLD_", "WENDY_"}

// MaxEnvEntries and MaxEnvEntryLen bound the environment a caller supplies
// (SOC2-CC6, NIST-SI-10): no OCI spec bloat through unbounded injection.
const (
	MaxEnvEntries  = 512
	MaxEnvEntryLen = 32 * 1024
)

// ValidateRequiredEnv checks requiredEnv against env: each name is a key of
// env (its default there may be empty), and listed once.
func ValidateRequiredEnv(required []string, env map[string]string) error {
	for i, name := range required {
		if _, ok := env[name]; !ok {
			return fmt.Errorf("requiredEnv: %q is not in env; add it to env with its default (it may be empty)", name)
		}
		if slices.Contains(required[:i], name) {
			return fmt.Errorf("requiredEnv: %q is listed twice; list it once", name)
		}
	}
	return nil
}

// ValidateEnvEntries checks caller-supplied KEY=value entries: bounded, no
// NUL, CR or LF, a POSIX name, and no reserved prefix (case-insensitive).
// The container runtime applies it to every create, and a deployment's
// configuration is held to it when its statement arrives.
func ValidateEnvEntries(entries []string) error {
	if len(entries) > MaxEnvEntries {
		return fmt.Errorf("too many env entries: %d exceeds limit of %d (SOC2-CC6, NIST-SI-10)", len(entries), MaxEnvEntries)
	}
	for _, kv := range entries {
		if len(kv) > MaxEnvEntryLen {
			return fmt.Errorf("env entry exceeds maximum length of %d bytes (SOC2-CC6, NIST-SI-10)", MaxEnvEntryLen)
		}
		key, _, ok := strings.Cut(kv, "=")
		if strings.ContainsAny(kv, "\x00\n\r") {
			return fmt.Errorf("env entry %q contains a forbidden control character (NUL, CR or LF)", printable(key))
		}
		if !ok {
			return fmt.Errorf("env entry missing '=' separator: %q", printable(kv))
		}
		// The pattern also closes the leading-whitespace bypass (" LD_PRELOAD")
		// and the Unicode case-folding bypass that strings.ToUpper alone cannot.
		if !envVarNamePattern.MatchString(key) {
			return fmt.Errorf("env key %q is not a valid POSIX environment variable name (SOC2-CC6, NIST-SI-10)", printable(key))
		}
		upper := strings.ToUpper(key) // ASCII after the pattern check
		for _, prefix := range ReservedEnvPrefixes {
			if strings.HasPrefix(upper, prefix) {
				return fmt.Errorf("env key %q is reserved and cannot be set by callers (SOC2-CC6, NIST-SI-10)", key)
			}
		}
	}
	return nil
}

// AgentEnvPrefixes and AgentEnvNames are variables the agent sets in a
// container itself (ROS 2 networking, OpenTelemetry identity and export). A
// deployment's configuration may not set them: the agent's value would
// silently win, or the app could take another app's log identity.
var (
	AgentEnvPrefixes = []string{"ROS_", "OTEL_"}
	AgentEnvNames    = []string{"RMW_IMPLEMENTATION", "CYCLONEDDS_URI"}
)

// IsAgentEnvName reports whether the agent sets name itself (case-insensitive).
func IsAgentEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range AgentEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return slices.Contains(AgentEnvNames, upper)
}

// printable shortens s for an error message and masks control characters.
func printable(s string) string {
	s = s[:min(len(s), 80)]
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

// IsEnvVarName reports whether name is a POSIX-portable environment variable
// name.
func IsEnvVarName(name string) bool { return envVarNamePattern.MatchString(name) }

// AppConfig represents the wendy.json application configuration.
type AppConfig struct {
	AppID string     `json:"appId"`
	HIL   *HILConfig `json:"hil,omitempty"`
	// ServiceName is set when this AppConfig describes a single service within
	// a multi-service app.  When non-empty the agent uses the
	// {appId}_{serviceName} container naming convention (WDY-878).
	ServiceName string `json:"serviceName,omitempty"`
	Version     string `json:"version,omitempty"`
	// RestartPolicy supplies the default for wendy run; explicit CLI flags win.
	RestartPolicy string           `json:"restartPolicy,omitempty"`
	Platform      string           `json:"platform,omitempty"`
	Language      string           `json:"language,omitempty"`
	Xcode         *XcodeConfig     `json:"xcode,omitempty"`
	Run           *RunConfig       `json:"run,omitempty"`
	Entitlements  []Entitlement    `json:"entitlements,omitempty"`
	Readiness     *ReadinessConfig `json:"readiness,omitempty"`
	Hooks         *HooksConfig     `json:"hooks,omitempty"`
	Python        *PythonConfig    `json:"python,omitempty"`
	Debug         bool             `json:"debug,omitempty"`
	Files         []FileSyncEntry  `json:"files,omitempty"`
	// Brewfile is an optional Homebrew Bundle manifest path for native Darwin
	// deployments. It is relative to wendy.json and synced to the target Mac
	// before the agent runs `brew bundle --file`.
	Brewfile string `json:"brewfile,omitempty"`
	// Isolation sets the namespace isolation mode for multi-container deployments
	// (e.g. "shared-ipc"). Enforced by the agent at container creation time.
	Isolation string `json:"isolation,omitempty"`
	// Frameworks holds optional framework-level configuration (e.g. ROS 2).
	// Nested under "frameworks" per WDY-1339.
	Frameworks *FrameworksConfig         `json:"frameworks,omitempty"`
	Services   map[string]*ServiceConfig `json:"services,omitempty"`
	// Resources optionally caps the app's CPU/memory/PID usage. For
	// multi-service apps it is the default; a service may override it.
	Resources *ResourceLimits `json:"resources,omitempty"`
	// Env are environment variables injected into the app's container. For a
	// single-container app this is the only place to declare them; for a
	// multi-service app it is the default, and a service's own env overrides it
	// key by key. Values may reference host env vars via ${VAR}, expanded by
	// `wendy run` at deploy time (see ServiceConfig.Env).
	Env map[string]string `json:"env,omitempty"`
	// RequiredEnv names the settings a deployment must give a non-empty value
	// (sem 2026-11-13 11:01). Each is also a key of Env, whose value there is
	// the default shown and may be empty; an empty value is never required by
	// itself. Clients check it; the device does nothing with it.
	RequiredEnv []string `json:"requiredEnv,omitempty"`
	// MCU is the Arduino sketch flashed to the board's microcontroller.
	MCU *MCUConfig `json:"mcu,omitempty"`
}

// ContainerName returns the container identifier for this app config.
// For multi-service apps (ServiceName != "") it returns "{AppID}_{ServiceName}";
// for single-container apps it returns AppID.
// "_" is the separator because containerd container IDs must match
// ^[A-Za-z0-9]+(?:[._-](?:[A-Za-z0-9]+))*$ and "/" is not permitted.
func (a *AppConfig) ContainerName() string {
	if a.ServiceName != "" {
		return a.AppID + "_" + a.ServiceName
	}
	return a.AppID
}

// XcodeConfig holds Xcode-specific build settings.
type XcodeConfig struct {
	Scheme string `json:"scheme,omitempty"`
}

// ReadinessConfig defines a probe the CLI uses to determine when the app is ready.
type ReadinessConfig struct {
	TCPSocket      *TCPSocketProbe `json:"tcpSocket,omitempty"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"` // Default 30
}

// TCPSocketProbe checks readiness by dialing a TCP port.
type TCPSocketProbe struct {
	Port int `json:"port"`
}

// HILConfig describes the inference project used by run --hil.
// Project, Inputs and SimulatorBuildFile are relative to the simulator project.
// BuildFile and BuildFilesByGPUArch are relative to the inference project.
type HILConfig struct {
	Project             string            `json:"project"`
	Inputs              []string          `json:"inputs"`
	BuildFile           string            `json:"buildFile"`
	BuildFilesByGPUArch map[string]string `json:"buildFilesByGPUArch,omitempty"`
	SimulatorBuildFile  string            `json:"simulatorBuildFile"`
	Port                int               `json:"port"`
	URLEnv              string            `json:"urlEnv"`
	HealthPath          string            `json:"healthPath"`
	HealthSchema        string            `json:"healthSchema,omitempty"`
	TokenEnv            string            `json:"tokenEnv,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
}

// UnmarshalJSON rejects HIL typos before they can silently disable protocol checks.
func (c *HILConfig) UnmarshalJSON(data []byte) error {
	type plain HILConfig
	var parsed plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		return fmt.Errorf("hil: %w", err)
	}
	*c = HILConfig(parsed)
	return nil
}

// HooksConfig holds optional lifecycle hook commands.
type HooksConfig struct {
	PostStart *HookCommand `json:"postStart,omitempty"`
}

// PostStartAgentHookMetadataKey carries hooks.postStart.agent on start RPCs
// that should run the agent-side postStart hook.
const PostStartAgentHookMetadataKey = "wendy-post-start-agent-command"

// NamespaceOwnerMetadataKey names, on ValidateContainer, the container that a
// multi-service deployment creates first and that shared-namespace services
// of the same deployment join.
const NamespaceOwnerMetadataKey = "wendy-validate-namespace-owner"

// HookCommand holds CLI and agent-side commands for a lifecycle hook.
//
// OpenURL is the portable way to open a URL in the developer's default browser
// at hook time — the CLI dispatches it directly without a shell, so it works
// uniformly on macOS, Linux, and Windows. Prefer it over `cli: "open …"` /
// `cli: "xdg-open …"` / `cli: "start …"`, which are platform-specific.
type HookCommand struct {
	OpenURL string `json:"openURL,omitempty"` // URL to open in the developer's default browser
	CLI     string `json:"cli,omitempty"`     // Command to run on the developer's machine
	Agent   string `json:"agent,omitempty"`   // Command to run on the device
}

// PythonConfig holds Python-specific configuration.
type PythonConfig struct {
	SourceRoot string `json:"sourceRoot,omitempty"`
}

// PortMapping maps a host port to a container port for network entitlements.
type PortMapping struct {
	Host      uint16 `json:"externalPort,omitempty"`
	Container uint16 `json:"containerPort"`
	// Empty is TCP for compatibility with existing app manifests.
	Protocol    string   `json:"protocol,omitempty"`
	Expose      []string `json:"expose,omitempty"`
	BindAddress string   `json:"bindAddress,omitempty"`
}

// CameraModeDirect is the camera entitlement mode that gives the app the real
// device. Any other value, or none, shares the camera with other apps.
const CameraModeDirect = "direct"

// Results of CameraShareChoice.
const (
	CameraShareShared = "shared"
	CameraShareDirect = "direct"
)

// CameraShareChoice reports how the app gets its camera: "" without a camera or
// video entitlement, CameraShareDirect when one has mode exactly "direct", and
// CameraShareShared otherwise.
func CameraShareChoice(entitlements []Entitlement) string {
	choice := ""
	for _, e := range entitlements {
		if !isCameraEntitlement(e) {
			continue
		}
		if e.Mode == CameraModeDirect {
			return CameraShareDirect
		}
		choice = CameraShareShared
	}
	return choice
}

// What a camera entitlement's node carries: decoded pictures, the camera's own
// frames, or H.264 with one whole frame per buffer.
const (
	CameraFormatPixels = "pixels"
	CameraFormatNative = "native"
	CameraFormatH264   = "h264"
)

// What the timestamp field of each frame on the node holds: the capture time or
// the agent's frame number.
const (
	CameraStampTime  = "time"
	CameraStampFrame = "frame"
)

// CameraFormats and CameraStamps list the accepted values; the first of each is
// the default. wendy.schema.json repeats them as enums.
var (
	CameraFormats = []string{CameraFormatPixels, CameraFormatNative, CameraFormatH264}
	CameraStamps  = []string{CameraStampTime, CameraStampFrame}
)

// CameraSize is the size a camera entry states for its node, in pixels. The
// zero value states none: the camera's capture then chooses the size.
type CameraSize struct{ Width, Height uint32 }

var cameraSizePattern = regexp.MustCompile(`^[1-9][0-9]{0,4}x[1-9][0-9]{0,4}$`)

// statedCameraSizePattern is what an entitlement may state: a width and a
// height that are even and at least 16, since a node's pictures are YUYV,
// which holds its colour for two pixels at a time. wendy.schema.json repeats
// the pattern.
var statedCameraSizePattern = regexp.MustCompile(`^(1[68]|[2-9][02468]|[1-9][0-9]{1,3}[02468])x(1[68]|[2-9][02468]|[1-9][0-9]{1,3}[02468])$`)

// ParseCameraSize reads a size written as WxH, for example "1920x1080".
func ParseCameraSize(value string) (CameraSize, bool) {
	if !cameraSizePattern.MatchString(value) {
		return CameraSize{}, false
	}
	width, height, _ := strings.Cut(value, "x")
	w, _ := strconv.ParseUint(width, 10, 32)
	h, _ := strconv.ParseUint(height, 10, 32)
	return CameraSize{Width: uint32(w), Height: uint32(h)}, true
}

// String reads "1920x1080", and "" for no size.
func (s CameraSize) String() string {
	if s == (CameraSize{}) {
		return ""
	}
	return fmt.Sprintf("%dx%d", s.Width, s.Height)
}

// CameraFormatsServedFor lists the formats a node may carry for an app that
// asks for one, the asked format first: the first the camera can be declared in
// is served. Pictures stand in for a format the camera cannot provide, and the
// camera's own frames for pictures that cannot be made from them.
func CameraFormatsServedFor(asked string) []string {
	served := []string{asked}
	for _, format := range []string{CameraFormatPixels, CameraFormatNative} {
		if format != asked {
			served = append(served, format)
		}
	}
	return served
}

func isCameraEntitlement(e Entitlement) bool {
	return e.Type == EntitlementCamera || e.Type == EntitlementVideo
}

func knownOrDefault(value string, accepted []string) string {
	if slices.Contains(accepted, value) {
		return value
	}
	return accepted[0]
}

// CameraIdentity holds the identifiers one camera is shown to users by. A
// camera may lack any of them.
type CameraIdentity struct {
	// Path is the device path, for example "/dev/video0".
	Path string
	// StableID is the stable id as the camera list prints it, for example
	// "by-id:usb-046d_HD_Pro_Webcam_C920-video-index0".
	StableID string
	Name     string
}

const (
	cameraPathScheme         = "v4l2:"
	cameraStableIDByIDScheme = "by-id:"
)

// What an entry names a camera by, the most specific first. A "by-id:" stable
// id follows the camera and a "by-path:" one its port, where the device path is
// whichever camera the kernel numbered there since boot and the name is shared
// by every camera of the model.
const (
	cameraByStableID = iota
	cameraByPath
	cameraByName
	cameraNamingRanks
)

const (
	cameraByNoAllowlist = cameraNamingRanks
	cameraRanks         = cameraNamingRanks + 1
)

// cameraSpellings lists, by rank, what an allowlist entry may hold to name one
// camera.
type cameraSpellings [cameraNamingRanks][]string

func (c CameraIdentity) spellings() cameraSpellings {
	var spellings cameraSpellings
	if c.StableID != "" {
		spellings[cameraByStableID] = []string{c.StableID}
		if bare, tagged := strings.CutPrefix(c.StableID, cameraStableIDByIDScheme); tagged && bare != "" {
			spellings[cameraByStableID] = append(spellings[cameraByStableID], bare)
		}
	}
	if c.Path != "" {
		spellings[cameraByPath] = []string{c.Path, cameraPathScheme + c.Path}
	}
	if c.Name != "" {
		spellings[cameraByName] = []string{c.Name}
	}
	return spellings
}

// NamedBy reports whether an allowlist entry names the camera.
func (c CameraIdentity) NamedBy(entry string) bool {
	spellings := c.spellings()
	return slices.ContainsFunc(spellings[:], func(accepted []string) bool { return slices.Contains(accepted, entry) })
}

// cameraClaim is the settings one entry asks for a camera, and the allowlist
// entry it names the camera by; by is "" for an entry without an allowlist.
type cameraClaim struct {
	by            string
	format, stamp string
	preset        EncodePreset
	size          CameraSize
}

func (c cameraClaim) sizeAsked() string {
	if c.size == (CameraSize{}) {
		return "no size"
	}
	return c.size.String()
}

func (c cameraClaim) presetAsked() string {
	if c.preset == EncodePresetUnset {
		return "no preset"
	}
	return c.preset.String()
}

func (c cameraClaim) asker() string {
	if c.by == "" {
		return "an entry without an allowlist"
	}
	return fmt.Sprintf("allowlist entry %q", c.by)
}

// listClaims describes each claim, sorted and without repeats, so the text
// does not depend on entry order.
func listClaims(claims []cameraClaim, describe func(cameraClaim) string) string {
	described := make([]string, len(claims))
	for i, c := range claims {
		described[i] = describe(c)
	}
	slices.Sort(described)
	return strings.Join(slices.Compact(described), ", ")
}

// CameraNodeSettings reports the format and stamp of the node an app gets for
// a camera, and the encoder preset the app states for it. An entry's allowlist names the camera by its stable id (as the
// camera list prints it, or without a "by-id:" prefix), its device path (alone
// or after "v4l2:") or its name. An entry naming the stable id decides before
// one naming the path, which decides before one naming the name, which decides
// before an entry without an allowlist; with none, the defaults apply.
//
// The result does not depend on the order of the entries, because the agent
// rebuilds them from container labels sorted by type and never sees manifest
// order: when the deciding entries disagree on a setting, that setting is the
// default, and no preset is stated. The labels may also come from a newer or
// older command line, so a value this build does not know resolves to the
// default, and a preset it does not know states none.
//
// conflicts holds one sentence for each setting on which the entries that
// apply to the camera differ, the format's first and the size's
// (CameraNodeSize) last. They quote allowlist entries as written, which is not
// where the camera is now.
func CameraNodeSettings(entitlements []Entitlement, camera CameraIdentity) (format, stamp string, preset EncodePreset, conflicts []string) {
	node := settleCameraNode(entitlements, camera.spellings())
	return node.format, node.stamp, node.preset, node.conflicts
}

// CameraNodeSize reports the size the app states for the node it gets for a
// camera, settled as CameraNodeSettings settles the preset: none when the
// deciding entries state none or disagree, and none for a value this build
// cannot read.
func CameraNodeSize(entitlements []Entitlement, camera CameraIdentity) CameraSize {
	return settleCameraNode(entitlements, camera.spellings()).size
}

// CameraNodeSettingsByPathOrName is CameraNodeSettings as an agent from before
// stable ids resolves it: an allowlist entry names a camera only by its exact
// device path or its exact name.
func CameraNodeSettingsByPathOrName(entitlements []Entitlement, cameraPath, cameraName string) (format, stamp string, preset EncodePreset, conflicts []string) {
	var spellings cameraSpellings
	if cameraPath != "" {
		spellings[cameraByPath] = []string{cameraPath}
	}
	if cameraName != "" {
		spellings[cameraByName] = []string{cameraName}
	}
	node := settleCameraNode(entitlements, spellings)
	return node.format, node.stamp, node.preset, node.conflicts
}

type settledCameraNode struct {
	format, stamp string
	preset        EncodePreset
	size          CameraSize
	conflicts     []string
}

func settleCameraNode(entitlements []Entitlement, spellings cameraSpellings) (node settledCameraNode) {
	var claims [cameraRanks][]cameraClaim
	for _, e := range entitlements {
		if !isCameraEntitlement(e) || e.Mode == CameraModeDirect {
			continue
		}
		claim := cameraClaim{format: knownOrDefault(e.Format, CameraFormats), stamp: knownOrDefault(e.Stamp, CameraStamps), preset: ParseEncodePreset(e.Preset)}
		claim.size, _ = ParseCameraSize(e.Size)
		if len(e.Allowlist) == 0 {
			claims[cameraByNoAllowlist] = append(claims[cameraByNoAllowlist], claim)
			continue
		}
		for rank, accepted := range spellings {
			named := slices.IndexFunc(e.Allowlist, func(entry string) bool { return slices.Contains(accepted, entry) })
			if named >= 0 {
				claim.by = e.Allowlist[named]
				claims[rank] = append(claims[rank], claim)
				break
			}
		}
	}
	deciding := slices.IndexFunc(claims[:], func(tier []cameraClaim) bool { return len(tier) > 0 })
	if deciding < 0 {
		return settledCameraNode{format: CameraFormats[0], stamp: CameraStamps[0]}
	}
	settle := func(setting, fallback string, asked func(cameraClaim) string) string {
		ask := func(c cameraClaim) string { return c.asker() + " asks for " + asked(c) }
		served := asked(claims[deciding][0])
		differs := func(c cameraClaim) bool { return asked(c) != served }
		if slices.ContainsFunc(claims[deciding], differs) {
			node.conflicts = append(node.conflicts, fmt.Sprintf("%s falls back to %s: the entries deciding for this camera disagree (%s)",
				setting, fallback, listClaims(claims[deciding], ask)))
			return fallback
		}
		var passedOver []cameraClaim
		for _, tier := range claims[deciding+1:] {
			for _, c := range tier {
				if differs(c) {
					passedOver = append(passedOver, c)
				}
			}
		}
		if len(passedOver) > 0 {
			node.conflicts = append(node.conflicts, fmt.Sprintf("%s is %s (asked by %s); passed over: %s",
				setting, served, listClaims(claims[deciding], cameraClaim.asker), listClaims(passedOver, ask)))
		}
		return served
	}
	node.format = settle("format", CameraFormats[0], func(c cameraClaim) string { return c.format })
	node.stamp = settle("stamp", CameraStamps[0], func(c cameraClaim) string { return c.stamp })
	node.preset = ParseEncodePreset(settle("preset", cameraClaim{}.presetAsked(), cameraClaim.presetAsked))
	node.size, _ = ParseCameraSize(settle("size", cameraClaim{}.sizeAsked(), cameraClaim.sizeAsked))
	return node
}

// CameraAllowlistEntries lists, in manifest order and once each, the allowlist
// entries of the entries that configure a camera node. A direct entry
// configures none.
func CameraAllowlistEntries(entitlements []Entitlement) []string {
	var entries []string
	for _, e := range entitlements {
		if !isCameraEntitlement(e) || e.Mode == CameraModeDirect {
			continue
		}
		for _, entry := range e.Allowlist {
			if !slices.Contains(entries, entry) {
				entries = append(entries, entry)
			}
		}
	}
	return entries
}

// Entitlement represents a single entitlement entry in wendy.json.
type Entitlement struct {
	ServiceDiscoveryPolicy
	Streams   map[string]RecordingStream `json:"streams,omitempty"`
	Type      string                     `json:"type"`
	Mode      string                     `json:"mode,omitempty"`      // Network, Bluetooth, Video, Camera ("direct")
	Allowlist []string                   `json:"allowlist,omitempty"` // Camera, Video
	Format    string                     `json:"format,omitempty"`    // Camera, Video
	Stamp     string                     `json:"stamp,omitempty"`     // Camera, Video
	Preset    string                     `json:"preset,omitempty"`    // Camera, Video
	Size      string                     `json:"size,omitempty"`      // Camera, Video
	Name      string                     `json:"name,omitempty"`      // Persist
	Path      string                     `json:"path,omitempty"`      // Persist
	Device    string                     `json:"device,omitempty"`    // I2C, Serial
	CDI       []string                   `json:"cdi,omitempty"`       // Device
	Pins      []int                      `json:"pins,omitempty"`      // GPIO
	Ports     []PortMapping              `json:"ports,omitempty"`     // Network
	Port      int                        `json:"port,omitempty"`      // MCP, HTTP
	// User and Password are optional credentials for a network camera. Local
	// cameras need none, so they are only consulted for an IP camera that reports
	// it has no stored login. Supplying them here means an unattended deploy does
	// not have to answer a prompt; leaving them out means the command line asks
	// once and the agent remembers.
	User     string `json:"user,omitempty"`     // Camera
	Password string `json:"password,omitempty"` // Camera

	// Internet opts a virtual network into ordinary outbound routing and DNS.
	Internet    *bool  `json:"internet,omitempty"`
	ServiceCIDR string `json:"serviceCIDR,omitempty"` // Service route for mesh and virtual modes.
}

// DeprecatedEntitlementReplacement reports the preferred replacement for a deprecated entitlement type.
func DeprecatedEntitlementReplacement(entType string) (string, bool) {
	replacement, ok := deprecatedEntitlementReplacements[entType]
	return replacement, ok
}

// HasEntitlement reports whether the config contains an entitlement of the given type.
func (c *AppConfig) HasEntitlement(entType string) bool {
	for _, e := range c.Entitlements {
		if e.Type == entType {
			return true
		}
	}
	return false
}

// LoadFromFile reads and parses a wendy.json file at the given path.
func LoadFromFile(path string) (*AppConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading wendy.json: %w", err)
	}
	return LoadFromBytes(data)
}

// LoadFromBytes parses a wendy.json from raw bytes.
func LoadFromBytes(data []byte) (*AppConfig, error) {
	var cfg AppConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing wendy.json: %w", err)
	}
	return &cfg, nil
}

// validateAllowlistEntries rejects the two characters an allowlist entry may
// not contain.
//
// An entitlement travels to the device as a container label whose value is a
// comma-separated list of key=value pairs, with list-valued fields such as the
// allowlist folded into one segment by joining on commas
// (EntitlementAnnotationValue in annotation.go).
//
// A comma corrupts that encoding outright. The parser splits on the commas that
// precede a new "key=" and cannot tell those apart from a comma inside an
// entry, so an entry containing one is silently split into two allowlist
// entries, and an entry containing ",key=" is worse: it terminates the
// allowlist and overwrites a sibling field of the entitlement, such as the
// mode.
//
// An '=' does not corrupt anything today, because the parser takes only the
// first '=' of a segment as the separator and keeps the rest as the value. It
// is refused anyway: '=' IS the pair separator, so an entry carrying one is
// ambiguous by construction, and it is the one character that would turn any
// future change to the key-detection rule into silent corruption of exactly
// this field.
//
// No source identifier the platform emits today contains either character, so
// this rejects nothing that works. It is enforced here, at the point where the
// value enters the system from an author's wendy.json, rather than at the codec,
// because the codec has no way to report a problem to the person who can fix it.
func validateAllowlistEntries(allowlist []string, prefix string, index int) error {
	for j, entry := range allowlist {
		if strings.ContainsAny(entry, ",=") {
			return fmt.Errorf("%s[%d]: allowlist[%d] must not contain ',' or '=', got %q; those characters delimit the container label the entitlement is carried in and would corrupt it", prefix, index, j, entry)
		}
	}
	return nil
}

// validateCameraAllowlistEntries rejects an entry of a camera or video
// allowlist that names nothing. Other entitlement types take no meaning from
// an allowlist, and their manifests are not judged by a camera's rule.
func validateCameraAllowlistEntries(e Entitlement, prefix string, index int) error {
	if !isCameraEntitlement(e) {
		return nil
	}
	for j, entry := range e.Allowlist {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("%s[%d]: allowlist[%d] must not be empty or blank, got %q; an entry names a camera by its stable id, device path or name", prefix, index, j, entry)
		}
	}
	return nil
}

func validateCameraNodeSettingValue(e Entitlement, key, value string, accepted []string, prefix string, index int) error {
	if value == "" || slices.Contains(accepted, value) {
		return nil
	}
	quoted := make([]string, len(accepted))
	for i, v := range accepted {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	return fmt.Errorf("%s[%d]: %s %s must be one of %s; got %q", prefix, index, e.Type, key, strings.Join(quoted, ", "), value)
}

// locatedEntitlement is an entitlement with the manifest position error
// messages name it by, for example `services["vision"].entitlement[1]`.
type locatedEntitlement struct {
	Entitlement
	location string
}

func locateEntitlements(entitlements []Entitlement, prefix string) []locatedEntitlement {
	located := make([]locatedEntitlement, len(entitlements))
	for i, e := range entitlements {
		located[i] = locatedEntitlement{Entitlement: e, location: fmt.Sprintf("%s[%d]", prefix, i)}
	}
	return located
}

// containerEntitlements is the one definition of what a service's container
// gets: the app's entitlements, then the service's own. svc may be nil.
func (c *AppConfig) containerEntitlements(name string, svc *ServiceConfig) []locatedEntitlement {
	located := locateEntitlements(c.Entitlements, "entitlement")
	if svc != nil {
		located = append(located, locateEntitlements(svc.Entitlements, fmt.Sprintf("services[%q].entitlement", name))...)
	}
	return located
}

// ContainerEntitlements returns the entitlements a service's container gets:
// the app's, then the service's own. svc may be nil.
func (c *AppConfig) ContainerEntitlements(svc *ServiceConfig) []Entitlement {
	located := c.containerEntitlements("", svc)
	entitlements := make([]Entitlement, len(located))
	for i, e := range located {
		entitlements[i] = e.Entitlement
	}
	return entitlements
}

func validateCameraEntries(entries []locatedEntitlement) error {
	if err := validateCameraNodeSettingsWithDirect(entries); err != nil {
		return err
	}
	if err := validateCameraPresetsHaveAnEncoder(entries); err != nil {
		return err
	}
	return validateCameraClaims(entries)
}

// validateCameraNodeSettingsWithDirect rejects format, stamp, preset or size on any camera or
// video entry of a container that has a direct entry: one direct entry gives
// the whole container the real device (CameraShareChoice), so no entry gets a
// node.
func validateCameraNodeSettingsWithDirect(entries []locatedEntitlement) error {
	direct := slices.IndexFunc(entries, func(e locatedEntitlement) bool {
		return isCameraEntitlement(e.Entitlement) && e.Mode == CameraModeDirect
	})
	if direct < 0 {
		return nil
	}
	for i, e := range entries {
		if !isCameraEntitlement(e.Entitlement) {
			continue
		}
		key := ""
		switch {
		case e.Format != "":
			key = "format"
		case e.Stamp != "":
			key = "stamp"
		case e.Preset != "":
			key = "preset"
		case e.Size != "":
			key = "size"
		default:
			continue
		}
		where := ""
		if i != direct {
			where = " on " + entries[direct].location
		}
		return fmt.Errorf("%s: %s %s cannot be combined with mode %q%s: the app gets the real device, so there is no camera node to configure", e.location, e.Type, key, CameraModeDirect, where)
	}
	return nil
}

// validateCameraPresetsHaveAnEncoder rejects a preset on an entry whose node
// is not H.264: the encoder runs only for an h264 node.
func validateCameraPresetsHaveAnEncoder(entries []locatedEntitlement) error {
	for _, e := range entries {
		if !isCameraEntitlement(e.Entitlement) || e.Preset == "" {
			continue
		}
		if format := knownOrDefault(e.Format, CameraFormats); format != CameraFormatH264 {
			return fmt.Errorf("%s: %s preset applies only to format %q: a node of format %q runs no encoder", e.location, e.Type, CameraFormatH264, format)
		}
	}
	return nil
}

func statedCameraSize(e Entitlement) string {
	size, _ := ParseCameraSize(e.Size)
	return size.String()
}

func quotedOrUnset(value string) string {
	if value == "" {
		return "unset"
	}
	return fmt.Sprintf("%q", value)
}

// spellingWithoutDevice reduces the spellings of one camera that can be told
// to be the same without the device to one: a device path after "v4l2:", and a
// stable id after "by-id:".
func spellingWithoutDevice(entry string) string {
	if path, tagged := strings.CutPrefix(entry, cameraPathScheme); tagged && strings.HasPrefix(path, "/") {
		return path
	}
	if id, tagged := strings.CutPrefix(entry, cameraStableIDByIDScheme); tagged && id != "" && !strings.HasPrefix(id, "/") {
		return id
	}
	return entry
}

// cameraAllowlistOverlap says how two allowlists claim one camera, or "" when
// they are not seen to.
func cameraAllowlistOverlap(earlier, later []string) string {
	for _, b := range later {
		if slices.Contains(earlier, b) {
			return fmt.Sprintf("both allowlists contain %q", b)
		}
	}
	for _, b := range later {
		for _, a := range earlier {
			if spellingWithoutDevice(a) == spellingWithoutDevice(b) {
				return fmt.Sprintf("%q and %q name one camera", a, b)
			}
		}
	}
	return ""
}

// validateCameraClaims rejects two camera or video entries that claim the same
// camera with different node settings. An entry without an allowlist claims
// every camera, and an entry with one claims the cameras it lists, compared as
// written apart from the spellings spellingWithoutDevice reduces. Entries that
// agree after defaults are accepted, because manifests with several plain
// camera entries predate format and stamp. An entry that states no preset or
// no size differs from one that states one.
func validateCameraClaims(entries []locatedEntitlement) error {
	for j, later := range entries {
		if !isCameraEntitlement(later.Entitlement) {
			continue
		}
		for _, earlier := range entries[:j] {
			if !isCameraEntitlement(earlier.Entitlement) {
				continue
			}
			var differences []string
			for _, setting := range []struct {
				key            string
				earlier, later string
			}{
				{"format", knownOrDefault(earlier.Format, CameraFormats), knownOrDefault(later.Format, CameraFormats)},
				{"stamp", knownOrDefault(earlier.Stamp, CameraStamps), knownOrDefault(later.Stamp, CameraStamps)},
				{"preset", ParseEncodePreset(earlier.Preset).String(), ParseEncodePreset(later.Preset).String()},
				{"size", statedCameraSize(earlier.Entitlement), statedCameraSize(later.Entitlement)},
			} {
				if setting.earlier != setting.later {
					differences = append(differences, fmt.Sprintf("%s (%s and %s)", setting.key, quotedOrUnset(setting.earlier), quotedOrUnset(setting.later)))
				}
			}
			if len(differences) == 0 {
				continue
			}
			var overlap string
			switch {
			case len(earlier.Allowlist) == 0 && len(later.Allowlist) == 0:
				overlap = "neither has an allowlist"
			case len(earlier.Allowlist) == 0:
				overlap = earlier.location + " has no allowlist, so it claims every camera"
			case len(later.Allowlist) == 0:
				overlap = later.location + " has no allowlist, so it claims every camera"
			default:
				overlap = cameraAllowlistOverlap(earlier.Allowlist, later.Allowlist)
				if overlap == "" {
					continue
				}
			}
			return fmt.Errorf("%s and %s claim the same camera (%s) but differ in %s; an app gets one node per camera, so entries that claim the same camera must agree", earlier.location, later.location, overlap, strings.Join(differences, " and "))
		}
	}
	return nil
}

// validateEntitlements checks a slice of entitlements for required fields and
// valid types. The prefix string is used in error messages (e.g.
// "entitlement" for top-level or "services[\"foo\"].entitlement" for service-
// level entitlements).
func validateEntitlements(entitlements []Entitlement, prefix string) error {
	if err := ValidateVirtualNetwork(entitlements); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	episodeWriteSeen := false
	for i, e := range entitlements {
		if e.Type == EntitlementEpisodeWrite {
			if episodeWriteSeen {
				return fmt.Errorf("%s: duplicate episode-write entitlement", prefix)
			}
			episodeWriteSeen = true
		}
		if e.Type == "" {
			return fmt.Errorf("%s[%d]: type is required", prefix, i)
		}
		if !slices.Contains(ValidEntitlementTypes, e.Type) {
			return fmt.Errorf("%s[%d]: unknown type %q", prefix, i, e.Type)
		}
		if err := validateCameraAllowlistEntries(e, prefix, i); err != nil {
			return err
		}
		if err := validateAllowlistEntries(e.Allowlist, prefix, i); err != nil {
			return err
		}

		switch e.Type {
		case EntitlementEpisodeWrite:
			if err := ValidateRecordingStreams(e.Streams); err != nil {
				return fmt.Errorf("%s[%d]: %w", prefix, i, err)
			}
		case EntitlementNetwork:
			if err := validateDiscoveryRules(e.ServiceDiscoveryPolicy); err != nil {
				return fmt.Errorf("%s[%d]: %w", prefix, i, err)
			}
			isPrivate := e.Mode == "virtual" || e.Mode == "mesh"
			if !isPrivate && (len(e.Publish) != 0 || len(e.Browse) != 0) {
				return fmt.Errorf("%s[%d]: discovery requires virtual networking", prefix, i)
			}
			if e.Mode != "virtual" && e.Mode != "" && e.Mode != "host" && e.Mode != "host-admin" && e.Mode != "none" && e.Mode != "mesh" && e.Mode != "bridge" {
				return fmt.Errorf("%s[%d]: network mode must be \"host\", \"host-admin\", \"none\", \"bridge\", \"mesh\", or \"virtual\", got %q", prefix, i, e.Mode)
			}
			if e.Mode == "mesh" || e.Mode == "virtual" {
				if e.Mode == "mesh" && e.ServiceCIDR == "" {
					return fmt.Errorf("%s[%d]: network mode \"mesh\" requires a serviceCIDR", prefix, i)
				}
				if _, _, err := net.ParseCIDR(e.ServiceCIDR); e.ServiceCIDR != "" && err != nil {
					return fmt.Errorf("%s[%d]: network serviceCIDR must be a valid CIDR, got %q", prefix, i, e.ServiceCIDR)
				}
			} else if e.ServiceCIDR != "" {
				return fmt.Errorf("%s[%d]: network serviceCIDR is only valid with mode \"mesh\" or \"virtual\", got mode %q", prefix, i, e.Mode)
			}
			for _, pm := range e.Ports {
				if err := validateExposure(pm.Expose, pm.BindAddress); err != nil {
					return fmt.Errorf("%s[%d]: %w", prefix, i, err)
				}
				if !isPrivate && (pm.Expose != nil || pm.BindAddress != "") {
					return fmt.Errorf("%s[%d]: port exposure requires virtual networking", prefix, i)
				}
				if pm.Host == 0 || pm.Container == 0 || (pm.Protocol != "" && pm.Protocol != "tcp" && pm.Protocol != "udp") {
					return fmt.Errorf("%s[%d]: invalid network port mapping", prefix, i)
				}
				if pm.Protocol == "udp" && e.Mode != "mesh" && e.Mode != "virtual" {
					return fmt.Errorf("%s[%d]: UDP port mappings require network mode \"mesh\" or \"virtual\"", prefix, i)
				}
			}
		case EntitlementPersist:
			if e.Name == "" {
				return fmt.Errorf("%s[%d]: persist entitlement requires a name", prefix, i)
			}
			if e.Path == "" {
				return fmt.Errorf("%s[%d]: persist entitlement requires a path", prefix, i)
			}
			// Persist paths are container destinations, so validate them as
			// POSIX paths regardless of the host OS running the CLI.
			if !path.IsAbs(e.Path) {
				return fmt.Errorf("%s[%d]: persist path must be absolute, got %q", prefix, i, e.Path)
			}
			if containsDotDot(e.Path) {
				return fmt.Errorf("%s[%d]: persist path must not contain '..' components", prefix, i)
			}
		case EntitlementI2C:
			if e.Device == "" {
				return fmt.Errorf("%s[%d]: i2c entitlement requires a device", prefix, i)
			}
			if !isValidI2CDevice(e.Device) {
				return fmt.Errorf("%s[%d]: i2c device must be in i2c-N format, got %q", prefix, i, e.Device)
			}
		case EntitlementSerial:
			if e.Device == "" {
				return fmt.Errorf("%s[%d]: serial entitlement requires a device", prefix, i)
			}
			if !isValidSerialDevice(e.Device) {
				return fmt.Errorf("%s[%d]: serial device must be a bare USB tty node name like ttyACM0 or ttyUSB0, got %q", prefix, i, e.Device)
			}
		case EntitlementDevice:
			if len(e.CDI) == 0 {
				return fmt.Errorf("%s[%d]: device entitlement requires a cdi list", prefix, i)
			}
			for _, name := range e.CDI {
				if _, _, err := ParseCDIName(name); err != nil {
					return fmt.Errorf("%s[%d]: %w", prefix, i, err)
				}
			}
		case EntitlementCamera, EntitlementVideo:
			if err := validateCameraNodeSettingValue(e, "format", e.Format, CameraFormats, prefix, i); err != nil {
				return err
			}
			if err := validateCameraNodeSettingValue(e, "stamp", e.Stamp, CameraStamps, prefix, i); err != nil {
				return err
			}
			if err := validateCameraNodeSettingValue(e, "preset", e.Preset, EncodePresets, prefix, i); err != nil {
				return err
			}
			if _, ok := ParseCameraSize(e.Size); e.Size != "" && !ok {
				return fmt.Errorf("%s[%d]: %s size must be WxH in pixels, for example \"1920x1080\"; got %q", prefix, i, e.Type, e.Size)
			}
			if e.Size != "" && !statedCameraSizePattern.MatchString(e.Size) {
				return fmt.Errorf("%s[%d]: %s size must have an even width and height of at least 16 pixels; got %q", prefix, i, e.Type, e.Size)
			}
		case EntitlementGPIO:
			// Pins are optional; omitting them grants access to all GPIO chips.
		case EntitlementArduinoBridge:
		case EntitlementMCP:
			if e.Port < 1 || e.Port > 65535 {
				return fmt.Errorf("%s[%d]: mcp port must be between 1 and 65535, got %d", prefix, i, e.Port)
			}
		case EntitlementHTTP:
			if e.Port < 1 || e.Port > 65535 {
				return fmt.Errorf("%s[%d]: http port must be between 1 and 65535, got %d", prefix, i, e.Port)
			}
		}
	}

	if err := validateCameraEntries(locateEntitlements(entitlements, prefix)); err != nil {
		return err
	}

	mcpCount := 0
	for _, e := range entitlements {
		if e.Type == EntitlementMCP {
			mcpCount++
		}
	}
	if mcpCount > 1 {
		return fmt.Errorf("at most one mcp entitlement is allowed in %s, found %d", prefix, mcpCount)
	}

	httpCount := 0
	for _, e := range entitlements {
		if e.Type == EntitlementHTTP {
			httpCount++
		}
	}
	if httpCount > 1 {
		return fmt.Errorf("at most one http entitlement is allowed in %s, found %d", prefix, httpCount)
	}

	displayCount := 0
	for _, e := range entitlements {
		if e.Type == EntitlementDisplay {
			displayCount++
		}
	}
	if displayCount > 1 {
		return fmt.Errorf("at most one display entitlement is allowed in %s, found %d", prefix, displayCount)
	}

	for _, single := range []string{EntitlementNotifications, EntitlementLTEModem} {
		count := 0
		for _, e := range entitlements {
			if e.Type == single {
				count++
			}
		}
		if count > 1 {
			return fmt.Errorf("at most one %s entitlement is allowed in %s, found %d", single, prefix, count)
		}
	}

	adminCount := 0
	sensorReadCount := 0
	for _, e := range entitlements {
		if e.Type == EntitlementSensorRead {
			sensorReadCount++
		}
		if e.Type == EntitlementAdmin {
			adminCount++
		}
	}
	if adminCount > 1 {
		return fmt.Errorf("at most one admin entitlement is allowed in %s, found %d", prefix, adminCount)
	}
	if sensorReadCount > 1 {
		return fmt.Errorf("at most one sensor-read entitlement is allowed in %s", prefix)
	}
	nanCount := 0
	for _, e := range entitlements {
		if e.Type == EntitlementNAN {
			nanCount++
		}
	}
	if nanCount > 1 {
		return fmt.Errorf("at most one nan entitlement is allowed in %s, found %d", prefix, nanCount)
	}

	return nil
}

// validateManifestEntitlements is validateEntitlements plus the storage limit,
// which applies to what a deploy will store, not to labels already stored.
func validateManifestEntitlements(entitlements []Entitlement, prefix string) error {
	if err := validateEntitlements(entitlements, prefix); err != nil {
		return err
	}
	for key, value := range BuildEntitlementAnnotations(entitlements) {
		if size := len(key) + len(value); size > MaxStoredEntitlementBytes {
			return fmt.Errorf("%s: %s is %d bytes when stored, at most %d; use fewer or shorter network rules",
				prefix, strings.TrimPrefix(key, EntitlementAnnotationKeyPrefix), size, MaxStoredEntitlementBytes)
		}
	}
	return nil
}

// ValidateAppID reports whether id is a well-formed appId. It is the appId
// portion of Validate, exported so the agent can reject unsafe ids on the RPC
// path before they are used to build container env vars (WENDY_APP_ID,
// OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES) and labels.
func ValidateAppID(id string) error {
	if id == "" {
		return fmt.Errorf("appId is required")
	}
	if !appIDPattern.MatchString(id) {
		return fmt.Errorf("appId %q is invalid: only letters, digits, '.', '_', and '-' are allowed (max 253 chars)", id)
	}
	// Reject appIDs whose every character is a dot (".", "..", "..." …).
	// Such names would traverse the filesystem when used as a directory component
	// (e.g. "/run/wendy/hosts/.."), which no legitimate Wendy app ID ever requires
	// (SOC2-CC6, ISO27001-A.8, NIST-SI-10).
	if strings.ReplaceAll(id, ".", "") == "" {
		return fmt.Errorf("appId %q is invalid: must contain at least one non-dot character", id)
	}
	return nil
}

// ValidateServiceName reports whether name is a well-formed serviceName.
// serviceName is used to build container IDs, snapshot keys, cgroup paths,
// container labels, and env vars (e.g. WENDY_HOSTNAME={serviceName}.local), so
// it must be a safe DNS label: lowercase letter, then lowercase letters/digits/hyphens,
// ending with a letter or digit.
func ValidateServiceName(name string) error {
	// Cheap length guard before the regex — makes the 57-char cap explicit and
	// avoids running the regex on pathologically long inputs.
	if len(name) > 57 {
		return fmt.Errorf("serviceName too long: %d chars (max 57)", len(name))
	}
	// Fast-fail on characters that break env var or container name invariants,
	// providing defence-in-depth against potential regex edge cases.
	if strings.ContainsAny(name, "\x00\n\r=\t") {
		return fmt.Errorf("serviceName contains invalid control character")
	}
	if !serviceNamePattern.MatchString(name) {
		return fmt.Errorf("serviceName %q is invalid: must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, end with a letter or digit, and be at most 57 chars (RFC 1123)", name)
	}
	return nil
}

// ValidateEnv checks that every key in an env map is a POSIX-portable
// environment variable name, so a malformed key is reported against the
// wendy.json that declares it rather than as a deploy-time RPC failure. prefix
// is used in error messages (e.g. "env" for top-level, or
// `services["foo"].env` for service-level). Values are not checked.
//
// Reserved prefixes and size limits are enforced by the agent at container
// creation and deliberately not mirrored here.
func ValidateEnv(prefix string, env map[string]string) error {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := ValidateEnvKey(prefix, k); err != nil {
			return err
		}
	}
	return nil
}

// ValidateEnvKey checks one environment variable name. See ValidateEnv.
func ValidateEnvKey(prefix, key string) error {
	if !envVarNamePattern.MatchString(key) {
		return fmt.Errorf("%s: %q is not a valid environment variable name (letters, digits and '_' only, not starting with a digit)", prefix, key)
	}
	return nil
}

// ValidateReadiness checks a readiness probe configuration: tcpSocket.port
// must be 1-65535 and timeoutSeconds must be non-negative. prefix is used in
// error messages (e.g. "readiness" for top-level, or
// `services["foo"].readiness` for service-level readiness). A nil r is valid.
func ValidateReadiness(prefix string, r *ReadinessConfig) error {
	if r == nil {
		return nil
	}
	if r.TCPSocket != nil {
		port := r.TCPSocket.Port
		if port < 1 || port > 65535 {
			return fmt.Errorf("%s.tcpSocket.port must be between 1 and 65535, got %d", prefix, port)
		}
	}
	if r.TimeoutSeconds < 0 {
		return fmt.Errorf("%s.timeoutSeconds must not be negative, got %d", prefix, r.TimeoutSeconds)
	}
	return nil
}

// Validate checks the AppConfig for required fields and valid entitlement types.
func (c *AppConfig) Validate() error {
	switch c.RestartPolicy {
	case "", "no", "on-failure", "unless-stopped":
	default:
		return fmt.Errorf("restartPolicy must be no, on-failure, or unless-stopped")
	}
	if c.Run != nil {
		if err := c.validateNativeRun(); err != nil {
			return err
		}
	}
	if err := ValidateAppID(c.AppID); err != nil {
		return err
	}

	if c.ServiceName != "" {
		if err := ValidateServiceName(c.ServiceName); err != nil {
			return err
		}
	}

	if err := validateManifestEntitlements(c.Entitlements, "entitlement"); err != nil {
		return err
	}

	if err := validateMCU(c.MCU); err != nil {
		return err
	}

	for i, f := range c.Files {
		if f.Path == "" {
			return fmt.Errorf("files[%d]: path is required", i)
		}
		if strings.HasPrefix(f.Path, "/") {
			return fmt.Errorf("files[%d]: path must not be absolute", i)
		}
		if containsDotDot(f.Path) {
			return fmt.Errorf("files[%d]: path must not contain '..' components", i)
		}
		if f.To != "" {
			if strings.HasPrefix(f.To, "/") {
				return fmt.Errorf("files[%d]: to must not be absolute", i)
			}
			if containsDotDot(f.To) {
				return fmt.Errorf("files[%d]: to must not contain '..' components", i)
			}
		}
	}

	if c.Brewfile != "" {
		if !IsSafeRelativeBrewfilePath(c.Brewfile) {
			return fmt.Errorf("brewfile path must be relative and must not contain '.', '..', or empty components")
		}
	}

	if err := ValidateReadiness("readiness", c.Readiness); err != nil {
		return err
	}

	if err := ValidateEnv("env", c.Env); err != nil {
		return err
	}
	if err := ValidateRequiredEnv(c.RequiredEnv, c.Env); err != nil {
		return err
	}

	if c.Frameworks != nil {
		if err := validateROS2Config("frameworks.ros2", c.Frameworks.ROS2, c.Entitlements); err != nil {
			return err
		}
	}

	if err := c.Resources.validate("resources"); err != nil {
		return err
	}

	for name, svc := range c.Services {
		if svc == nil {
			return fmt.Errorf("services[%q]: must not be null", name)
		}
		if svc.Context == "" {
			return fmt.Errorf("services[%q]: context is required", name)
		}
		if filepath.IsAbs(svc.Context) {
			return fmt.Errorf("services[%q]: context must be a relative path", name)
		}
		if cleaned := filepath.Clean(svc.Context); strings.HasPrefix(cleaned, "..") {
			return fmt.Errorf("services[%q]: context must not contain '..' components", name)
		}
		// IsAbs alone accepts drive-relative and root-relative Windows paths.
		if !filepath.IsLocal(svc.Context) {
			return fmt.Errorf("services[%q]: context must be a relative path within the project", name)
		}
		for _, dep := range svc.DependsOn {
			if _, ok := c.Services[dep]; !ok {
				return fmt.Errorf("services[%q]: dependsOn references unknown service %q", name, dep)
			}
		}
		if err := svc.Simulation.validate(fmt.Sprintf("services[%q].simulation", name)); err != nil {
			return err
		}
		if err := validateManifestEntitlements(svc.Entitlements, fmt.Sprintf("services[%q].entitlement", name)); err != nil {
			return err
		}
		if err := ValidateVirtualNetwork(c.ContainerEntitlements(svc)); err != nil {
			return fmt.Errorf("service %q: %w", name, err)
		}
		if IsSharedNamespaceIsolation(c.Isolation) && !CompatibleVirtualNetworks(c.Entitlements, c.ContainerEntitlements(svc)) {
			return fmt.Errorf("service %q shares its network namespace; declare the common virtual network entitlement at app level, or use isolated services for different policies", name)
		}
		if err := validateCameraEntries(c.containerEntitlements(name, svc)); err != nil {
			return err
		}
		if err := ValidateReadiness(fmt.Sprintf("services[%q].readiness", name), svc.Readiness); err != nil {
			return err
		}
		if err := ValidateEnv(fmt.Sprintf("services[%q].env", name), svc.Env); err != nil {
			return err
		}
		if err := c.validateServiceROS2(name, svc); err != nil {
			return err
		}
		if err := svc.Resources.validate(fmt.Sprintf("services[%q].resources", name)); err != nil {
			return err
		}
	}

	return nil
}

// FleetManifestFileName is the conventional filename for a fleet manifest — a
// placement/topology file kept separate from a project's single-app wendy.json.
const FleetManifestFileName = "wendy-fleet.json"

// FleetManifest is the parsed wendy-fleet.json: which components (apps) the
// fleet is made of and, for each, the device tags it deploys to. It is topology
// only — each component's build/runtime config lives in its app's own
// wendy.json — kept in a separate file from any single-app wendy.json.
type FleetManifest struct {
	// AppID is an optional fleet-level label; each app carries its own appId.
	AppID      string                      `json:"appId,omitempty"`
	Components map[string]*ComponentConfig `json:"components"`
}

// LoadFleetManifest reads and validates a wendy-fleet.json from disk.
func LoadFleetManifest(path string) (*FleetManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseFleetManifest(data)
}

// ParseFleetManifest parses and validates a fleet manifest from raw JSON.
func ParseFleetManifest(data []byte) (*FleetManifest, error) {
	var m FleetManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", FleetManifestFileName, err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks a fleet manifest: each component references an app directory,
// lists the device tags it deploys to, and any discovers wiring is resolvable.
// Per-app build/runtime config is validated separately when the app's own
// wendy.json is loaded.
func (m *FleetManifest) Validate() error {
	if len(m.Components) == 0 {
		return fmt.Errorf("a fleet manifest must declare at least one component")
	}

	for name, comp := range m.Components {
		if comp == nil {
			return fmt.Errorf("components[%q]: must not be null", name)
		}
		if comp.Path == "" {
			return fmt.Errorf("components[%q]: path is required (the app directory)", name)
		}
		if filepath.IsAbs(comp.Path) {
			return fmt.Errorf("components[%q]: path must be relative", name)
		}
		if cleaned := filepath.Clean(comp.Path); strings.HasPrefix(cleaned, "..") {
			return fmt.Errorf("components[%q]: path must not contain '..' components", name)
		}
		// IsAbs alone accepts drive-relative and root-relative Windows paths.
		if !filepath.IsLocal(comp.Path) {
			return fmt.Errorf("components[%q]: path must be a relative path within the project", name)
		}
		if len(comp.Tags) == 0 {
			return fmt.Errorf("components[%q]: at least one tag is required (the devices to deploy to)", name)
		}
		for i, tag := range comp.Tags {
			if strings.TrimSpace(tag) == "" {
				return fmt.Errorf("components[%q].tags[%d]: must not be empty", name, i)
			}
		}
		if err := validateComponentExpose(name, comp.Expose); err != nil {
			return err
		}
	}

	// discovers wiring is validated in a second pass so it can reference any
	// declared component regardless of map iteration order.
	for name, comp := range m.Components {
		for i, d := range comp.Discovers {
			if d.Component == "" {
				return fmt.Errorf("components[%q].discovers[%d]: component is required", name, i)
			}
			target, ok := m.Components[d.Component]
			if !ok {
				return fmt.Errorf("components[%q].discovers[%d]: references unknown component %q", name, i, d.Component)
			}
			if target.Expose == nil {
				return fmt.Errorf("components[%q].discovers[%d]: %q declares no \"expose\" endpoint to discover", name, i, d.Component)
			}
			if d.As == "" {
				return fmt.Errorf("components[%q].discovers[%d]: as (env var name) is required", name, i)
			}
			if d.As == DiscoveryURLEnvVar {
				return fmt.Errorf("components[%q].discovers[%d]: as must not be %q (reserved, auto-injected)", name, i, DiscoveryURLEnvVar)
			}
			if !envVarNamePattern.MatchString(d.As) {
				return fmt.Errorf("components[%q].discovers[%d]: as %q is not a valid environment variable name", name, i, d.As)
			}
		}
	}

	return nil
}

// validateComponentExpose checks an optional exposed endpoint declaration.
func validateComponentExpose(name string, e *ComponentExpose) error {
	if e == nil {
		return nil
	}
	if e.Port < 1 || e.Port > 65535 {
		return fmt.Errorf("components[%q].expose.port must be between 1 and 65535, got %d", name, e.Port)
	}
	if e.Name != "" {
		if err := ValidateServiceName(e.Name); err != nil {
			return fmt.Errorf("components[%q].expose.name: %w", name, err)
		}
	}
	if e.Path != "" && !strings.HasPrefix(e.Path, "/") {
		return fmt.Errorf("components[%q].expose.path must start with '/', got %q", name, e.Path)
	}
	return nil
}

// containsDotDot reports whether p has a path component equal to "..".
func containsDotDot(p string) bool {
	for _, component := range strings.Split(p, "/") {
		if component == ".." {
			return true
		}
	}
	return false
}

func IsSafeRelativeBrewfilePath(p string) bool {
	p = strings.TrimPrefix(p, "./")
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "%") || strings.Contains(p, "\x00") {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return false
		}
	}
	for _, component := range strings.Split(p, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

// LoadComposeCompanion looks for a wendy.json alongside a docker-compose file
// in dir. It returns (nil, nil, nil) when no wendy.json is present — not an
// error. When found, the file is parsed and validated for compose use:
// entitlements are checked, but service context and dependsOn fields are not
// required (they come from the compose file instead).
//
// The returned warnings come from ValidateJSON (unknown keys, deprecated types,
// etc). Service name mismatches against the compose file are the caller's
// responsibility.
func LoadComposeCompanion(dir string) (*AppConfig, []string, error) {
	companionPath := filepath.Join(dir, "wendy.json")
	data, err := os.ReadFile(companionPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading companion wendy.json: %w", err)
	}

	var cfg AppConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("parsing companion wendy.json: %w", err)
	}

	if err := cfg.ValidateComposeCompanion(); err != nil {
		return nil, nil, err
	}
	return &cfg, ValidateJSON(data), nil
}

// ValidateComposeCompanion validates a manifest accompanying a Compose file.
// Compose owns build contexts and dependencies, so those need not be repeated.
func (c *AppConfig) ValidateComposeCompanion() error {
	if err := ValidateAppID(c.AppID); err != nil {
		return err
	}

	if err := validateManifestEntitlements(c.Entitlements, "entitlement"); err != nil {
		return err
	}

	if err := ValidateReadiness("readiness", c.Readiness); err != nil {
		return err
	}

	if err := ValidateEnv("env", c.Env); err != nil {
		return err
	}

	for name, svc := range c.Services {
		if svc == nil {
			return fmt.Errorf("services[%q]: must not be null", name)
		}
		if err := svc.Simulation.validate(fmt.Sprintf("services[%q].simulation", name)); err != nil {
			return err
		}
		if err := validateManifestEntitlements(svc.Entitlements, fmt.Sprintf("services[%q].entitlement", name)); err != nil {
			return err
		}
		if err := ValidateVirtualNetwork(c.ContainerEntitlements(svc)); err != nil {
			return fmt.Errorf("service %q: %w", name, err)
		}
		if IsSharedNamespaceIsolation(c.Isolation) && !CompatibleVirtualNetworks(c.Entitlements, c.ContainerEntitlements(svc)) {
			return fmt.Errorf("service %q shares its network namespace; declare the common virtual network entitlement at app level, or use isolated services for different policies", name)
		}
		if err := validateCameraEntries(c.containerEntitlements(name, svc)); err != nil {
			return err
		}
		if err := ValidateReadiness(fmt.Sprintf("services[%q].readiness", name), svc.Readiness); err != nil {
			return err
		}
		if err := ValidateEnv(fmt.Sprintf("services[%q].env", name), svc.Env); err != nil {
			return err
		}
	}

	if c.Frameworks != nil {
		if err := validateROS2Config("frameworks.ros2", c.Frameworks.ROS2, c.Entitlements); err != nil {
			return err
		}
	}
	if err := c.Resources.validate("resources"); err != nil {
		return err
	}
	for name, svc := range c.Services {
		if err := c.validateServiceROS2(name, svc); err != nil {
			return err
		}
		if err := svc.Resources.validate(fmt.Sprintf("services[%q].resources", name)); err != nil {
			return err
		}
	}
	return nil
}

// validateServiceROS2 validates the ROS 2 config a service runs with: its own,
// or the app's when it has none.
func (c *AppConfig) validateServiceROS2(name string, svc *ServiceConfig) error {
	ros2 := c.GetROS2Config()
	if svc.Frameworks != nil && svc.Frameworks.ROS2 != nil {
		ros2 = svc.Frameworks.ROS2
	}
	if ros2 == nil {
		return nil
	}
	// Multi-service containers receive both app-level and service-level
	// entitlements, so validate the effective network mode rather than the
	// service slice alone. This also catches a service that isolates an
	// inherited device/peripherals scope from the host network.
	return validateROS2Config(fmt.Sprintf("services[%q].frameworks.ros2", name), ros2, c.ContainerEntitlements(svc))
}

// isValidI2CDevice reports whether device is a safe I2C device name (i2c-N).
func isValidI2CDevice(device string) bool {
	if !strings.HasPrefix(device, "i2c-") {
		return false
	}
	suffix := device[len("i2c-"):]
	if suffix == "" {
		return false
	}
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// SerialDevicePrefixes is the set of accepted serial tty node-name prefixes for
// the serial entitlement. Each must be followed by one or more digits (the unit
// number). The entitlement is deliberately USB-only: USB CDC-ACM (ttyACM*) and
// USB-serial bridges like FTDI/CH340/CP210x (ttyUSB*). On-board UARTs (ttyAMA*,
// ttyS*) are excluded — ttyS shares its major with a board's system-console
// UART, so allowing it adds attack surface for no peripheral benefit. The
// matching kernel device majors live in the oci package, which builds the cgroup
// allow rule.
var SerialDevicePrefixes = []string{"ttyACM", "ttyUSB"}

// isValidSerialDevice reports whether device is a safe serial tty node name: one
// of SerialDevicePrefixes followed by one or more digits (e.g. "ttyACM0"). The
// value is a bare node name, not a path — applySerial prepends "/dev/". This
// rejects anything with slashes or "..", so it cannot escape /dev.
func isValidSerialDevice(device string) bool {
	for _, prefix := range SerialDevicePrefixes {
		if !strings.HasPrefix(device, prefix) {
			continue
		}
		suffix := device[len(prefix):]
		if suffix == "" {
			return false
		}
		for _, c := range suffix {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// ValidateJSON checks raw JSON data for non-fatal issues that should surface
// as user-visible warnings (unknown entitlement keys, deprecated entitlement
// types, non-portable hook commands) and returns them. Call this after
// decoding to detect potential typos or platform-specific configuration.
func ValidateJSON(data []byte) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}

	var warnings []string
	// A fleet manifest is a different document with its own keys, and
	// ParseFleetManifest validates it; skip the app-config key check there.
	if _, isFleetManifest := raw["components"]; !isFleetManifest {
		warnings = append(warnings, unknownKeyWarnings(raw, "wendy.json", jsonFieldNames(reflect.TypeOf(AppConfig{})))...)
	}
	warnings = append(warnings, validateEntitlementsJSON(raw["entitlements"], "entitlement")...)
	warnings = append(warnings, validateHooksJSON(raw["hooks"], "hooks")...)
	warnings = append(warnings, validateReadinessJSON(raw["readiness"], "readiness")...)
	warnings = append(warnings, validateFrameworksJSON(raw["frameworks"], "frameworks")...)
	var mcuRaw map[string]json.RawMessage
	if json.Unmarshal(raw["mcu"], &mcuRaw) == nil {
		warnings = append(warnings, unknownKeyWarnings(mcuRaw, "mcu", jsonFieldNames(reflect.TypeOf(MCUConfig{})))...)
	}

	// Validate service-level entitlements, frameworks, and hooks when a
	// services map is present. Unmarshal into map[string]json.RawMessage first
	// so a null/invalid entry for one service doesn't silently drop warnings
	// for all other services.
	if servicesRaw, ok := raw["services"]; ok && len(servicesRaw) > 0 {
		var serviceEntries map[string]json.RawMessage
		if err := json.Unmarshal(servicesRaw, &serviceEntries); err == nil {
			serviceKeys := jsonFieldNames(reflect.TypeOf(ServiceConfig{}))
			for name, svcRaw := range serviceEntries {
				var svc map[string]json.RawMessage
				if err := json.Unmarshal(svcRaw, &svc); err != nil {
					continue
				}
				warnings = append(warnings, unknownKeyWarnings(svc, fmt.Sprintf("services[%q]", name), serviceKeys)...)
				prefix := fmt.Sprintf("services[%q].entitlement", name)
				warnings = append(warnings, validateEntitlementsJSON(svc["entitlements"], prefix)...)
				warnings = append(warnings, validateFrameworksJSON(svc["frameworks"], fmt.Sprintf("services[%q].frameworks", name))...)
				warnings = append(warnings, validateHooksJSON(svc["hooks"], fmt.Sprintf("services[%q].hooks", name))...)
				warnings = append(warnings, validateReadinessJSON(svc["readiness"], fmt.Sprintf("services[%q].readiness", name))...)
			}

			// A top-level hooks.postStart.agent has no app-level container to
			// run in once the app is split into services — only the
			// .agent variant is impossible app-level; readiness and the rest
			// of hooks remain legal as an app-level fallback (later stage).
			if len(serviceEntries) > 0 && hooksPostStartAgentSet(raw["hooks"]) {
				warnings = append(warnings, "top-level hooks.postStart.agent is ignored for multi-service apps (there is no app-level container to run it in); declare it under services.<name>.hooks")
			}
		}
	}

	// Validate component-level entitlements and frameworks for fleet manifests.
	if componentsRaw, ok := raw["components"]; ok && len(componentsRaw) > 0 {
		var componentEntries map[string]json.RawMessage
		if err := json.Unmarshal(componentsRaw, &componentEntries); err == nil {
			for name, compRaw := range componentEntries {
				var comp map[string]json.RawMessage
				if err := json.Unmarshal(compRaw, &comp); err != nil {
					continue
				}
				prefix := fmt.Sprintf("components[%q].entitlement", name)
				warnings = append(warnings, validateEntitlementsJSON(comp["entitlements"], prefix)...)
				warnings = append(warnings, validateFrameworksJSON(comp["frameworks"], fmt.Sprintf("components[%q].frameworks", name))...)
			}
		}
	}

	return warnings
}

// jsonFieldNames returns the set of JSON keys a struct decodes, read from its
// field tags, so unknownKeyWarnings cannot drift from the struct.
func jsonFieldNames(t reflect.Type) map[string]bool {
	names := make(map[string]bool, t.NumField())
	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			names[name] = true
		}
	}
	return names
}

// unknownKeyWarnings reports keys in raw that the struct does not decode.
// encoding/json discards them without complaint, so a typo would otherwise be
// indistinguishable from a key that took effect. "$schema" is accepted: it is
// an editor pointer, not configuration.
func unknownKeyWarnings(raw map[string]json.RawMessage, where string, known map[string]bool) []string {
	var unknown []string
	for k := range raw {
		if k == "$schema" || known[k] {
			continue
		}
		unknown = append(unknown, k)
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)

	allowed := make([]string, 0, len(known))
	for k := range known {
		allowed = append(allowed, k)
	}
	sort.Strings(allowed)

	return []string{fmt.Sprintf(
		"Unknown key(s) in %s, ignored: %s. Allowed keys are: %s",
		where, strings.Join(unknown, ", "), strings.Join(allowed, ", "),
	)}
}

// validateFrameworksJSON warns on an unrecognized top-level key under
// "frameworks" (e.g. a typo'd "ros3", or a framework wendy.json doesn't
// support) and on unknown keys under frameworks.ros2, so a typo like
// "domian_id" surfaces instead of being silently ignored (WDY-1706 M5).
//
// Unlike validateEntitlementsJSON's unknown-type case, this is a warning, not
// a hard Validate() error: entitlements are a list of required declarations,
// but frameworks is optional nested config, and encoding/json already drops
// the unrecognized key silently — a warning is the minimum needed to make
// that visible without changing the error/warning split used elsewhere in
// this file for top-level unknown keys (see unknownKeyWarnings).
func validateFrameworksJSON(frameworksRaw json.RawMessage, prefix string) []string {
	if len(frameworksRaw) == 0 {
		return nil
	}
	var fw map[string]json.RawMessage
	if err := json.Unmarshal(frameworksRaw, &fw); err != nil {
		return nil
	}

	var warnings []string
	var unknownFrameworks []string
	for k := range fw {
		if !slices.Contains(ValidFrameworkTypes, k) {
			unknownFrameworks = append(unknownFrameworks, k)
		}
	}
	if len(unknownFrameworks) > 0 {
		sort.Strings(unknownFrameworks)
		warnings = append(warnings, fmt.Sprintf(
			"Unknown key(s) in %s: %s, ignored. Valid frameworks are: %s",
			prefix, strings.Join(unknownFrameworks, ", "), strings.Join(ValidFrameworkTypes, ", "),
		))
	}

	ros2Raw, ok := fw[FrameworkROS2]
	if !ok || len(ros2Raw) == 0 {
		return warnings
	}
	var ros2 map[string]json.RawMessage
	if err := json.Unmarshal(ros2Raw, &ros2); err != nil {
		return warnings
	}
	if _, ok := ros2["discoveryScope"]; ok {
		var scope string
		_ = json.Unmarshal(ros2["discoveryScope"], &scope)
		if _, both := ros2["scope"]; both {
			warnings = append(warnings, fmt.Sprintf("%s.%s.discoveryScope is deprecated and ignored by agents that support \"scope\", which takes precedence; it is only read by older agents", prefix, FrameworkROS2))
		} else if replacement := ros2DiscoveryScopeReplacement(scope); replacement != "" {
			warnings = append(warnings, fmt.Sprintf("%s.%s.discoveryScope is deprecated; use \"scope\": %q, which behaves the same", prefix, FrameworkROS2, replacement))
		} else {
			warnings = append(warnings, fmt.Sprintf("%s.%s.discoveryScope is deprecated; use \"scope\"", prefix, FrameworkROS2))
		}
	}
	allowed := map[string]bool{"domainId": true, "rmw": true, "distro": true, "scope": true, "discoveryScope": true}
	var unknown []string
	for k := range ros2 {
		if !allowed[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return warnings
	}
	sort.Strings(unknown)
	warnings = append(warnings, fmt.Sprintf("Unknown key(s) in %s.%s: %s. Allowed keys are: distro, domainId, rmw, scope", prefix, FrameworkROS2, strings.Join(unknown, ", ")))
	return warnings
}

// validateEntitlementsJSON checks raw JSON entitlements for deprecated types
// and unknown keys. prefix is used in warning messages (e.g. "entitlement" for
// top-level, or "services[\"foo\"].entitlement" for service-level).
func validateEntitlementsJSON(entRaw json.RawMessage, prefix string) []string {
	if len(entRaw) == 0 {
		return nil
	}

	var entitlements []map[string]json.RawMessage
	if err := json.Unmarshal(entRaw, &entitlements); err != nil {
		return nil
	}

	var warnings []string
	for i, ent := range entitlements {
		typeRaw, ok := ent["type"]
		if !ok {
			continue
		}
		var entType string
		if err := json.Unmarshal(typeRaw, &entType); err != nil {
			continue
		}

		if replacement, ok := DeprecatedEntitlementReplacement(entType); ok {
			warnings = append(warnings, fmt.Sprintf(
				"%s[%d]: %q is deprecated; use %q instead",
				prefix, i, entType, replacement,
			))
		}

		if entType == EntitlementCamera || entType == EntitlementVideo {
			var mode string
			if raw, ok := ent["mode"]; ok && json.Unmarshal(raw, &mode) == nil &&
				strings.EqualFold(strings.TrimSpace(mode), CameraModeDirect) && mode != CameraModeDirect {
				warnings = append(warnings, fmt.Sprintf(
					"%s[%d]: camera mode %q is not \"direct\", so this app shares the camera; write \"direct\" exactly for the real device",
					prefix, i, mode,
				))
			}
		}

		allowed, ok := allowedKeys[entType]
		if !ok {
			continue
		}

		allowedSet := make(map[string]bool, len(allowed))
		for _, k := range allowed {
			allowedSet[k] = true
		}

		var unknown []string
		for k := range ent {
			if !allowedSet[k] {
				unknown = append(unknown, k)
			}
		}

		if len(unknown) > 0 {
			sort.Strings(unknown)
			sortedAllowed := make([]string, len(allowed))
			copy(sortedAllowed, allowed)
			sort.Strings(sortedAllowed)
			warnings = append(warnings, fmt.Sprintf(
				"Unknown key(s) in %s[%d] (%s): %s. Allowed keys are: %s",
				prefix, i, entType,
				strings.Join(unknown, ", "),
				strings.Join(sortedAllowed, ", "),
			))
		}
	}

	return warnings
}

// nonPortableOpenerCommands maps the bare-binary prefix of a non-portable
// URL-opening shell command to the platform on which it works. Detected at
// the start of hooks.postStart.cli to suggest the portable openURL field.
var nonPortableOpenerCommands = map[string]string{
	"open":     "macOS",
	"xdg-open": "Linux",
	"start":    "Windows",
}

// LintHooks returns portability warnings for h (currently: postStart.cli
// commands that shell out to platform-specific URL openers). prefix is used
// in the warning message (e.g. "hooks" for top-level, or
// `services["foo"].hooks` for service-level hooks). A nil h returns nil.
func LintHooks(h *HooksConfig, prefix string) []string {
	if h == nil || h.PostStart == nil || h.PostStart.CLI == "" {
		return nil
	}

	cli := strings.TrimLeft(h.PostStart.CLI, " \t")
	for opener, platform := range nonPortableOpenerCommands {
		if cli == opener || strings.HasPrefix(cli, opener+" ") || strings.HasPrefix(cli, opener+"\t") {
			return []string{fmt.Sprintf(
				"%s.postStart.cli starts with %q, which only works on %s; use \"openURL\" to open a URL portably across macOS, Linux, and Windows",
				prefix, opener, platform,
			)}
		}
	}
	return nil
}

// validateHooksJSON decodes raw hooks JSON and lints it via LintHooks. prefix
// is used in the warning message (see LintHooks).
func validateHooksJSON(hooksRaw json.RawMessage, prefix string) []string {
	if len(hooksRaw) == 0 {
		return nil
	}

	var hooks HooksConfig
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil {
		return nil
	}
	return LintHooks(&hooks, prefix)
}

// hooksPostStartAgentSet reports whether hooksRaw decodes to a non-empty
// hooks.postStart.agent field.
func hooksPostStartAgentSet(hooksRaw json.RawMessage) bool {
	if len(hooksRaw) == 0 {
		return false
	}
	var hooks HooksConfig
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil {
		return false
	}
	return hooks.PostStart != nil && hooks.PostStart.Agent != ""
}

// IsSharedNamespaceIsolation reports whether isolation is a mode that shares
// Linux namespaces across containers in an app group.
func IsSharedNamespaceIsolation(isolation string) bool {
	return isolation == "shared-ipc" || isolation == "shared-network"
}

// GetROS2Config returns the ROS2 framework config if set, nil otherwise.
func (a *AppConfig) GetROS2Config() *ROS2Config {
	if a.Frameworks == nil {
		return nil
	}
	return a.Frameworks.ROS2
}

func validateReadinessJSON(data json.RawMessage, prefix string) []string {
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	warnings := unknownKeyWarnings(raw, prefix, jsonFieldNames(reflect.TypeOf(ReadinessConfig{})))
	var tcp map[string]json.RawMessage
	if json.Unmarshal(raw["tcpSocket"], &tcp) == nil {
		warnings = append(warnings, unknownKeyWarnings(tcp, prefix+".tcpSocket", jsonFieldNames(reflect.TypeOf(TCPSocketProbe{})))...)
	}
	return warnings
}
