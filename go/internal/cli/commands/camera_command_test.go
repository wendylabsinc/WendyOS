package commands

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type cameraViewCommandClient struct {
	agentpb.WendyVideoServiceClient
	devices []*agentpb.VideoDevice
	listed  bool
	request *agentpb.StreamVideoRequest
	err     error
}

func (c *cameraViewCommandClient) ListVideoDevices(context.Context, *agentpb.ListVideoDevicesRequest, ...grpc.CallOption) (*agentpb.ListVideoDevicesResponse, error) {
	c.listed = true
	return &agentpb.ListVideoDevicesResponse{Devices: c.devices}, nil
}

func (c *cameraViewCommandClient) StreamVideo(_ context.Context, req *agentpb.StreamVideoRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.VideoFrame], error) {
	c.request = req
	return nil, c.err
}

func TestCameraViewNonInteractiveSelection(t *testing.T) {
	streamErr := errors.New("test stream unavailable")
	for _, tc := range []struct {
		name     string
		args     []string
		devices  []*agentpb.VideoDevice
		wantID   uint32
		stableID string
		listed   bool
		wantErr  string
	}{
		{name: "one camera", devices: []*agentpb.VideoDevice{usbCam(42, "front")}, wantID: 42, listed: true},
		{name: "legacy agent includes unpaired", devices: []*agentpb.VideoDevice{{Id: 2, Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_IP}, usbCam(42, "front")}, wantID: 42, listed: true},
		{name: "explicit zero", args: []string{"--id", "0"}},
		{name: "stable identity", args: []string{"--stable-id", "usb-front"}, stableID: "usb-front"},
		{name: "ambiguous cameras", devices: []*agentpb.VideoDevice{usbCam(0, "front"), usbCam(1, "rear")}, listed: true, wantErr: "multiple cameras found; pass --id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Even when launched from a TTY, the flag must prohibit the picker.
			stubInteractive(t)
			client := &cameraViewCommandClient{devices: tc.devices, err: streamErr}
			previous := resolveCameraTargetFn
			resolveCameraTargetFn = func(_ context.Context, opts ...resolveOption) (*SelectedDevice, error) {
				var cfg resolveConfig
				for _, opt := range opts {
					opt(&cfg)
				}
				if !cfg.nonInteractive || !cfg.suppressUpdateCheck || !cfg.disableSessionBroker {
					t.Fatalf("background connection options = %+v", cfg)
				}
				return &SelectedDevice{Agent: &grpcclient.AgentConnection{VideoService: client}}, nil
			}
			t.Cleanup(func() { resolveCameraTargetFn = previous })

			cmd := newCameraViewCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(append([]string{"--non-interactive"}, tc.args...))
			err := cmd.ExecuteContext(context.Background())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				if client.request != nil {
					t.Fatal("ambiguous camera selection started a stream")
				}
			} else {
				if !errors.Is(err, streamErr) {
					t.Fatalf("error = %v, want stream error", err)
				}
				if client.request == nil || client.request.GetDeviceId() != tc.wantID || client.request.GetStableId() != tc.stableID {
					t.Fatalf("stream request = %v", client.request)
				}
			}
			if client.listed != tc.listed {
				t.Fatalf("listed = %v, want %v", client.listed, tc.listed)
			}
		})
	}
}

func TestCameraViewSaysWhyASharedStableIDWasRefused(t *testing.T) {
	// The agent refuses a by-id name two connected cameras share and names the
	// ports to use instead. That sentence is the whole fix from the operator's
	// side, so `camera view --stable-id` (and the chat tool that runs it) must
	// print it rather than a summary of it.
	const refusal = `stable id "by-id:usb-Acme_Cam_SN1-video-index0" is ambiguous: two or more connected cameras have the same vendor, model and serial number, so it cannot tell them apart; use the port-based id of the camera you mean: [by-path:usb-0:2.3:1.0-video-index0 by-path:usb-0:2.4:1.0-video-index0]`
	client := &cameraViewCommandClient{err: status.Error(codes.FailedPrecondition, refusal)}
	previous := resolveCameraTargetFn
	resolveCameraTargetFn = func(context.Context, ...resolveOption) (*SelectedDevice, error) {
		return &SelectedDevice{Agent: &grpcclient.AgentConnection{VideoService: client}}, nil
	}
	t.Cleanup(func() { resolveCameraTargetFn = previous })

	cmd := newCameraViewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--non-interactive", "--stable-id", "by-id:usb-Acme_Cam_SN1-video-index0"})
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("error = %v, want the agent's refusal in full", err)
	}
}

func TestCameraViewClosedTerminalDoesNotOpenPicker(t *testing.T) {
	stubNonInteractive(t)
	previous := resolveCameraTargetFn
	resolveCameraTargetFn = func(context.Context, ...resolveOption) (*SelectedDevice, error) {
		return &SelectedDevice{Agent: &grpcclient.AgentConnection{VideoService: &cameraViewCommandClient{
			devices: []*agentpb.VideoDevice{usbCam(0, "front"), usbCam(1, "rear")},
		}}}, nil
	}
	t.Cleanup(func() { resolveCameraTargetFn = previous })
	cmd := newCameraViewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "multiple cameras found; pass --id") {
		t.Fatalf("error = %v, want explicit camera selection", err)
	}
}

func TestCameraPlaybackNonInteractiveNeverInstalls(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubInteractive(t)
	stubConfirmFn(t, func(string) bool {
		t.Fatal("background playback must not prompt for installation")
		return false
	})
	stubInstallGStreamer(t, func(context.Context) error {
		t.Fatal("background playback must not install GStreamer")
		return nil
	})
	stream := &mockVideoStream{frames: []*agentpb.VideoFrame{{Codec: agentpb.VideoCodec_VIDEO_CODEC_H264}}}
	err := playVideoWithGStreamer(context.Background(), stream, false)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want missing GStreamer", err)
	}
}

func TestCameraViewUnattendedCredentialReason(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("WENDY_CAMERA_PASSWORD", "")
	client := &cameraViewCommandClient{err: streamreason.New(codes.Unauthenticated, "remote credential detail",
		streamreason.IPCameraNoCredentials, map[string]string{"device_id": "7"})}
	previous, previousJSON := resolveCameraTargetFn, jsonOutput
	t.Cleanup(func() { resolveCameraTargetFn, jsonOutput = previous, previousJSON })
	resolveCameraTargetFn = func(context.Context, ...resolveOption) (*SelectedDevice, error) {
		return &SelectedDevice{Agent: &grpcclient.AgentConnection{VideoService: client}}, nil
	}
	cmd := newCameraViewCmd()
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output in JSON format")
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--id", "7", "--stdout", "--non-interactive", "--json"})
	err := cmd.ExecuteContext(t.Context())
	if !errors.Is(err, errNoCameraCredentials) || CameraErrorReason(err) != streamreason.IPCameraNoCredentials {
		t.Fatalf("missing credential reason after resolution: %v", err)
	}
	if !strings.Contains(err.Error(), "wendy device camera login 7") || strings.Contains(err.Error(), "remote credential detail") {
		t.Fatalf("unexpected guidance: %v", err)
	}
}
