package commands

import (
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"

	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func checkAgentEntitlements(resp *agentpb.GetAgentVersionResponse, cfgs ...*appconfig.AppConfig) error {
	return projectCheckError(projectcheck.Entitlements(resp, cfgs...))
}

// projectCheckError adds actionable terminal commands to a validation failure.
func projectCheckError(err error) error {
	var mismatch *projectcheck.Mismatch
	if !errors.As(err, &mismatch) {
		return err
	}
	err = classifyCommandError(errProjectTargetMismatch, err)
	fix := "Update the device: wendy device update"
	switch mismatch.Kind {
	case projectcheck.RequiresUnoQ:
		fix = "Run it on an Arduino UNO Q"
	case projectcheck.RequiresArduinoRouter:
		fix = "Update WendyOS: wendy os update"
	case projectcheck.RequiresWendyOS:
		return err
	case projectcheck.RequiresVirtualNetworking, projectcheck.RequiresDiscoveryRules:
		fix = "Update the agent on that device with `wendy device update`, then retry `wendy run`."
		if mismatch.Target != "" {
			fix = fmt.Sprintf("Update the agent on that device with `wendy --device %s device update`, then retry `wendy run`.", agentdial.ShellQuoteArg(mismatch.Target))
		}
		return withNextSteps(err, fix)
	}
	return withNextSteps(err, fix, "Or remove the entitlement from wendy.json if the app does not need it.")
}

// Check the target's networking feature independently of entitlement types:
// agents have understood the network type since before virtual was introduced.
func checkRunNetworkModes(resp *agentpb.GetAgentVersionResponse, target string, cfgs ...*appconfig.AppConfig) error {
	return checkNetworkModes(resp, target, true, cfgs...)
}

// checkNetworkModes is checkRunNetworkModes with its deprecation warnings
// optional, for a check that the run repeats later.
func checkNetworkModes(resp *agentpb.GetAgentVersionResponse, target string, warn bool, cfgs ...*appconfig.AppConfig) error {
	warnings, err := projectcheck.NetworkModes(resp, target, cfgs...)
	if err != nil {
		return projectCheckError(err)
	}
	if !warn {
		return nil
	}
	for _, mode := range []string{"bridge", "mesh"} {
		if names := warnings.Legacy[mode]; len(names) > 0 {
			cliLogln("Warning: deprecated network mode %q in %s. In wendy.json, set the network entitlement to \"mode\": \"virtual\" and \"internet\": %t.", mode, strings.Join(names, ", "), mode == "bridge")
		}
	}
	if warnings.BridgePorts {
		cliLogln("Warning: switching to virtual publishes the ports declared in this network entitlement to Wendy peers. Remove any ports you intend to keep private.")
	}
	return nil
}
