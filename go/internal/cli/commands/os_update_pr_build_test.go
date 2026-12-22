package commands

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/osimage"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const (
	prImageOSVersion = "WendyOS-0.21.0"
	prImageAgent     = "2026.11.27-164921"
)

// prImageDevice is a supervised WendyOS device that installs an OS image. The
// update puts the image's own agent back in place of an uploaded one, as a
// real OS update does.
type prImageDevice struct {
	agentpb.UnimplementedWendyAgentServiceServer
	mu         sync.Mutex
	deviceType string
	// The build label the installed image is stamped with, and the one the
	// device runs before the update ("" for none).
	image, running string
	imageCommit    string
	bannerOnly     bool
	// The OS version both images report; prImageOSVersion when empty.
	osVersion string
	// The agent the device runs while no uploaded one does; prImageAgent when empty.
	agentVersion string
	// The image's own agent predates the build report.
	imageAgentSilent bool
	updated          bool
	allowLoss        bool
	// SHA-256 of the uploaded agent that runs; empty for the image's own.
	agent   string
	uploads []string
	// The device's driver service; nil serves one with no add-ons.
	drivers agentpbv2.WendyDriverServiceClient
	// onUpdate runs as UpdateOS starts, before the device takes the image.
	onUpdate func()
	// staleDeviceType is what the image's own agent reports until an agent is
	// uploaded, like an older agent that reports the machine name.
	staleDeviceType string
	// The uploaded agent is still on trial.
	onTrial bool
	// The supervisor re-checks the agent the device runs, as after an OS update.
	recheck bool
}

func (d *prImageDevice) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	osVersion, deviceType := cmp.Or(d.osVersion, prImageOSVersion), cmp.Or(d.deviceType, "raspberry-pi-5")
	if d.staleDeviceType != "" && d.agent == "" && len(d.uploads) == 0 {
		deviceType = d.staleDeviceType
	}
	agent := prImageAgent
	if d.agent == "" {
		agent = cmp.Or(d.agentVersion, prImageAgent)
	}
	resp := &agentpb.GetAgentVersionResponse{
		Version: agent, Os: "wendyos", CpuArchitecture: "arm64",
		OsVersion: &osVersion, DeviceType: &deviceType, Featureset: []string{"wendyos-update", "wendyos-build-id"},
		Supervision: &agentpb.AgentSupervision{Role: agentpb.AgentRole_AGENT_ROLE_APPROVED},
	}
	if d.recheck && d.agent == "" {
		resp.Supervision.Role = agentpb.AgentRole_AGENT_ROLE_TRIAL
	}
	if d.bannerOnly {
		resp.Featureset = []string{"wendyos-update"}
	}
	if d.updated && d.imageCommit != "" {
		resp.OsCommit = &d.imageCommit
	}
	if d.agent != "" {
		resp.BinarySha256 = d.agent
		resp.Supervision.UpdateState, resp.Supervision.UpdateSha256 = agentpb.AgentUpdateState_AGENT_UPDATE_STATE_APPROVED, d.agent
		if d.onTrial {
			resp.Supervision.Role, resp.Supervision.UpdateState = agentpb.AgentRole_AGENT_ROLE_TRIAL, agentpb.AgentUpdateState_AGENT_UPDATE_STATE_TRIAL
		}
	}
	if d.updated && (d.agent != "" || !d.imageAgentSilent) {
		resp.OsBuild = &d.image
	} else if !d.updated && d.running != "" {
		resp.OsBuild = &d.running
	}
	return resp, nil
}

func (d *prImageDevice) GetOSUpdateStatus(context.Context, *agentpb.GetOSUpdateStatusRequest) (*agentpb.GetOSUpdateStatusResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.updated {
		return &agentpb.GetOSUpdateStatusResponse{}, nil
	}
	return &agentpb.GetOSUpdateStatusResponse{
		HasResult: true, Outcome: agentpb.GetOSUpdateStatusResponse_OUTCOME_COMMITTED,
		OldOsVersion: cmp.Or(d.osVersion, prImageOSVersion), NewOsVersion: cmp.Or(d.osVersion, prImageOSVersion), CreatedAtUnix: time.Now().Unix(),
	}, nil
}

func (d *prImageDevice) UpdateOS(req *agentpb.UpdateOSRequest, stream grpc.ServerStreamingServer[agentpb.UpdateOSResponse]) error {
	if d.onUpdate != nil {
		d.onUpdate()
	}
	d.mu.Lock()
	d.allowLoss = req.GetAllowDriverLoss()
	d.updated, d.agent = true, ""
	d.mu.Unlock()
	return stream.Send(&agentpb.UpdateOSResponse{ResponseType: &agentpb.UpdateOSResponse_Completed_{
		Completed: &agentpb.UpdateOSResponse_Completed{RebootRequired: true},
	}})
}

func (d *prImageDevice) UpdateAgent(stream grpc.BidiStreamingServer[agentpb.UpdateAgentRequest, agentpb.UpdateAgentResponse]) error {
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			return status.Error(codes.InvalidArgument, "no update command")
		}
		if err != nil {
			return err
		}
		if u := msg.GetControl().GetUpdate(); u != nil {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.agent = u.GetSha256()
			d.uploads = append(d.uploads, d.agent)
			return status.Error(codes.Unavailable, "agent restarting")
		}
	}
}

// servePRManifest publishes pull request pr's image for the test. latest is
// the release version its entry also carries; the publish job leaves it empty.
func servePRManifest(t *testing.T, pr int, latest string) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	dir := fmt.Sprintf("/pr/%d/manifests/", pr)
	http.DefaultTransport = driverManifestTransport(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: req}
		switch strings.TrimPrefix(req.URL.String(), gcsBaseURL) {
		case dir + "master.json":
			resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"devices":{"raspberry-pi-5":{"latest":%q,"latest_nightly":"pr-%d","manifest_path":"pr/%d/manifests/raspberry-pi-5.json"}}}`,
				latest, pr, pr)))
		case dir + "raspberry-pi-5.json":
			resp.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"versions":{"pr-%d":{"ota_update_path":"pr/%d/update.wendy"},%q:{"ota_update_path":"pr/%d/update.wendy"}}}`,
				pr, pr, latest, pr)))
		default:
			resp.StatusCode, resp.Body = http.StatusNotFound, http.NoBody
		}
		return resp, nil
	})
}

// servePRImageDevice serves device in memory for the rest of the test and
// returns a function that opens a client connection to it. Call it inside
// the synctest bubble.
func servePRImageDevice(t *testing.T, device *prImageDevice) func() (*grpc.ClientConn, error) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	agentpb.RegisterWendyAgentServiceServer(srv, device)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.Stop(); _ = lis.Close() })
	return func() (*grpc.ClientConn, error) {
		cc, err := grpc.NewClient("passthrough:///pr-image-device",
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err == nil {
			t.Cleanup(func() { _ = cc.Close() })
		}
		return cc, err
	}
}

// runPRUpdate runs an update command against device and returns what it
// printed. The reboot and restart waits pass on synctest's clock.
func runPRUpdate(t *testing.T, device *prImageDevice, newCmd func() *cobra.Command, args ...string) (out string, err error) {
	t.Helper()
	// The pipe's reader has to stay outside the bubble, or its clock never moves.
	out = captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			dial := servePRImageDevice(t, device)
			// A mesh connection reconnects through its callback, and unlike a
			// Cloud tunnel the CLI waits for the reboot on it.
			tenant, tenantErr := meshid.ParseTenant("11111111-1111-4111-8111-111111111111")
			mesh, meshErr := meshid.ParseDevice(tenant, "22222222-2222-4222-8222-222222222222")
			if tenantErr != nil || meshErr != nil {
				t.Fatal(tenantErr, meshErr)
			}
			var connect func(context.Context) (*grpcclient.AgentConnection, error)
			connect = func(context.Context) (*grpcclient.AgentConnection, error) {
				cc, err := dial()
				if err != nil {
					return nil, err
				}
				var drivers agentpbv2.WendyDriverServiceClient = &osReconnectDriverClient{}
				if device.drivers != nil {
					drivers = device.drivers
				}
				return &grpcclient.AgentConnection{
					Conn: cc, AgentService: agentpb.NewWendyAgentServiceClient(cc),
					DriverService: drivers, Reconnect: connect, OperatorMeshTarget: mesh,
				}, nil
			}

			prevChoice, prevDevice, prevJSON, prevVersion := connectSimulatorChoiceFn, deviceFlag, jsonOutput, resolveAgentVersionFn
			t.Cleanup(func() {
				connectSimulatorChoiceFn, deviceFlag, jsonOutput, resolveAgentVersionFn = prevChoice, prevDevice, prevJSON, prevVersion
			})
			t.Setenv("WENDY_AGENT_SOCKET", "")
			deviceFlag, jsonOutput = "vm:robot", false
			connectSimulatorChoiceFn = func(ctx context.Context, _ *simulatorChoice, _ bool) (*SelectedDevice, error) {
				conn, err := connect(ctx)
				if err != nil {
					return nil, err
				}
				return &SelectedDevice{Agent: conn}, nil
			}
			resolveAgentVersionFn = func(bool) (string, string, error) { return prImageAgent, "test", nil }

			cmd := newCmd()
			cmd.SetErr(io.Discard)
			cmd.SetContext(t.Context())
			if flagErr := cmd.ParseFlags(args); flagErr != nil {
				t.Fatal(flagErr)
			}
			err = cmd.RunE(cmd, nil)
		})
	})
	return out, err
}

// The publish job writes a pull request's version as latest_nightly, but the
// image is stamped "pr-<N>" from the number whatever the manifest calls it.
// An entry that also carries a release version must not fail the update.
func TestPRUpdateExpectsTheBuildNamedAfterThePullRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os update", newOSUpdateCmd, []string{"--pr", "4461"}},
		{"device update", newDeviceUpdateCmd, []string{"--pr", "4461", "--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servePRManifest(t, 4461, "0.21.0")
			device := &prImageDevice{image: "pr-4461"}
			out, err := runPRUpdate(t, device, tc.newCmd, tc.args...)
			if err != nil || !device.updated {
				t.Fatalf("error = %v, updated = %v, want the update to succeed\n%s", err, device.updated, out)
			}
			if !strings.Contains(out, "Device is running WendyOS-0.21.0 (pr-4461).") || strings.Contains(out, "is not running build") {
				t.Fatalf("output must confirm build pr-4461 and report no other:\n%s", out)
			}
		})
	}
}

// The updated image runs its own agent, so the --binary agent is put back
// whatever build the device reports, and the build is judged after that.
func TestDeviceUpdatePutsTheBinaryBackBeforeJudgingThePRBuild(t *testing.T) {
	const other = "nightly-20261121T165425"
	const mismatch = "The device is not running build pr-4460: it reports build " + other + "."
	for _, tc := range []struct {
		name string
		// The build the image is stamped with, and whether only the --binary
		// agent reports it.
		image            string
		imageAgentSilent bool
	}{
		{"device runs another build", other, false},
		{"only the binary reports the other build", other, true},
		{"only the binary reports the requested build", "pr-4460", true},
		{"requested build is running", "pr-4460", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servePRManifest(t, 4460, "")
			binary := filepath.Join(t.TempDir(), "wendy-agent")
			if err := os.WriteFile(binary, []byte("dev agent"), 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("dev agent"))
			sha := hex.EncodeToString(sum[:])
			device := &prImageDevice{image: tc.image, imageAgentSilent: tc.imageAgentSilent}

			out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--binary", binary, "--pr", "4460", "--yes")
			// Once before the OS update and once onto the updated image.
			if !device.updated || len(device.uploads) != 2 || device.agent != sha {
				t.Fatalf("updated = %v, uploads = %v, running agent = %q, want the --binary agent %s uploaded twice and running (error %v)\n%s",
					device.updated, device.uploads, device.agent, sha, err, out)
			}
			if strings.Contains(out, "Could not confirm") {
				t.Errorf("the --binary agent reports the build, so it must be judged:\n%s", out)
			}
			if tc.image == "pr-4460" {
				if err != nil || strings.Contains(out, "is not running build") {
					t.Fatalf("error = %v, want the requested build accepted\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "not running the requested OS build") {
				t.Fatalf("error = %v, want the other build to fail the update\n%s", err, out)
			}
			if at := strings.Index(out, mismatch); at < strings.Index(out, "Dev agent re-applied") {
				t.Errorf("want %q after the re-apply:\n%s", mismatch, out)
			}
		})
	}
}

// Nothing is put back without --binary, and another build still fails the update.
func TestDeviceUpdateFailsWhenThePRImageIsAnotherBuild(t *testing.T) {
	servePRManifest(t, 4460, "")
	device := &prImageDevice{image: "nightly-20261121T165425"}
	out, err := runPRUpdate(t, device, newDeviceUpdateCmd, "--pr", "4460", "--yes")
	if err == nil || !strings.Contains(err.Error(), "not running the requested OS build") || len(device.uploads) != 0 ||
		!strings.Contains(out, "The device is not running build pr-4460: it reports build nightly-20261121T165425.") {
		t.Fatalf("error = %v, uploads = %v, want the other build to fail the update\n%s", err, device.uploads, out)
	}
}

// checkPRBuildAfterReconnects runs the last build check of a --pr update for
// build pr-4460 against a device that runs it. Its first reconnects fail with
// failures, in order; with stuck the last failure repeats and the device never
// answers. It returns what the check printed and how often it reconnected.
func checkPRBuildAfterReconnects(t *testing.T, failures []error, stuck bool) (out string, err error, tries int) {
	t.Helper()
	out = captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			dial := servePRImageDevice(t, &prImageDevice{image: "pr-4460", updated: true})
			prior := &grpcclient.AgentConnection{}
			prior.Reconnect = func(context.Context) (*grpcclient.AgentConnection, error) {
				tries++
				if tries <= len(failures) || stuck {
					return nil, failures[min(tries, len(failures))-1]
				}
				cc, err := dial()
				if err != nil {
					return nil, err
				}
				return &grpcclient.AgentConnection{Conn: cc, AgentService: agentpb.NewWendyAgentServiceClient(cc)}, nil
			}
			err = reportRunningOSBuild(t.Context(), prior, osBuild{label: "pr-4460"})
		})
	})
	return out, err, tries
}

// A device that cannot be reached for the last build check is tried again
// while its agent may still be restarting. One that stays unreachable fails
// the update with its own line, not the one for an agent too old to report
// a build, and a refused identity is never retried or blamed on the agent.
func TestPRBuildCheckRetriesAndFailsWhenTheDeviceCannotBeReached(t *testing.T) {
	unreachable := status.Error(codes.Unavailable, "connection refused")

	t.Run("device answers after a restart", func(t *testing.T) {
		out, err, tries := checkPRBuildAfterReconnects(t, []error{unreachable, unreachable}, false)
		if err != nil || tries != 3 || out != "" {
			t.Fatalf("error = %v, tries = %d, want the build confirmed on the third try without a line\n%s", err, tries, out)
		}
	})

	t.Run("device stays unreachable", func(t *testing.T) {
		out, err, tries := checkPRBuildAfterReconnects(t, []error{unreachable}, true)
		if err == nil || !strings.Contains(err.Error(), "could not reach the device to confirm the requested OS build") || tries < 2 {
			t.Fatalf("error = %v, tries = %d, want the update failed after more than one try\n%s", err, tries, out)
		}
		if !strings.Contains(out, "Could not confirm that the device is running build pr-4460: the device could not be reached") ||
			strings.Contains(out, "too old") {
			t.Fatalf("want the unreachable line and not the old-agent one:\n%s", out)
		}
	})

	t.Run("device identity refused", func(t *testing.T) {
		refused := fmt.Errorf("%w: another device answered", agentdial.ErrDeviceIdentityRefused)
		out, err, tries := checkPRBuildAfterReconnects(t, []error{refused}, true)
		if !errors.Is(err, agentdial.ErrDeviceIdentityRefused) || tries != 1 || out != "" {
			t.Fatalf("error = %v, tries = %d, want the refusal returned at once without a line\n%s", err, tries, out)
		}
	})
}

func TestPRUpdateChecksBuilderCommit(t *testing.T) {
	const want = "1234567890123456789012345678901234567890"
	for _, cmd := range []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"os", newOSUpdateCmd, []string{"--pr", "428"}},
		{"device", newDeviceUpdateCmd, []string{"--pr", "428", "--yes"}},
	} {
		for _, running := range []string{want, "1234567aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""} {
			t.Run(cmd.name+"/"+running, func(t *testing.T) {
				serveCountedManifests(t, map[string]string{
					"pr/428/manifests/master.json": `{"devices":{"raspberry-pi-5":{"latest_nightly":"pr-428","manifest_path":"pr/428/manifests/pi.json"}}}`,
					"pr/428/manifests/pi.json":     `{"versions":{"pr-428":{"ota_update_path":"pr/428/update.wendy","ota_commit":"` + want + `"}}}`,
				})
				device := &prImageDevice{image: "pr-428", imageCommit: running}
				out, err := runPRUpdate(t, device, cmd.newCmd, cmd.args...)
				if !device.updated || (err == nil) != (running == want) || (err != nil && !strings.Contains(err.Error(), "OS commit")) {
					t.Fatalf("running=%q err=%v\n%s", running, err, out)
				}
			})
		}
	}
}

func TestSharedBannerCannotDriveUpdates(t *testing.T) {
	serveChannelManifest(t)
	device := &prImageDevice{running: "pr-428", bannerOnly: true, osVersion: "WendyOS-" + channelRelease}
	out, err := runPRUpdate(t, device, newOSUpdateCmd)
	if err != nil || device.updated {
		t.Fatalf("stale banner triggered reinstall: %v\n%s", err, out)
	}
	device = &prImageDevice{running: channelNightly, image: "pr-428", bannerOnly: true}
	out, err = runPRUpdate(t, device, newOSUpdateCmd, "--nightly")
	if err != nil || !device.updated || !strings.Contains(out, "Could not confirm") {
		t.Fatalf("banner decided nightly selection or verification: %v\n%s", err, out)
	}
}

func TestOTARevisionMatchesSelectedStorage(t *testing.T) {
	dm := &deviceManifest{Versions: map[string]deviceVersion{"pr-42": {OTAUpdatePath: "sd", OTACommit: "first", NVMEOTAUpdatePath: "nvme", NVMEOTACommit: "second"}}}
	for medium, want := range map[string]string{"nvme": "second", "sd": "first"} {
		_, got, err := osimage.OTAArtifact(dm, "pr-42", medium)
		if err != nil || got != want {
			t.Fatalf("%s got %q, %v", medium, got, err)
		}
	}
}

func TestPickedNightlyUsesImageBuild(t *testing.T) {
	for _, current := range []bool{true, false} {
		t.Run(fmt.Sprint(current), func(t *testing.T) {
			serveChannelManifest(t)
			calls := stubListedDevicePicker(t, func(_ int, _ []tui.PickerItem) (string, error) { return "raspberry-pi-5", nil })
			device := &prImageDevice{deviceType: "unknown-board", image: "pr-428", running: channelRelease}
			if current {
				device.running = channelNightly
			}
			out, err := runPRUpdate(t, device, newOSUpdateCmd, "--nightly")
			if *calls != 1 || device.updated == current || (current && err != nil) || (!current && (err == nil || !strings.Contains(out, "not running build "+channelNightly))) {
				t.Fatalf("current=%v calls=%d updated=%v err=%v\n%s", current, *calls, device.updated, err, out)
			}
		})
	}
}
