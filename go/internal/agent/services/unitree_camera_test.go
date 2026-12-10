package services

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func unitreeVideoFixture(t *testing.T, caller context.Context) (agentpb.WendyVideoServiceClient, *VideoService, *UnitreeService, *teleopFixtureLink) {
	t.Helper()
	pairing := testUnitreeService(t)
	link := &teleopFixtureLink{testUnitreeLink: newTestUnitreeLink(), messages: make(chan unitree.TopicMessage, 4), video: make(chan unitree.VideoFrame, 4)}
	pairing.dial = func(context.Context, string, string, string) (unitreeLink, error) { return link, nil }
	if _, err := pairing.PairUnitree(unitreeTestContext(), unitreeTestRequest()); err != nil {
		t.Fatal(err)
	}
	video := newTestVideoService(func() ([]string, error) { return []string{"/dev/video0"}, nil }, func(string) (string, error) { return "USB camera", nil })
	video.SetUnitreeCameras(NewUnitreeRobotService(pairing))
	t.Cleanup(video.Shutdown)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			return h(caller, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			// Retain request cancellation while supplying the authenticated peer.
			return h(srv, peerStream{ss, cameraPeerContext(ss.Context(), caller)})
		}),
	)
	agentpb.RegisterWendyVideoServiceServer(server, video)
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///camera-test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); server.Stop(); listener.Close() })
	return agentpb.NewWendyVideoServiceClient(conn), video, pairing, link
}

func TestUnitreeCameraListUsesPairingAndRetainsIdentity(t *testing.T) {
	client, video, _, link := unitreeVideoFixture(t, unitreeTestContext())
	listed, err := client.ListVideoDevices(context.Background(), &agentpb.ListVideoDevicesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Devices) != 2 {
		t.Fatalf("cameras: %v", listed.Devices)
	}
	camera := listed.Devices[1]
	if camera.Name != "My Go2 front camera" || camera.StableId != "unitree:GO2TEST1:front" || camera.Path != "" || camera.Address != "192.0.2.20" || !camera.Online || !camera.HasCredentials || camera.Transport != agentpb.VideoTransport_VIDEO_TRANSPORT_IP || camera.Id <= maxVideoDeviceID {
		t.Fatalf("Go2 camera: %v", camera)
	}
	link.mu.Lock()
	subscribed := len(link.videoSub.topics)
	link.mu.Unlock()
	if subscribed != 0 {
		t.Fatal("listing started video")
	}
	link.online.Store(false)
	offline, err := client.ListVideoDevices(context.Background(), &agentpb.ListVideoDevicesRequest{IncludeUnpaired: true})
	if err != nil || len(offline.GetDevices()) != 2 {
		t.Fatalf("offline list: %v %v", offline, err)
	}
	if got := offline.Devices[1]; got.Id != camera.Id || got.StableId != camera.StableId || got.Online {
		t.Fatalf("offline camera: %v", got)
	}
	// A new video service resolves the same serial without an ephemeral ID map.
	restarted := newTestVideoService(func() ([]string, error) { return nil, nil }, nil)
	restarted.SetUnitreeCameras(video.unitreeCameras.Load())
	t.Cleanup(restarted.Shutdown)
	again, err := restarted.listUnitreeCameras(unitreeTestContext())
	if err != nil || len(again) != 1 || again[0].Id != camera.Id {
		t.Fatalf("restart: %v %v", again, err)
	}
	sources := newCameraDataAdapter(video).Discover(unitreeTestContext())
	if len(sources) != 2 || sources[0].ID != "v4l2:/dev/video0" || sources[1].ID != camera.StableId || sources[1].Healthy || sources[1].UnusableReason == "" {
		t.Fatalf("unexpected camera data sources: %v", sources)
	}
}

func TestUnitreeCameraStreamPreservesFramesAndReleasesViewer(t *testing.T) {
	for _, stable := range []bool{false, true} {
		t.Run(map[bool]string{false: "numeric", true: "stable"}[stable], func(t *testing.T) {
			client, _, _, link := unitreeVideoFixture(t, unitreeTestContext())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1")}
			if stable {
				req.StableId = unitreeCameraIdentity("GO2TEST1")
				req.DeviceId = unitreeCameraID("WRONG")
			}
			stream, err := client.StreamVideo(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			payload := []byte{0, 0, 0, 1, 0x65, 1, 2, 3}
			link.video <- unitree.VideoFrame{AnnexB: payload, Received: time.Unix(0, 123456789)}
			frame, err := stream.Recv()
			if err != nil || !bytes.Equal(frame.GetData(), payload) || frame.GetCodec() != agentpb.VideoCodec_VIDEO_CODEC_H264 || frame.GetTimestampNs() != 123456789 {
				t.Fatalf("frame: %v %v", frame, err)
			}
			cancel()
			if _, err := stream.Recv(); status.Code(err) != codes.Canceled {
				t.Fatalf("cancel: %v", err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				link.mu.Lock()
				released := link.videoSub.cancelled
				topics := append([]string(nil), link.videoSub.topics...)
				link.mu.Unlock()
				if released {
					if len(topics) != 1 || topics[0] != "video" || !link.Connected() || len(link.log()) != 0 {
						t.Fatalf("viewer affected robot connection or commands: %v", topics)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("video subscription leaked")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestUnitreeCameraAccessChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		code codes.Code
	}{
		{"plaintext", context.Background(), codes.Unauthenticated},
		{"foreign-owner", unitreeTLSContext(t, "urn:wendy:org:43:user:fixture"), codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _, link := unitreeVideoFixture(t, tc.ctx)
			listed, err := client.ListVideoDevices(context.Background(), &agentpb.ListVideoDevicesRequest{})
			if err != nil || len(listed.GetDevices()) != 1 || listed.Devices[0].Id != 0 {
				t.Fatalf("pairing exposed or local camera hidden: %v %v", listed, err)
			}
			for _, req := range []*agentpb.StreamVideoRequest{{DeviceId: unitreeCameraID("GO2TEST1")}, {StableId: unitreeCameraIdentity("GO2TEST1")}} {
				stream, err := client.StreamVideo(context.Background(), req)
				if err == nil {
					_, err = stream.Recv()
				}
				if status.Code(err) != tc.code {
					t.Fatalf("access: %v", err)
				}
			}
			link.mu.Lock()
			defer link.mu.Unlock()
			if len(link.videoSub.topics) != 0 {
				t.Fatal("unauthorized viewer subscribed")
			}
		})
	}
}

func TestUnitreeCameraRefusesUnavailableModesAndMissingRobots(t *testing.T) {
	client, _, _, link := unitreeVideoFixture(t, unitreeTestContext())
	for _, tc := range []struct {
		name string
		req  *agentpb.StreamVideoRequest
		code codes.Code
	}{
		{"raw", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1"), Codec: agentpb.VideoCodec_VIDEO_CODEC_RAW}, codes.FailedPrecondition},
		{"vp8", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1"), Codec: agentpb.VideoCodec_VIDEO_CODEC_VP8}, codes.InvalidArgument},
		{"resize", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1"), Width: 640, Height: 480}, codes.InvalidArgument},
		{"framerate", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1"), Framerate: 30}, codes.InvalidArgument},
		{"missing-id", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("MISSING")}, codes.NotFound},
		{"missing-stable", &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1"), StableId: unitreeCameraIdentity("MISSING")}, codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := client.StreamVideo(context.Background(), tc.req)
			if err == nil {
				_, err = stream.Recv()
			}
			if status.Code(err) != tc.code {
				t.Fatalf("error: %v", err)
			}
		})
	}
	if _, err := client.GetCameraControls(context.Background(), &agentpb.GetCameraControlsRequest{DeviceId: unitreeCameraID("GO2TEST1")}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("controls: %v", err)
	}
	link.mu.Lock()
	subscribed := len(link.videoSub.topics)
	link.mu.Unlock()
	if subscribed != 0 {
		t.Fatal("invalid request started video")
	}
	link.online.Store(false)
	stream, err := client.StreamVideo(context.Background(), &agentpb.StreamVideoRequest{DeviceId: unitreeCameraID("GO2TEST1")})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("disconnected: %v", err)
	}
}

func cameraPeerContext(ctx, caller context.Context) context.Context {
	if p, ok := peer.FromContext(caller); ok {
		return peer.NewContext(ctx, p)
	}
	return ctx
}

func TestUnitreeCameraDisconnectEndsStream(t *testing.T) {
	client, _, pairing, link := unitreeVideoFixture(t, unitreeTestContext())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.StreamVideo(ctx, &agentpb.StreamVideoRequest{StableId: unitreeCameraIdentity("GO2TEST1")})
	if err != nil {
		t.Fatal(err)
	}
	link.video <- unitree.VideoFrame{AnnexB: []byte{0, 0, 0, 1, 0x65}, Received: time.Now()}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if err := pairing.Rebind(unitree.PairingOwner{OrgID: 43}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("rebound stream: %v", err)
	}
	listed, err := client.ListVideoDevices(ctx, &agentpb.ListVideoDevicesRequest{})
	if err != nil || len(listed.GetDevices()) != 1 {
		t.Fatalf("rebound camera list: %v %v", listed, err)
	}
}

func TestUnitreeCameraIDCollisionCannotSelectWrongRobot(t *testing.T) {
	_, video, pairing, _ := unitreeVideoFixture(t, unitreeTestContext())
	// These serials share the first 31 digest bits. Neither may be selected by
	// list order when the user passes that numeric camera ID.
	for _, serial := range []string{"GO2COLLIDE023801", "GO2COLLIDE072029"} {
		if err := pairing.store.Save(unitree.Pairing{Device: unitree.Device{Serial: serial, Name: serial, Address: "192.0.2.21", EncryptionKey: unitreeTestKey}, PairedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if unitreeCameraID("GO2COLLIDE023801") != unitreeCameraID("GO2COLLIDE072029") {
		t.Fatal("fixture no longer collides")
	}
	if _, err := video.listUnitreeCameras(unitreeTestContext()); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ambiguous IDs: %v", err)
	}
}

func TestDataRecordsPairedGo2ByExplicitSource(t *testing.T) {
	_, video, _, link := unitreeVideoFixture(t, unitreeTestContext())
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := NewDataService(manager)
	svc.adHocDrain = 0
	svc.SetVideoService(video)
	id := unitreeCameraIdentity("GO2TEST1")
	// The ROS 2 bridge already exposes a camera for default capture.
	if data.RecordedByDefault(data.Source{Kind: "camera", ID: id, Healthy: true}) || !data.RecordedByDefault(data.Source{Kind: "camera", ID: "v4l2:/dev/video128", Healthy: true}) {
		t.Fatal("implicit selection must keep the ROS camera and skip the direct feed")
	}
	if _, err := svc.Start(context.Background(), &v2.DataStartRequest{Sources: []string{id}}); err == nil {
		t.Fatal("an unauthenticated caller selected the paired camera")
	}
	payload := []byte{0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 2, 0, 0, 1, 0x65, 3}
	received := time.Now()
	link.video <- unitree.VideoFrame{AnnexB: payload, RTPTimestamp: 90000, Received: received, SampleID: 17}
	ctx := unitreeTestContext()
	if _, err := svc.Start(ctx, &v2.DataStartRequest{Sources: []string{id}}); err != nil {
		t.Fatal(err)
	}
	session, ok := manager.ActiveSession(data.AdHocEpisodeKey)
	if !ok {
		t.Fatal("episode did not start")
	}
	if _, err := svc.Stop(ctx, &v2.DataStopRequest{}); err != nil {
		t.Fatal(err)
	}
	dir := strings.TrimSuffix(session.Directory, ".partial")
	raw, err := os.ReadFile(filepath.Join(dir, "cameras", safeCaptureName(id), "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var index cameraIndexRecord
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if index.NativeClockDomain != unitreeVideoClock || index.NativeTimestampNanos != int64(time.Second) || index.AgentCaptureRealtimeNanos != uint64(received.UnixNano()) || index.SampleID != 17 || index.Codec != agentpb.VideoCodec_VIDEO_CODEC_H264.String() {
		t.Fatalf("camera index: %+v", index)
	}
	segment, err := os.ReadFile(filepath.Join(dir, index.Segment))
	if err != nil || !bytes.Equal(segment, payload) {
		t.Fatalf("stored camera frame %x, error %v", segment, err)
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if !link.videoSub.cancelled || len(link.calls) != 0 {
		t.Fatalf("capture left a subscription or issued commands: %+v %v", link.videoSub, link.calls)
	}
}
