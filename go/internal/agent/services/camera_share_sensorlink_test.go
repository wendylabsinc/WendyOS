package services

import (
	"context"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	csSensorLinkBase     = "video96"
	csSensorLinkPath     = "/dev/" + csSensorLinkBase
	csSensorLinkName     = "bench:cam"
	csSensorLinkIdentity = "sensorlink:asset-8:1"
)

// csPairSensorLinkCamera puts a camera paired over SensorLink on the harness's
// device as mcusource mounts one: a loopback node in the MCU band that sysfs
// has no device, driver or identity for, named by its source and channel. The
// node lists no size, as a loopback node nobody writes to lists none, and the
// test fails if it is asked: what the camera sends is its capture source's to
// say.
func csPairSensorLinkCamera(t *testing.T, h *csHarness) *SensorFrameFeed {
	t.Helper()
	csMountSensorLinkCameras(h, map[uint32]string{96: csSensorLinkIdentity})
	h.putCameraAt(csSensorLinkBase, csCamera{name: csSensorLinkName})
	sizes := enumerateRawFrameSizes
	enumerateRawFrameSizes = func(path string, pixfmt uint32) [][2]uint32 {
		if path == csSensorLinkPath {
			t.Errorf("the camera's loopback node was asked for the sizes it lists")
			return nil
		}
		return sizes(path, pixfmt)
	}
	csRestoreStubs(t, func() { enumerateRawFrameSizes = sizes })
	classify, identity, present := h.s.classifyTransport, h.s.cameraIdentity, h.s.presentCameras
	h.s.classifyTransport = func(base string) (camera.Transport, string) {
		if base == csSensorLinkBase {
			return camera.TransportUnknown, ""
		}
		return classify(base)
	}
	h.s.cameraIdentity = func(base string) (camera.Identity, error) {
		if base == csSensorLinkBase {
			return camera.Identity{}, fs.ErrNotExist
		}
		return identity(base)
	}
	h.s.presentCameras = func() map[string]camera.Identity {
		out := present()
		delete(out, csSensorLinkBase)
		return out
	}
	feed := NewSensorFrameFeed()
	h.s.SetSensorFrameFeed(feed)
	h.s.SetSensorCameraIdentities(func() map[uint32]string {
		h.mu.Lock()
		defer h.mu.Unlock()
		return maps.Clone(csSensorLinkMounts[h])
	})
	t.Cleanup(func() {
		h.mu.Lock()
		delete(csSensorLinkMounts, h)
		h.mu.Unlock()
	})
	sfCanDeriveFrames(h.s)
	return feed
}

// csSensorLinkMounts is what each harness's sensor supervisor has mounted, by
// node number, guarded by the harness's mutex: pumps ask while a test changes
// it.
var csSensorLinkMounts = map[*csHarness]map[uint32]string{}

func csMountSensorLinkCameras(h *csHarness, mounted map[uint32]string) {
	h.mu.Lock()
	csSensorLinkMounts[h] = mounted
	h.mu.Unlock()
}

func csSensorLinkFrame(t *testing.T, fps uint32) ros2camera.Frame {
	t.Helper()
	return ros2camera.Frame{Data: encodeTestJPEG(t, 640, 480), Width: 640, Height: 480, Codec: ros2camera.CodecMJPEG, FrameRate: fps}
}

func csSensorLinkDevice(t *testing.T, h *csHarness) *agentpb.VideoDevice {
	t.Helper()
	devices, err := h.s.listCameras(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range devices {
		if dev.GetPath() == csSensorLinkPath {
			return dev
		}
	}
	t.Fatalf("%s is not listed among %v", csSensorLinkPath, devices)
	return nil
}

// The modes of a camera paired over SensorLink are what its capture source
// says it sends, in every format a JPEG webcam is shared in.
func TestShareDecision_ASensorLinkCamerasModesComeFromTheFramesItSends(t *testing.T) {
	h := newCSHarness(t, csC920())
	feed := csPairSensorLinkCamera(t, h)
	dev := csSensorLinkDevice(t, h)
	if dev.GetTransport() != agentpb.VideoTransport_VIDEO_TRANSPORT_UNKNOWN || dev.GetStableId() != csSensorLinkIdentity {
		t.Fatalf("listed as transport %v with stable ID %q", dev.GetTransport(), dev.GetStableId())
	}

	before := h.s.shareDecisionFor(context.Background(), dev, appconfig.CameraFormatNative)
	if before.Shared || !strings.Contains(before.Reason, "the camera has sent no frame since the agent started") {
		t.Fatalf("before its board has sent a frame: shared %v, reason %q", before.Shared, before.Reason)
	}

	feed.publish(csSensorLinkPath, csSensorLinkFrame(t, 15))
	h.mu.Lock()
	h.probed = nil
	h.mu.Unlock()
	decisions := h.s.shareDecisionsFor(dev, appconfig.CameraFormatNative, appconfig.CameraFormatH264, appconfig.CameraFormatPixels)
	for format, want := range map[string]sharedMode{
		appconfig.CameraFormatNative: {Width: 640, Height: 480, Fourcc: "MJPG", FPS: 15, Format: appconfig.CameraFormatNative, MaxFrameBytes: maxFrameBytes},
		appconfig.CameraFormatH264:   {Width: 640, Height: 480, Fourcc: "H264", FPS: 15, Format: appconfig.CameraFormatH264, MaxFrameBytes: maxFrameBytes},
		appconfig.CameraFormatPixels: {Width: 640, Height: 480, Fourcc: "I420", BytesPerLine: 640, FPS: 15, Format: appconfig.CameraFormatPixels},
	} {
		got := decisions[format]
		if format == appconfig.CameraFormatPixels {
			// The picture format is the derived layer's to choose; its size
			// and rate are the camera's.
			want.Fourcc, want.BytesPerLine = got.Mode.Fourcc, got.Mode.BytesPerLine
		}
		if !got.Shared || got.Mode != want {
			t.Errorf("format %s: shared %v at %+v (%s), want %+v", format, got.Shared, got.Mode, got.Reason, want)
		}
	}
	if got := decisions[appconfig.CameraFormatH264]; got.SoftwareEncoder != "x264enc" || got.PresetIgnored != "" {
		t.Errorf("an h264 node: software encoder %q, preset ignored %q; want x264enc at the preset stated, as for a JPEG webcam", got.SoftwareEncoder, got.PresetIgnored)
	}
	h.mu.Lock()
	probed := append([]string(nil), h.probed...)
	h.mu.Unlock()
	for _, path := range probed {
		if path == csSensorLinkPath {
			t.Errorf("the camera's loopback node was asked for its formats")
		}
	}
}

// The camera sends 640x480, and its node is asked for no size.
func TestShareDecision_ASensorLinkCamerasSizesAreTheOneItSends(t *testing.T) {
	h := newCSHarness(t, csC920())
	feed := csPairSensorLinkCamera(t, h)
	feed.publish(csSensorLinkPath, csSensorLinkFrame(t, 15))
	dev := csSensorLinkDevice(t, h)
	own, smaller, larger := appconfig.CameraSize{Width: 640, Height: 480}, appconfig.CameraSize{Width: 320, Height: 240}, appconfig.CameraSize{Width: 1280, Height: 720}

	// Pictures and H.264 the agent makes are scaled down from the size the
	// camera sends, by the layer that makes them.
	for _, format := range []string{appconfig.CameraFormatPixels, appconfig.CameraFormatH264} {
		d := h.s.shareDecisionSized(dev, format, smaller, sizesInUse{})
		if !d.Shared || d.Size != smaller || d.Capture != own || d.AskedSize != noSize || d.Mode.size() != smaller {
			t.Errorf("format %s at %s: shared %v, size %s from a capture at %s, node %s, asked %s (%s)",
				format, smaller, d.Shared, d.Size, d.Capture, d.Mode, d.AskedSize, d.AskedSizeWhyNot)
		}
	}
	// Its own frames come at one size, and no node is larger than they are.
	for name, tc := range map[string]struct {
		format string
		stated appconfig.CameraSize
		why    string
	}{
		"its own frames at a smaller size": {appconfig.CameraFormatNative, smaller, "sends 640x480 and no other size"},
		"pictures at a larger size":        {appconfig.CameraFormatPixels, larger, "the camera lists no JPEG at 1280x720, and none larger"},
	} {
		d := h.s.shareDecisionSized(dev, tc.format, tc.stated, sizesInUse{})
		if !d.Shared || d.Size != own || d.Capture != own || d.AskedSize != tc.stated || !strings.Contains(d.AskedSizeWhyNot, tc.why) {
			t.Errorf("%s: shared %v, size %s from a capture at %s, asked %s (%q); want the camera's own %s and the reason %q",
				name, d.Shared, d.Size, d.Capture, d.AskedSize, d.AskedSizeWhyNot, own, tc.why)
		}
	}
}

// A board that sends H.264 is read from its node, and is no more shared than
// it was.
func TestShareDecision_ASensorLinkCameraThatSendsH264IsNotShared(t *testing.T) {
	h := newCSHarness(t, csC920())
	feed := csPairSensorLinkCamera(t, h)
	feed.publish(csSensorLinkPath, ros2camera.Frame{Data: []byte{0, 0, 0, 1}, Width: 640, Height: 480, Codec: ros2camera.CodecH264})
	d := h.s.shareDecisionFor(context.Background(), csSensorLinkDevice(t, h), appconfig.CameraFormatNative)
	if d.Shared || d.Reason != "only USB cameras are shared in this release" {
		t.Fatalf("shared %v, reason %q", d.Shared, d.Reason)
	}
}

// Two apps each get a node of their own on one camera paired over SensorLink,
// with the settings of their own entitlement, covered over the camera's node
// in their own container, and both are filled from the one capture of it: the
// frames the feed hands on, each with the hub's number and the time it was
// taken.
func TestCreateCameraShares_TwoAppsShareASensorLinkCamera(t *testing.T) {
	h := newCSHarness(t)
	feed := csPairSensorLinkCamera(t, h)
	frame := csSensorLinkFrame(t, 15)
	feed.publish(csSensorLinkPath, frame)
	// The capture is the agent's own, as it starts one for any hub.
	h.s.encoderIdleGrace = time.Second
	h.s.startProducer = func(ctx context.Context, hub *deviceHub, path string, req *agentpb.StreamVideoRequest) {
		h.s.wg.Add(1)
		go h.s.runProducer(ctx, hub, path, req)
	}

	h.s.CreateCameraShares(context.Background(), "cv-a", "sh.wendy.cv-a", []appconfig.Entitlement{
		sfCameraEntitlement(appconfig.CameraFormatNative, appconfig.CameraStampFrame, csSensorLinkIdentity),
	})
	h.s.CreateCameraShares(context.Background(), "cv-b", "sh.wendy.cv-b", []appconfig.Entitlement{
		sfCameraEntitlement(appconfig.CameraFormatNative, appconfig.CameraStampTime, csSensorLinkPath),
	})
	native := sharedMode{Width: 640, Height: 480, Fourcc: "MJPG", FPS: 15, Format: appconfig.CameraFormatNative, MaxFrameBytes: maxFrameBytes}
	nodes := map[string]*csNode{}
	for id, stamp := range map[string]string{"cv-a": appconfig.CameraStampFrame, "cv-b": appconfig.CameraStampTime} {
		records := h.records(id)
		if len(records) != 1 {
			t.Fatalf("%s has %d shares, want one of the camera; logs: %v", id, len(records), h.logs.All())
		}
		r := records[0]
		want := camera.Identity{Device: csSensorLinkIdentity, Index: "0", Name: csSensorLinkIdentity}
		if r.mode != native || r.stamp != stamp || r.cameraPath != csSensorLinkPath || r.camera != want {
			t.Fatalf("%s: record holds %s of %s, the camera %+v; want %s of %s, named by its source and channel",
				id, describeShareNode(r.mode, r.stamp), r.cameraPath, r.camera, describeShareNode(native, stamp), csSensorLinkPath)
		}
		nodes[id] = r.io.(*csNode)
	}
	if nodes["cv-a"].path == nodes["cv-b"].path {
		t.Fatalf("both apps were given %s", nodes["cv-a"].path)
	}
	for id, pid := range map[string]uint32{"cv-a": 4242, "cv-b": 4343} {
		if errs := h.s.CoverCameraShares(context.Background(), id, pid); len(errs) != 0 {
			t.Fatalf("%s: covering the camera in its container: %v", id, errs)
		}
	}
	covered := map[uint32]csCover{}
	for _, c := range h.coverList() {
		covered[c.pid] = c
	}
	for id, pid := range map[string]uint32{"cv-a": 4242, "cv-b": 4343} {
		if c := covered[pid]; c.src != nodes[id].path || c.dst != csSensorLinkPath {
			t.Errorf("%s: %s was put over %s in its container, want its node %s over %s", id, c.src, c.dst, nodes[id].path, csSensorLinkPath)
		}
	}

	// Both apps read. The camera's board keeps sending, and the agent places
	// each frame a second before it arrived.
	taken := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan struct{})
	defer func() { cancel(); <-sent }()
	writer := feed.WrapWriters(func(string) ros2camera.CameraWriter { return &recordingCameraWriter{} })(csSensorLinkPath)
	go func() {
		defer close(sent)
		for n := uint32(1); ctx.Err() == nil; n++ {
			f := frame
			f.Captured, f.SourceTimed, f.Sequence, f.Sequenced = time.Now().Add(-time.Second), true, n, true
			select {
			case taken <- f.Captured:
			default:
			}
			_ = writer.WriteFrame(f)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	nodes["cv-a"].send(t, 1)
	nodes["cv-b"].send(t, 1)
	first := <-taken

	byNumber := nodes["cv-a"].next(t)
	if byNumber.kind != "frame" || byNumber.size != len(frame.Data) || !byNumber.stamp.holdsSampleID || byNumber.stamp.sampleID == 0 {
		t.Fatalf("the node stamped by frame number got %+v, want the camera's %d-byte frame with the hub's number", byNumber, len(frame.Data))
	}
	if again := nodes["cv-a"].next(t); again.stamp.sampleID <= byNumber.stamp.sampleID {
		t.Errorf("frame %d was followed by frame %d on the node", byNumber.stamp.sampleID, again.stamp.sampleID)
	}
	byTime := nodes["cv-b"].next(t)
	if byTime.kind != "frame" || byTime.size != len(frame.Data) || byTime.stamp.holdsSampleID {
		t.Fatalf("the node stamped by capture time got %+v, want the camera's %d-byte frame with its capture time", byTime, len(frame.Data))
	}
	// On the monotonic clock, the frame was taken a second before it was
	// sent, not when it reached the node.
	age := time.Duration(monotonicNs() - byTime.stamp.captureMonoNs)
	if sinceFirst := time.Since(first); age < time.Second || age > sinceFirst+100*time.Millisecond {
		t.Errorf("the node's frame is stamped %s ago, want the second before it arrived that it was taken, and no more than %s", age, sinceFirst)
	}
	if hub := currentHub(h.s, csSensorLinkPath); hub == nil {
		t.Fatal("no capture of the camera runs")
	} else {
		hub.mu.Lock()
		subscribers := len(hub.subs)
		hub.mu.Unlock()
		if subscribers != 2 {
			t.Errorf("the capture has %d subscribers, want the two nodes on one capture", subscribers)
		}
	}
	if got, want := h.reportOf(csSensorLinkPath)["share_state"], "cv-a [format native, stamp frame] (reading), cv-b [format native, stamp time] (reading)"; got != want {
		t.Errorf("share_state = %q, want %q", got, want)
	}
}

// A share of a camera paired over SensorLink follows it to the node its
// source is given when it connects again, as a share of a webcam follows the
// webcam to another port.
func TestSensorLinkShare_FollowsTheCameraToAnotherNode(t *testing.T) {
	h := newCSHarness(t)
	feed := csPairSensorLinkCamera(t, h)
	feed.publish(csSensorLinkPath, csSensorLinkFrame(t, 15))
	h.s.CreateCameraShares(context.Background(), "cv-a", "sh.wendy.cv-a", []appconfig.Entitlement{sfCameraEntitlement("", "")})
	records := h.records("cv-a")
	if len(records) != 1 {
		t.Fatalf("cv-a has %d shares; logs: %v", len(records), h.logs.All())
	}
	if path, ok, _ := h.s.resolveSharePath(records[0]); !ok || path != csSensorLinkPath {
		t.Fatalf("the share resolves to %q (found %v), want %s", path, ok, csSensorLinkPath)
	}

	// Its source is gone: nothing is mounted.
	csMountSensorLinkCameras(h, nil)
	if path, ok, _ := h.s.resolveSharePath(records[0]); ok {
		t.Fatalf("with its source gone the share resolves to %q", path)
	}
	// Another source's camera at the old node is not it.
	csMountSensorLinkCameras(h, map[uint32]string{96: "sensorlink:asset-9:1"})
	if path, ok, _ := h.s.resolveSharePath(records[0]); ok {
		t.Fatalf("another source's camera at its old node is taken for it: the share resolves to %q", path)
	}
	// It comes back at another node beside that one.
	csMountSensorLinkCameras(h, map[uint32]string{96: "sensorlink:asset-9:1", 97: csSensorLinkIdentity})
	if path, ok, _ := h.s.resolveSharePath(records[0]); !ok || path != "/dev/video97" {
		t.Fatalf("the share resolves to %q (found %v), want its camera's new node /dev/video97", path, ok)
	}
}
