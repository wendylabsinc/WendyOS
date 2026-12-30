package projectcheck

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// ArduinoUnoQDeviceType is the agent's device identifier for Arduino UNO Q.
const ArduinoUnoQDeviceType = "arduino-uno-q"

// MismatchKind identifies the capability a selected device lacks.
type MismatchKind int

const (
	UnsupportedEntitlement MismatchKind = iota
	RequiresUnoQ
	RequiresArduinoRouter
	RequiresWendyOS
	RequiresVirtualNetworking
	RequiresDiscoveryRules
)

// Mismatch reports a project requirement that prevents deployment.
// Target identifies the device for a network mode diagnostic.
type Mismatch struct {
	Kind    MismatchKind
	Target  string
	Message string
}

func (e *Mismatch) Error() string { return e.Message }

// Entitlements refuses a project whose wendy.json uses an
// entitlement type the device's agent does not list. An agent ignores a type
// it does not know and starts the app without that access, so the app would
// fail later in its own way (WDY-4049). cfgs are the app's configs: one, or
// one per service. Agents that predate the list report none and are not
// checked.
func Entitlements(resp *agentpb.GetAgentVersionResponse, cfgs ...*appconfig.AppConfig) error {
	known := resp.GetEntitlementTypes()
	if len(known) == 0 {
		return nil
	}
	var unknown []string
	for _, cfg := range cfgs {
		for _, e := range cfg.Entitlements {
			if !slices.Contains(known, e.Type) && !slices.Contains(unknown, e.Type) {
				unknown = append(unknown, e.Type)
			}
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	quoted := make([]string, len(unknown))
	for i, t := range unknown {
		quoted[i] = strconv.Quote(t)
	}
	noun := "entitlement"
	if len(unknown) > 1 {
		noun = "entitlements"
	}

	reason, kind := "it would start the app without that access", UnsupportedEntitlement
	// The bridge requires both UNO Q hardware and an image with the Arduino router.
	if len(unknown) == 1 && unknown[0] == appconfig.EntitlementArduinoBridge {
		reason, kind = `"arduino-bridge" needs an Arduino UNO Q`, RequiresUnoQ
		if resp.GetDeviceType() == ArduinoUnoQDeviceType {
			reason, kind = `"arduino-bridge" needs a WendyOS with Arduino's router`, RequiresArduinoRouter
		}
	}
	return &Mismatch{Kind: kind, Message: fmt.Sprintf("the device's agent does not support the %s %s in wendy.json (agent version %s); %s",
		strings.Join(quoted, ", "), noun, resp.GetVersion(), reason)}
}

// NetworkWarnings names containers still using legacy network modes on a
// virtual-capable agent. BridgePorts indicates a migration could expose ports.
type NetworkWarnings struct {
	Legacy      map[string][]string
	BridgePorts bool
}

// NetworkModes checks virtual networking independently of entitlement types.
// Agents supported network entitlements before the virtual mode existed.
func NetworkModes(resp *agentpb.GetAgentVersionResponse, target string, cfgs ...*appconfig.AppConfig) (NetworkWarnings, error) {
	discovery := slices.Contains(resp.GetFeatureset(), appconfig.ServiceDiscoveryFeature)
	capable := slices.Contains(resp.GetFeatureset(), appconfig.VirtualNetworkFeature)
	if target == "" {
		target = resp.GetHostname()
	}
	display := target
	if display == "" {
		display = "the selected device"
	}
	legacy := make(map[string][]string)
	var bridgePorts bool
	for _, cfg := range cfgs {
		for _, ent := range cfg.Entitlements {
			if ent.Type != appconfig.EntitlementNetwork {
				continue
			}
			// An older agent would silently ignore these rules.
			if ent.UsesDiscoveryRules() && !discovery && (capable || ent.Mode != "virtual") {
				return NetworkWarnings{}, &Mismatch{Kind: RequiresDiscoveryRules, Target: target,
					Message: fmt.Sprintf("the device's agent does not support the network publish, browse or host exposure rules requested by %s (device %s, agent version %s). Update the agent on that device before retrying.", cfg.ContainerName(), display, resp.GetVersion())}
			}
			switch ent.Mode {
			case "virtual":
				if capable {
					continue
				}
				if strings.EqualFold(resp.GetOs(), appconfig.PlatformDarwin) {
					return NetworkWarnings{}, &Mismatch{
						Kind: RequiresWendyOS, Target: target,
						Message: fmt.Sprintf("%s requests virtual container networking. Select a WendyOS device for this app (target %s runs macOS).", cfg.ContainerName(), display),
					}
				}
				return NetworkWarnings{}, &Mismatch{
					Kind: RequiresVirtualNetworking, Target: target,
					Message: fmt.Sprintf("the device's agent does not support network mode %q requested by %s (device %s, agent version %s). Update the agent on that device before retrying.", ent.Mode, cfg.ContainerName(), display, resp.GetVersion()),
				}
			case "bridge", "mesh":
				if capable {
					name := cfg.ContainerName()
					if !slices.Contains(legacy[ent.Mode], name) {
						legacy[ent.Mode] = append(legacy[ent.Mode], name)
					}
					bridgePorts = bridgePorts || ent.Mode == "bridge" && len(ent.Ports) > 0
				}
			}
		}
	}

	for _, names := range legacy {
		slices.Sort(names)
	}
	return NetworkWarnings{Legacy: legacy, BridgePorts: bridgePorts}, nil
}
