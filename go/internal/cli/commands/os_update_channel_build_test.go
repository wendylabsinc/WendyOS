package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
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
		"agent/manifest.json": `{"latest":"2026.11.27-164921","versions":{"2026.12.19-212814":{"is_nightly":true},"2026.12.20-111111":{"is_nightly":false}}}`,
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

// The stable channel puts the release back on a device that runs a nightly or
// a PR image, though both report the release's version.
func TestStableUpdateReplacesANightlyOrPRImage(t *testing.T) {
	for _, cmd := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, nil},
		{"device update", newDeviceUpdateCmd, []string{"--yes"}},
	} {
		for _, running := range []string{channelNightly, "pr-411"} {
			t.Run(cmd.name+"/"+running, func(t *testing.T) {
				serveChannelManifest(t)
				device := &prImageDevice{running: running, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
				out, err := runPRUpdate(t, device, cmd.newCmd, cmd.args...)
				if err != nil || !device.updated || strings.Contains(out, "already at the latest version") {
					t.Fatalf("error = %v, updated = %v, want the %s release installed over %s\n%s", err, device.updated, channelRelease, running, out)
				}
			})
		}
	}
}

// After a plain stable update puts the release OS back, a nightly agent goes
// back too. A run that leaves the OS as it was keeps the agent.
func TestStableUpdateTakesANightlyAgentBackWithTheOS(t *testing.T) {
	url := gcsBaseURL + "/release/update.wendy"
	for _, tc := range []struct {
		name    string
		newCmd  func() *cobra.Command
		args    []string
		running string // the build before the update; a nightly when empty
		want    bool
	}{
		{"os update", newOSUpdateCmd, nil, "", true},
		{"os update to an artifact", newOSUpdateCmd, []string{"--artifact-url", url}, "", false},
		{"os update from an older release", newOSUpdateCmd, nil, "0.22.0", false},
		{"device update", newDeviceUpdateCmd, []string{"--yes"}, "", true},
		{"device update to an artifact", newDeviceUpdateCmd, []string{"--artifact-url", url, "--yes"}, "", false},
		{"device update from an older release", newDeviceUpdateCmd, []string{"--yes"}, "0.22.0", false},
		{"device update that only reports", newDeviceUpdateCmd, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveChannelManifest(t)
			perform := performAgentUpdateFn
			t.Cleanup(func() { performAgentUpdateFn = perform })
			var asked bool
			performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
				asked = true
				return "", agentupgrade.TerminalError(status.Error(codes.FailedPrecondition, "an agent update is being verified; retry in a few minutes"))
			}
			device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
			if tc.running != "" {
				device.running, device.osVersion = tc.running, "WendyOS-"+tc.running
			}
			out, err := runPRUpdate(t, device, tc.newCmd, tc.args...)
			if err != nil || asked != tc.want {
				t.Fatalf("error = %v, agent taken back = %v, want %v\n%s", err, asked, tc.want, out)
			}
		})
	}
}

// The OS update already succeeded, so failing to take the agent back only warns.
func TestAFailedAgentTakeBackDoesNotFailTheUpdate(t *testing.T) {
	for _, cmd := range []struct {
		newCmd func() *cobra.Command
		args   []string
	}{{newOSUpdateCmd, nil}, {newDeviceUpdateCmd, []string{"--yes"}}} {
		serveChannelManifest(t)
		fastTakeBack(t)
		perform := performAgentUpdateFn
		t.Cleanup(func() { performAgentUpdateFn = perform })
		tries := 0
		performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
			tries++
			return "", errors.New("upload interrupted")
		}
		device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
		out, err := runPRUpdate(t, device, cmd.newCmd, cmd.args...)
		if err != nil || tries != takeBackAttempts || !strings.Contains(out, "still runs agent 2026.12.19-212814") {
			t.Fatalf("error = %v, tries = %d, want %d tries, success and a warning naming the agent that runs\n%s", err, tries, takeBackAttempts, out)
		}
	}
}

// --binary keeps a PR or nightly image, and an agent-only JSON run keeps the
// nightly agent.
func TestStableUpdateKeepsTheBuildWhenOnlyTheAgentIsAskedFor(t *testing.T) {
	t.Run("binary", func(t *testing.T) {
		serveChannelManifest(t)
		binary := filepath.Join(t.TempDir(), "wendy-agent")
		if err := os.WriteFile(binary, []byte("dev agent"), 0o600); err != nil {
			t.Fatal(err)
		}
		device := &prImageDevice{running: "pr-411", osVersion: "WendyOS-" + channelRelease}
		out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--binary", binary, "--yes")
		if err != nil || device.updated || len(device.uploads) != 1 {
			t.Fatalf("error = %v, updated = %v, uploads = %d, want the binary pushed and the PR image kept\n%s", err, device.updated, len(device.uploads), out)
		}
	})
	t.Run("agent only", func(t *testing.T) {
		serveChannelManifest(t)
		device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, osVersion: "WendyOS-" + channelRelease}
		agentOnly := func() *cobra.Command { jsonOutput = true; return newDeviceUpdateCmd() }
		out, err := runPRUpdate(t, device, agentOnly)
		if err != nil || len(device.uploads) != 0 {
			t.Fatalf("error = %v, uploads = %d, want the nightly agent kept\n%s", err, len(device.uploads), out)
		}
	})
}

// Without --binary, device update checks the build in its own OS step.
func TestDeviceUpdateChecksTheBuildWithTheOutcome(t *testing.T) {
	serveChannelManifest(t)
	osStep := maybeCheckOSUpdateFn
	t.Cleanup(func() { maybeCheckOSUpdateFn = osStep })
	var stepErr error
	maybeCheckOSUpdateFn = func(ctx context.Context, v *agentpb.GetAgentVersionResponse, c *grpcclient.AgentConnection,
		nightly, yes bool, url string, pr int, reapplyBinary, noDrivers bool) (osUpdateOutcome, error) {
		outcome, err := osStep(ctx, v, c, nightly, yes, url, pr, reapplyBinary, noDrivers)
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

func TestReturnToReleasePreservesStableAndUnknownAgents(t *testing.T) {
	for _, v := range []string{"2026.12.20-111111", "2026.12.21-111111"} {
		t.Run(v, func(t *testing.T) {
			serveChannelManifest(t)
			old := performAgentUpdateFn
			t.Cleanup(func() { performAgentUpdateFn = old })
			called := false
			performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
				called = true
				return "", errors.New("unexpected downgrade")
			}
			device := &prImageDevice{agentVersion: v, running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
			out, err := runPRUpdate(t, device, newOSUpdateCmd)
			if err != nil || !device.updated || called {
				t.Fatalf("err=%v updated=%v downgrade=%v\n%s", err, device.updated, called, out)
			}
		})
	}
}

func TestReleaseAgentLostAcknowledgement(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprint(landed), func(t *testing.T) {
			serveChannelManifest(t)
			fastTakeBack(t)
			device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
			old := performAgentUpdateFn
			t.Cleanup(func() { performAgentUpdateFn = old })
			called := false
			performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
				called = true
				if landed {
					device.mu.Lock()
					device.agent = "new-sha"
					device.mu.Unlock()
				}
				return "new-sha", agentupgrade.ErrUnconfirmed
			}
			out, err := runPRUpdate(t, device, newOSUpdateCmd)
			if err != nil || !called || strings.Contains(out, "still runs agent 2026.12.19-212814") == landed || strings.Contains(out, "kept agent") {
				t.Fatalf("err=%v landed=%v\n%s", err, landed, out)
			}
		})
	}
}

// The connection can drop before the release agent lands. The next try, after
// the device answers again, must still switch the agent.
func TestTheAgentTakeBackRetriesADroppedUpload(t *testing.T) {
	for _, cmd := range []struct {
		newCmd func() *cobra.Command
		args   []string
	}{{newOSUpdateCmd, nil}, {newDeviceUpdateCmd, []string{"--yes"}}} {
		serveChannelManifest(t)
		fastTakeBack(t)
		device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
		old := performAgentUpdateFn
		t.Cleanup(func() { performAgentUpdateFn = old })
		tries := 0
		performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
			tries++
			if tries == 1 {
				return "release-sha", agentupgrade.ErrUnconfirmed
			}
			device.mu.Lock()
			device.agent = "release-sha"
			device.mu.Unlock()
			return "release-sha", nil
		}
		out, err := runPRUpdate(t, device, cmd.newCmd, cmd.args...)
		if err != nil || tries != 2 || device.agent != "release-sha" || strings.Contains(out, "still runs agent") {
			t.Fatalf("error = %v, tries = %d, agent = %q, want the release agent on the second try\n%s", err, tries, device.agent, out)
		}
	}
}

// A release agent the device rejects is not uploaded again.
func TestARejectedReleaseAgentIsNotRetried(t *testing.T) {
	serveChannelManifest(t)
	fastTakeBack(t)
	device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
	old := performAgentUpdateFn
	t.Cleanup(func() { performAgentUpdateFn = old })
	tries := 0
	performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
		tries++
		return "", &agentupgrade.RejectedError{Verdict: agentupgrade.Verdict{Running: "2026.12.19-212814"}}
	}
	out, err := runPRUpdate(t, device, newOSUpdateCmd)
	if err != nil || tries != 1 || !strings.Contains(out, "kept agent 2026.12.19-212814") {
		t.Fatalf("error = %v, tries = %d, want one try and a warning\n%s", err, tries, out)
	}
}

// A release agent still on trial can roll back, so it does not count as switched
// and is not uploaded again.
func TestAReleaseAgentOnTrialIsNotCountedAsSwitched(t *testing.T) {
	serveChannelManifest(t)
	fastTakeBack(t)
	device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
	old := performAgentUpdateFn
	t.Cleanup(func() { performAgentUpdateFn = old })
	tries := 0
	performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
		tries++
		device.mu.Lock()
		device.agent, device.onTrial = "release-sha", true
		device.mu.Unlock()
		return "release-sha", agentupgrade.ErrUnconfirmed
	}
	out, err := runPRUpdate(t, device, newOSUpdateCmd)
	if err != nil || tries != 1 || strings.Contains(out, "Agent is back on the release") || !strings.Contains(out, "still testing agent") {
		t.Fatalf("error = %v, tries = %d, want one try and a warning that the device is still testing the agent\n%s", err, tries, out)
	}
}

// After the OS update the supervisor re-checks the nightly on trial. The device
// takes uploads during that re-check, so the first try still uploads.
func TestANightlyBeingRecheckedIsTakenBackAtOnce(t *testing.T) {
	serveChannelManifest(t)
	fastTakeBack(t)
	device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease, recheck: true}
	old := performAgentUpdateFn
	t.Cleanup(func() { performAgentUpdateFn = old })
	tries := 0
	performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
		tries++
		device.mu.Lock()
		device.agent = "release-sha"
		device.mu.Unlock()
		return "release-sha", nil
	}
	out, err := runPRUpdate(t, device, newOSUpdateCmd)
	if err != nil || tries != 1 || device.agent != "release-sha" || strings.Contains(out, "not switched yet") {
		t.Fatalf("error = %v, tries = %d, agent = %q, want the release agent on the first try\n%s", err, tries, device.agent, out)
	}
}

func fastTakeBack(t *testing.T) {
	t.Helper()
	fastVerdict(t)
	delay := takeBackRetryDelay
	takeBackRetryDelay = 0
	t.Cleanup(func() { takeBackRetryDelay = delay })
}

// A failed reconnect can hide the supervisor's verdict until the next probe.
func TestTakeBackChecksLateRejectionAgainstUploadedSHA(t *testing.T) {
	for _, tc := range []struct {
		rejectedSHA string
		wantUploads int
	}{
		{"release-sha", 1},
		{"other-sha", 2},
	} {
		t.Run(tc.rejectedSHA, func(t *testing.T) {
			serveChannelManifest(t)
			fastTakeBack(t)
			const nightly = "2026.12.19-212814"
			client := &scriptedVersionClient{steps: []versionStep{
				supervised(nightly, "approved", "approved", "nightly-sha", ""),
				supervised(nightly, "approved", "rejected", tc.rejectedSHA, "trial failed"),
			}}
			prior := &grpcclient.AgentConnection{Reconnect: func(context.Context) (*grpcclient.AgentConnection, error) {
				return &grpcclient.AgentConnection{AgentService: client, Reconnect: noReconnect}, nil
			}}
			old := performAgentUpdateFn
			t.Cleanup(func() { performAgentUpdateFn = old })
			uploads := 0
			performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
				uploads++
				if uploads == 1 {
					return "release-sha", agentupgrade.ErrUnconfirmed
				}
				return "", &agentupgrade.UpdatesPausedError{Reason: "updates paused"}
			}
			out := captureStdout(t, func() { takeAgentBackToRelease(context.Background(), prior) })
			if uploads != tc.wantUploads || strings.Contains(out, "trial failed") != (tc.rejectedSHA == "release-sha") || !strings.Contains(out, nightly) {
				t.Fatalf("uploads = %d, want %d\n%s", uploads, tc.wantUploads, out)
			}
		})
	}
}

func TestTakeBackUploadRefusals(t *testing.T) {
	for _, tc := range []struct {
		code        codes.Code
		message     string
		wantUploads int
	}{
		{codes.ResourceExhausted, "update stream exceeds maximum agent binary size (128 MiB)", 1},
		{codes.PermissionDenied, "permission denied", 1},
		{codes.Unimplemented, "unknown method UpdateAgent", 1},
		{codes.ResourceExhausted, "server busy", takeBackAttempts},
		{codes.DataLoss, "agent update binary signature verification failed; refusing install", takeBackAttempts},
		{codes.DataLoss, "SHA256 mismatch", takeBackAttempts},
	} {
		t.Run(tc.message, func(t *testing.T) {
			serveChannelManifest(t)
			fastTakeBack(t)
			device := &prImageDevice{agentVersion: "2026.12.19-212814", running: channelNightly, image: channelRelease, osVersion: "WendyOS-" + channelRelease}
			old := performAgentUpdateFn
			t.Cleanup(func() { performAgentUpdateFn = old })
			uploads := 0
			performAgentUpdateFn = func(context.Context, *grpcclient.AgentConnection, string, string, bool) (string, error) {
				uploads++
				return "release-sha", agentupgrade.TerminalError(status.Error(tc.code, tc.message))
			}
			out, err := runPRUpdate(t, device, newOSUpdateCmd)
			if err != nil || uploads != tc.wantUploads || !strings.Contains(out, tc.message) {
				t.Fatalf("error = %v, uploads = %d, want %d and the refusal reason\n%s", err, uploads, tc.wantUploads, out)
			}
		})
	}
}
