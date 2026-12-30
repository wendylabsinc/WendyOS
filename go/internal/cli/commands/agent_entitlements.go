package commands

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// checkAgentEntitlements refuses a project whose wendy.json uses an
// entitlement type the device's agent does not list. An agent ignores a type
// it does not know and starts the app without that access, so the app would
// fail later in its own way (WDY-4049). cfgs are the app's configs: one, or
// one per service. Agents that predate the list report none and are not
// checked.
func checkAgentEntitlements(resp *agentpb.GetAgentVersionResponse, cfgs ...*appconfig.AppConfig) error {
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
	reason, fix := "it would start the app without that access", "Update the device: wendy device update"
	// A newer agent alone does not add arduino-bridge; the UNO Q image must run Arduino's router.
	if len(unknown) == 1 && unknown[0] == appconfig.EntitlementArduinoBridge {
		reason, fix = `"arduino-bridge" needs an Arduino UNO Q`, "Run it on an Arduino UNO Q"
		if resp.GetDeviceType() == arduinoUnoQDeviceType {
			reason, fix = `"arduino-bridge" needs a WendyOS with Arduino's router`, "Update WendyOS: wendy os update"
		}
	}
	// Only a newer OS image can expose driver devices; an agent update is not enough.
	if len(unknown) == 1 && unknown[0] == appconfig.EntitlementDevice {
		reason, fix = `"device" needs a WendyOS image with driver device support`, "Update WendyOS: wendy os update"
	}
	return withNextSteps(commandErrorf(errProjectTargetMismatch,
		"the device's agent does not support the %s %s in wendy.json (agent version %s); %s",
		strings.Join(quoted, ", "), noun, resp.GetVersion(), reason),
		fix,
		"Or remove the entitlement from wendy.json if the app does not need it.")
}

// Check the target's networking feature independently of entitlement types:
// agents have understood the network type since before virtual was introduced.
func checkRunNetworkModes(resp *agentpb.GetAgentVersionResponse, target string, cfgs ...*appconfig.AppConfig) error {
	return checkNetworkModes(resp, target, true, cfgs...)
}

// checkNetworkModes is checkRunNetworkModes with its deprecation warnings
// optional, for a check that the run repeats later.
func checkNetworkModes(resp *agentpb.GetAgentVersionResponse, target string, warn bool, cfgs ...*appconfig.AppConfig) error {
	capable := slices.Contains(resp.GetFeatureset(), appconfig.VirtualNetworkFeature)
	discovery := slices.Contains(resp.GetFeatureset(), appconfig.ServiceDiscoveryFeature)
	if target == "" {
		target = resp.GetHostname()
	}
	display := target
	if display == "" {
		display = "the selected device"
	}
	fix := "Update the agent on that device with `wendy device update`, then retry `wendy run`."
	if target != "" {
		fix = fmt.Sprintf("Update the agent on that device with `wendy --device %s device update`, then retry `wendy run`.", shellQuoteArg(target))
	}
	legacy := make(map[string][]string)
	var bridgePorts bool
	for _, cfg := range cfgs {
		for _, ent := range cfg.Entitlements {
			if ent.Type != appconfig.EntitlementNetwork {
				continue
			}
			// The agent would ignore the rules and run the app without them.
			if ent.UsesDiscoveryRules() && !discovery && (capable || ent.Mode != "virtual") {
				return withNextSteps(commandErrorf(errProjectTargetMismatch, "the device's agent does not support the network publish, browse or host exposure rules requested by %s (device %s, agent version %s). Update the agent on that device before retrying.", cfg.ContainerName(), display, resp.GetVersion()), fix)
			}
			switch ent.Mode {
			case "virtual":
				if capable {
					continue
				}
				if strings.EqualFold(resp.GetOs(), appconfig.PlatformDarwin) {
					return commandErrorf(errProjectTargetMismatch, "%s requests virtual container networking. Select a WendyOS device for this app (target %s runs macOS).", cfg.ContainerName(), display)
				}
				return withNextSteps(commandErrorf(errProjectTargetMismatch, "the device's agent does not support network mode %q requested by %s (device %s, agent version %s). Update the agent on that device before retrying.", ent.Mode, cfg.ContainerName(), display, resp.GetVersion()), fix)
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
	if !warn {
		return nil
	}
	for _, mode := range []string{"bridge", "mesh"} {
		if names := legacy[mode]; len(names) > 0 {
			slices.Sort(names)
			cliLogln("Warning: deprecated network mode %q in %s. In wendy.json, set the network entitlement to \"mode\": \"virtual\" and \"internet\": %t.", mode, strings.Join(names, ", "), mode == "bridge")
		}
	}
	if bridgePorts {
		cliLogln("Warning: switching to virtual publishes the ports declared in this network entitlement to Wendy peers. Remove any ports you intend to keep private.")
	}
	return nil
}
