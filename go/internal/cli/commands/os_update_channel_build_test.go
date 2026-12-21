package commands

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	channelRelease = "0.23.0"
	channelNightly = "nightly-20261218T081500"
)

// serveChannelManifest publishes the latest release and the latest nightly of
// a Raspberry Pi 5 for the test.
func serveChannelManifest(t *testing.T) {
	t.Helper()
	serveCountedManifests(t, map[string]string{
		"manifests/master.json": fmt.Sprintf(
			`{"devices":{"raspberry-pi-5":{"latest":%q,"latest_nightly":%q,"manifest_path":"manifests/raspberry-pi-5.json"}}}`,
			channelRelease, channelNightly),
		"manifests/raspberry-pi-5.json": fmt.Sprintf(
			`{"versions":{%q:{"ota_update_path":"release/update.wendy"},%q:{"ota_update_path":"nightly/update.wendy"}}}`,
			channelRelease, channelNightly),
	})
}

// A nightly or release image is stamped with its manifest key; after the update
// the device must report it, as its OS version alone proves nothing.
func TestChannelUpdateExpectsTheBuildOfItsManifestKey(t *testing.T) {
	for _, cmd := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, nil},
		{"device update", newDeviceUpdateCmd, []string{"--yes"}},
	} {
		for _, ch := range []struct {
			name string
			args []string
			want string
		}{
			{"release", nil, channelRelease},
			{"nightly", []string{"--nightly"}, channelNightly},
		} {
			args := slices.Concat(cmd.args, ch.args)
			t.Run(cmd.name+"/"+ch.name+"/installed build is running", func(t *testing.T) {
				serveChannelManifest(t)
				device := &prImageDevice{image: ch.want}
				out, err := runPRUpdate(t, device, cmd.newCmd, args...)
				if err != nil || !device.updated || strings.Contains(out, "is not running build") {
					t.Fatalf("error = %v, updated = %v, want build %s accepted\n%s", err, device.updated, ch.want, out)
				}
			})
			t.Run(cmd.name+"/"+ch.name+"/another build is running", func(t *testing.T) {
				serveChannelManifest(t)
				device := &prImageDevice{image: "pr-411"}
				out, err := runPRUpdate(t, device, cmd.newCmd, args...)
				mismatch := "The device is not running build " + ch.want + ": it reports build pr-411."
				if err == nil || !strings.Contains(err.Error(), "not running the requested OS build") || !strings.Contains(out, mismatch) {
					t.Fatalf("error = %v, want %q and the update failed\n%s", err, mismatch, out)
				}
			})
		}
	}
}

// Without --binary, device update checks the build in its own OS step.
func TestDeviceUpdateChecksTheBuildWithTheOutcome(t *testing.T) {
	serveChannelManifest(t)
	osStep := maybeCheckOSUpdateFn
	t.Cleanup(func() { maybeCheckOSUpdateFn = osStep })
	var stepErr error
	maybeCheckOSUpdateFn = func(ctx context.Context, v *agentpb.GetAgentVersionResponse, c *grpcclient.AgentConnection,
		nightly, yes bool, url string, pr int, reapplyBinary bool) (osUpdateOutcome, error) {
		outcome, err := osStep(ctx, v, c, nightly, yes, url, pr, reapplyBinary)
		stepErr = err
		return outcome, err
	}
	out, _ := runPRUpdate(t, &prImageDevice{image: "pr-411"}, newDeviceUpdateCmd, "--yes")
	if stepErr == nil || !strings.Contains(stepErr.Error(), "not running the requested OS build") {
		t.Fatalf("OS step error = %v, want the wrong build reported by the step itself\n%s", stepErr, out)
	}
}

// --artifact-url names no build, so none is checked afterwards.
func TestArtifactURLUpdateChecksNoBuild(t *testing.T) {
	url := gcsBaseURL + "/nightly/update.wendy"
	for _, tc := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, []string{"--artifact-url", url}},
		{"device update", newDeviceUpdateCmd, []string{"--artifact-url", url, "--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveChannelManifest(t)
			device := &prImageDevice{image: "pr-411"}
			out, err := runPRUpdate(t, device, tc.newCmd, tc.args...)
			if err != nil || !device.updated || strings.Contains(out, "is not running build") || strings.Contains(out, "Could not confirm") {
				t.Fatalf("error = %v, updated = %v, want the update accepted unjudged\n%s", err, device.updated, out)
			}
		})
	}
}
