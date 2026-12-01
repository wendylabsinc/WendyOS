package commands

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	prImageOSVersion = "WendyOS-0.21.0"
	prImageAgent     = "2026.11.27-164921"
)

// prImageDevice is a supervised WendyOS device that installs the image of a
// pull request. The update puts the image's own agent back in place of an
// uploaded one, as a real OS update does.
type prImageDevice struct {
	agentpb.UnimplementedWendyAgentServiceServer
	mu sync.Mutex
	// The build label the pull request's image is stamped with.
	image string
	// The image's own agent predates the build report.
	imageAgentSilent bool
	updated          bool
	// SHA-256 of the uploaded agent that runs; empty for the image's own.
	agent   string
	uploads []string
}

func (d *prImageDevice) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	osVersion, deviceType := prImageOSVersion, "raspberry-pi-5"
	resp := &agentpb.GetAgentVersionResponse{
		Version: prImageAgent, Os: "wendyos", CpuArchitecture: "arm64",
		OsVersion: &osVersion, DeviceType: &deviceType, Featureset: []string{"wendyos-update"},
		Supervision: &agentpb.AgentSupervision{Role: agentpb.AgentRole_AGENT_ROLE_APPROVED},
	}
	if d.agent != "" {
		resp.BinarySha256 = d.agent
		resp.Supervision.UpdateState, resp.Supervision.UpdateSha256 = agentpb.AgentUpdateState_AGENT_UPDATE_STATE_APPROVED, d.agent
	}
	if d.updated && (d.agent != "" || !d.imageAgentSilent) {
		resp.OsBuild = &d.image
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
		OldOsVersion: prImageOSVersion, NewOsVersion: prImageOSVersion, CreatedAtUnix: time.Now().Unix(),
	}, nil
}

func (d *prImageDevice) UpdateOS(_ *agentpb.UpdateOSRequest, stream grpc.ServerStreamingServer[agentpb.UpdateOSResponse]) error {
	d.mu.Lock()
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

// runPRUpdate runs an update command against device and returns what it
// printed. The reboot and restart waits pass on synctest's clock.
func runPRUpdate(t *testing.T, device *prImageDevice, newCmd func() *cobra.Command, args ...string) (out string, err error) {
	t.Helper()
	// The pipe's reader has to stay outside the bubble, or its clock never moves.
	out = captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			lis := bufconn.Listen(1 << 20)
			srv := grpc.NewServer()
			agentpb.RegisterWendyAgentServiceServer(srv, device)
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(func() { srv.Stop(); _ = lis.Close() })
			// A mesh connection reconnects through its callback, and unlike a
			// Cloud tunnel the CLI waits for the reboot on it.
			tenant, tenantErr := meshid.ParseTenant("11111111-1111-4111-8111-111111111111")
			mesh, meshErr := meshid.ParseDevice(tenant, "22222222-2222-4222-8222-222222222222")
			if tenantErr != nil || meshErr != nil {
				t.Fatal(tenantErr, meshErr)
			}
			var connect func(context.Context) (*grpcclient.AgentConnection, error)
			connect = func(context.Context) (*grpcclient.AgentConnection, error) {
				cc, err := grpc.NewClient("passthrough:///pr-image-device",
					grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
					grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return nil, err
				}
				t.Cleanup(func() { _ = cc.Close() })
				return &grpcclient.AgentConnection{
					Conn: cc, AgentService: agentpb.NewWendyAgentServiceClient(cc),
					DriverService: &osReconnectDriverClient{}, Reconnect: connect, OperatorMeshTarget: mesh,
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
