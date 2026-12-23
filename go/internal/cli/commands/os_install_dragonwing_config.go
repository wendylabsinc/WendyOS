package commands

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/edlflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
	"github.com/wendylabsinc/wendy/go/internal/shared/wendyconf"
	"github.com/wendylabsinc/wendy/go/provision"
)

const (
	dragonwingConfigLabel     = edlflash.ConfigLabel
	dragonwingDataLabel       = edlflash.DataLabel
	dragonwingConfigImageName = edlflash.ConfigImageName
)

func writeDragonwingZeros(dir string) (string, error) { return edlflash.WriteZeros(dir) }

// resolveSeedAgent uses the validated local binary when provided. Otherwise it
// downloads the latest agent for the image's channel, allowing an offline flash
// to fall back to the image's bundled agent. The returned warning lets callers
// surface download failures after the flash UI finishes.
func resolveSeedAgent(out io.Writer, detail func(string), seed agentSeed) (configAgent, string) {
	if local := seed.local; local != nil {
		detail("local agent " + local.path)
		fmt.Fprintf(out, "Using local wendy-agent %s (%s)\n", local.path, local.arch)
		return configAgent{data: local.data, local: true, ownerKeys: seed.ownerKeys}, ""
	}
	detail("downloading agent")
	agent, version, err := seedAgent(seed)
	if err != nil {
		// Written to out as well, so the flash log keeps it for a post-mortem.
		fmt.Fprintf(out, "warning: could not download wendy-agent (%v)\n", err)
		return configAgent{ownerKeys: seed.ownerKeys}, fmt.Sprintf("could not download wendy-agent (%v); the board keeps the agent baked into its image", err)
	}
	detail("agent " + version)
	return configAgent{data: agent, ownerKeys: seed.ownerKeys}, ""
}

func seedDragonwingConfig(dir string, plan *qdl.FlashPlan, agent configAgent, creds []wendyconf.WifiCredential, deviceName string, provJSON []byte) error {
	return edlflash.Seed(context.Background(), dir, plan, provision.Config{
		Agent: agent.data, Local: agent.local, OwnerKeys: agent.ownerKeys,
		WiFi: creds, Name: deviceName, Enrollment: provJSON,
	})
}
