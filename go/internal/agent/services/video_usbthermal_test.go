package services

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/data/thermal"
	"github.com/wendylabsinc/wendy/go/internal/agent/usbthermal"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	utStableID = "by-path:usb-1-2.3-thermal"
	utPath     = "/dev/video88"
	utSource   = "v4l2:" + utPath
)

func utListing() usbthermal.Listing {
	return usbthermal.Listing{
		ID: usbthermal.IDBandStart, StableID: utStableID, Name: "TC001 Max (thermal)", Model: "TC001 Max",
		Serial: "YFDVS000000000001", Port: "1-2.3", Layout: usbthermal.Layout{Width: 256, Height: 192},
	}
}

// fakeUSBThermal stands in for usbthermal.Manager: the cameras a test plugs
// in, and the frames it pushes to whoever is subscribed.
type fakeUSBThermal struct {
	raw  chan usbthermal.RawFrame
	pics chan usbthermal.Frame

	mu                  sync.Mutex
	listed              []usbthermal.Listing
	lastErr             error
	rawSubs, pictureSub int
	closed              bool
}

func newFakeUSBThermal(listed ...usbthermal.Listing) *fakeUSBThermal {
	return &fakeUSBThermal{listed: listed, raw: make(chan usbthermal.RawFrame), pics: make(chan usbthermal.Frame)}
}

func (f *fakeUSBThermal) List() []usbthermal.Listing {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]usbthermal.Listing(nil), f.listed...)
}

func (f *fakeUSBThermal) plug(listed ...usbthermal.Listing) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = listed
}

func (f *fakeUSBThermal) attached(stableID string) bool {
	for _, l := range f.List() {
		if l.StableID == stableID {
			return true
		}
	}
	return false
}

func subscribeFake[T any](ctx context.Context, f *fakeUSBThermal, stableID string, from chan T, count *int) (<-chan T, error) {
	if !f.attached(stableID) {
		return nil, errors.New("no such camera")
	}
	out := make(chan T, 2)
	f.mu.Lock()
	*count++
	f.mu.Unlock()
	go func() {
		defer func() {
			f.mu.Lock()
			*count--
			f.mu.Unlock()
			close(out)
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-from:
				select {
				case out <- frame:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func (f *fakeUSBThermal) SubscribePictures(ctx context.Context, stableID string) (<-chan usbthermal.Frame, error) {
	return subscribeFake(ctx, f, stableID, f.pics, &f.pictureSub)
}

func (f *fakeUSBThermal) SubscribeRaw(ctx context.Context, stableID string) (<-chan usbthermal.RawFrame, error) {
	return subscribeFake(ctx, f, stableID, f.raw, &f.rawSubs)
}

func (f *fakeUSBThermal) LastError(string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastErr
}

func (f *fakeUSBThermal) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakeUSBThermal) pictureSubscriptions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pictureSub
}

func (f *fakeUSBThermal) rawSubscriptions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rawSubs
}

// utPicture is the picture half of a thermal frame as the driver hands it on:
// YUY2 with neutral chroma, here a horizontal ramp of grey.
func utPicture(sequence uint16, taken time.Time) usbthermal.Frame {
	const width, height = 256, 192
	data := make([]byte, width*height*2)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			data[(y*width+x)*2], data[(y*width+x)*2+1] = byte(x), 0x80
		}
	}
	return usbthermal.Frame{Data: data, Width: width, Height: height, Format: usbthermal.FormatYUY2, Sequence: sequence, Timestamp: taken}
}

func utService(t *testing.T, driver usbThermalDriver) (*VideoService, context.Context) {
	t.Helper()
	fakeGStreamer(t, 0, derivedLayerElements...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	svc.globDevices = func() ([]string, error) { return nil, nil }
	svc.SetUSBThermalDriver(driver)
	t.Cleanup(func() {
		svc.Shutdown()
		cancel()
	})
	return svc, ctx
}

func utListed(t *testing.T, svc *VideoService) *agentpb.VideoDevice {
	t.Helper()
	devices, err := svc.listCameras(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range devices {
		if dev.GetStableId() == utStableID {
			return dev
		}
	}
	return nil
}

// The camera is listed as a camera like any other, for viewers, for campaigns
// and for the share policy, while it is plugged in, and listing opens nothing.
func TestUSBThermalCameraIsListedAsACameraWhileAttached(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	svc, ctx := utService(t, driver)

	dev := utListed(t, svc)
	if dev == nil {
		t.Fatal("the attached camera is not listed")
	}
	if dev.GetId() != 88 || dev.GetPath() != utPath || dev.GetName() != "TC001 Max (thermal)" || dev.GetModel() != "TC001 Max" ||
		dev.GetTransport() != agentpb.VideoTransport_VIDEO_TRANSPORT_USB || dev.GetDriver() != "usbfs" || !dev.GetOnline() {
		t.Fatalf("listed as %+v", dev)
	}
	// Its temperatures are a sensor, so nothing calls it a thermal camera: not
	// the listing, and not a client that goes by the name.
	if dev.GetThermal() != nil || thermal.CameraProfile(dev) != nil {
		t.Fatalf("listed as a thermal camera: %+v, %+v", dev.GetThermal(), thermal.CameraProfile(dev))
	}
	if id, err := svc.streamDeviceID(&agentpb.StreamVideoRequest{StableId: utStableID}); err != nil || id != 88 {
		t.Fatalf("its stable ID resolves to %d, %v", id, err)
	}
	source, ok := sourceByID(newCameraDataAdapter(svc).Discover(ctx), utSource)
	if !ok || source.Kind != "camera" || !source.Healthy || source.Name != "TC001 Max (thermal)" {
		t.Fatalf("campaign source = %+v, listed %v", source, ok)
	}
	if n := driver.pictureSubscriptions() + driver.rawSubscriptions(); n != 0 {
		t.Fatalf("listing the camera opened it: %d subscriptions", n)
	}

	driver.plug()
	if utListed(t, svc) != nil {
		t.Fatal("an unplugged camera is still listed")
	}
	if _, ok := sourceByID(newCameraDataAdapter(svc).Discover(ctx), utSource); ok {
		t.Fatal("an unplugged camera is still a campaign source")
	}
	if _, err := svc.streamDeviceID(&agentpb.StreamVideoRequest{StableId: utStableID}); status.Code(err) != codes.NotFound {
		t.Fatalf("the stable ID of an unplugged camera resolves: %v", err)
	}
	// Its number names nothing now: a viewer is told so at once.
	viewer := &utViewer{ctx: ctx, frames: make(chan *agentpb.VideoFrame, 1)}
	if err := svc.StreamVideo(&agentpb.StreamVideoRequest{DeviceId: 88}, viewer); status.Code(err) != codes.NotFound {
		t.Fatalf("viewing an unplugged camera = %v, want NotFound", err)
	}
}

// Its pictures reach a hub subscriber as the camera's own frames, each with
// the time the driver took it at and the camera's own frame number, and the
// camera runs only while its hub has a subscriber.
func TestUSBThermalPicturesReachAHubWithTheirCaptureTimeAndNumber(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	svc, ctx := utService(t, driver)

	hub, id, frames, err := svc.joinHubKind(ctx, utPath, &agentpb.StreamVideoRequest{DeviceId: 88}, nativeFrames, noPreset)
	if err != nil {
		t.Fatalf("joining the camera's hub: %v", err)
	}
	waitUntil(t, "the hub's capture to subscribe to the camera's pictures", func() bool { return driver.pictureSubscriptions() == 1 })
	if driver.rawSubscriptions() != 0 {
		t.Fatal("a viewer of the picture made the agent read the temperatures")
	}

	// The camera counts frames in 16 bits; the hub's numbers go on past it.
	taken := time.Now().Add(-40 * time.Millisecond)
	driver.pics <- utPicture(65535, taken)
	first := waitForFrame(t, frames, "the camera's first picture")
	if first.codec != videoCodecMJPEG || !first.native || !first.auAligned || first.sampleID == 0 || !first.sequenceValid || first.sequence != 65535 {
		t.Fatalf("frame codec=%d native=%v whole=%v sample=%d number=%d/%v", int32(first.codec), first.native, first.auAligned, first.sampleID, first.sequence, first.sequenceValid)
	}
	if first.tsNs != uint64(taken.UnixNano()) || first.nativeClock != producedFrameClock || !capturedOnMonotonicClock(first.nativeClock) {
		t.Fatalf("frame timed %d on %s, want the driver's %d on %s", first.tsNs, first.nativeClock, taken.UnixNano(), producedFrameClock)
	}
	if behind := time.Duration(monotonicNs() - first.nativeNs); behind < 40*time.Millisecond || behind > 10*time.Second {
		t.Fatalf("a frame taken 40 ms ago is %s behind the monotonic clock", behind)
	}
	picture, err := jpeg.Decode(bytes.NewReader(first.data))
	if err != nil {
		t.Fatalf("the frame is not a JPEG picture: %v", err)
	}
	if size := picture.Bounds().Size(); size != (image.Point{X: 256, Y: 192}) {
		t.Fatalf("picture is %v, want the camera's 256x192", size)
	}
	for _, x := range []int{8, 128, 248} {
		r, g, b, _ := picture.At(x, 96).RGBA()
		if grey := int(r >> 8); grey < x-6 || grey > x+6 || r != g || g != b {
			t.Fatalf("pixel %d of the ramp is (%d, %d, %d), want grey %d", x, r>>8, g>>8, b>>8, x)
		}
	}

	// One frame was lost between the camera and the agent: the numbers show it.
	driver.pics <- utPicture(1, taken.Add(72*time.Millisecond))
	second := waitForFrame(t, frames, "a later picture")
	if second.sequence != 65537 || time.Duration(second.nativeNs-first.nativeNs) != 72*time.Millisecond {
		t.Fatalf("the frame two after 65535 is numbered %d, %s after it", second.sequence, time.Duration(second.nativeNs-first.nativeNs))
	}

	hub.unsubscribe(id)
	waitUntil(t, "the camera to be left idle once nothing reads its hub", func() bool { return driver.pictureSubscriptions() == 0 })
}

// What a request can ask of the camera is its one size at its own rate, as
// encoded video or its own frames. Its temperatures are not its raw frames.
func TestUSBThermalCameraRefusesWhatItDoesNotSend(t *testing.T) {
	driver := newFakeUSBThermal(utListing())
	svc, _ := utService(t, driver)
	for name, req := range map[string]*agentpb.StreamVideoRequest{
		"raw frames":   {Codec: agentpb.VideoCodec_VIDEO_CODEC_RAW},
		"another size": {Width: 640, Height: 480},
		"a frame rate": {Framerate: 30},
	} {
		if _, declined, native := svc.ownFramesFor(utPath, req); declined == "" || !native {
			t.Errorf("%s: declined %q, native %v", name, declined, native)
		}
	}
	own, declined, native := svc.ownFramesFor(utPath, &agentpb.StreamVideoRequest{Width: 256, Height: 192})
	if declined != "" || !native || own != (ownFrames{codec: videoCodecMJPEG, width: 256, height: 192}) {
		t.Fatalf("at its own size: %+v, declined %q, native %v", own, declined, native)
	}
	if n := driver.pictureSubscriptions(); n != 0 {
		t.Fatalf("asking what the camera sends opened it: %d subscriptions", n)
	}
}

// A capture of a camera that stays silent ends with the driver's reason, and
// one whose camera is unplugged ends when its pictures stop.
func TestUSBThermalCaptureEndsWhenTheCameraDeliversNothing(t *testing.T) {
	firstFrame, stall := usbThermalFirstFrameTimeout, usbThermalStallTimeout
	usbThermalFirstFrameTimeout, usbThermalStallTimeout = 150*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { usbThermalFirstFrameTimeout, usbThermalStallTimeout = firstFrame, stall })

	driver := newFakeUSBThermal(utListing())
	driver.lastErr = errors.New("TC001 Max at /dev/bus/usb/001/015 is held by another process")
	svc, ctx := utService(t, driver)
	ended := func(hub *deviceHub, frames chan *videoFrame) error {
		t.Helper()
		select {
		case _, open := <-frames:
			if open {
				t.Fatal("a frame arrived from a silent camera")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the capture of a silent camera did not end")
		}
		<-hub.done
		return hub.terminalErr()
	}

	hub, _, frames, err := svc.joinHubKind(ctx, utPath, &agentpb.StreamVideoRequest{}, nativeFrames, noPreset)
	if err != nil {
		t.Fatal(err)
	}
	if err := ended(hub, frames); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "held by another process") {
		t.Fatalf("capture ended with %v, want the driver's reason", err)
	}

	waitUntil(t, "the first capture's subscription to end", func() bool { return driver.pictureSubscriptions() == 0 })
	driver.mu.Lock()
	driver.lastErr = nil
	driver.mu.Unlock()
	hub, _, frames, err = svc.joinHubKind(ctx, utPath, &agentpb.StreamVideoRequest{}, nativeFrames, noPreset)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the second capture to subscribe", func() bool { return driver.pictureSubscriptions() == 1 })
	driver.pics <- utPicture(7, time.Now())
	waitForFrame(t, frames, "a picture before the camera is unplugged")
	driver.plug()
	if err := ended(hub, frames); status.Code(err) != codes.Unavailable {
		t.Fatalf("capture of an unplugged camera ended with %v", err)
	}
	waitUntil(t, "the unplugged camera's subscription to end", func() bool { return driver.pictureSubscriptions() == 0 })
}

// The share policy decides this camera as it decides any other, from what
// its capture source says: its frames are there for a node, and there is no
// node of its own in /dev for an app's node to stand at.
func TestUSBThermalCameraIsDecidedByTheOrdinaryShareDecision(t *testing.T) {
	h := newCSHarness(t, csC920())
	sfCanDeriveFrames(h.s)
	driver := newFakeUSBThermal(utListing())
	h.s.SetUSBThermalDriver(driver)
	dev := utListed(t, h.s)
	if dev == nil {
		t.Fatal("the camera is not listed beside the webcam")
	}

	own, declined, native := h.s.ownFramesAtDefaults(utPath)
	if declined != "" || !native || own != (ownFrames{codec: videoCodecMJPEG, width: 256, height: 192}) {
		t.Fatalf("what its capture has for a node: %+v, declined %q, native %v", own, declined, native)
	}
	if pictures, whyNot := h.s.decodedPictures(utPath, own); pictures == nil || pictures.GetWidth() != 256 || pictures.GetHeight() != 192 {
		t.Fatalf("pictures for a node: %+v (%s)", pictures, whyNot)
	}
	decisions := h.s.shareDecisionsFor(dev, appconfig.CameraFormats...)
	for _, format := range appconfig.CameraFormats {
		if got := decisions[format]; got.Shared || got.Reason != usbThermalNoNode {
			t.Errorf("format %s: shared %v, reason %q", format, got.Shared, got.Reason)
		}
	}
	// The report the hardware listing shows says the same, and the webcam
	// beside it is shared as before.
	report := h.s.CameraShareReport(context.Background())
	if got := report[utPath]["share_unavailable"]; got != usbThermalNoNode {
		t.Fatalf("report of the camera = %v", report[utPath])
	}
	if webcam := report["/dev/"+csC920().base]; webcam["share_unavailable"] != "" || webcam["share_mode"] == "" {
		t.Fatalf("the webcam beside it is no longer shared: %v", webcam)
	}
	if n := driver.pictureSubscriptions(); n != 0 {
		t.Fatalf("deciding opened the camera: %d subscriptions", n)
	}
}

// utViewer is a StreamVideo client that keeps the frames it is sent.
type utViewer struct {
	grpc.ServerStreamingServer[agentpb.VideoFrame]
	ctx    context.Context
	frames chan *agentpb.VideoFrame
}

func (v *utViewer) Context() context.Context { return v.ctx }

func (v *utViewer) Send(frame *agentpb.VideoFrame) error {
	select {
	case v.frames <- frame:
	default:
	}
	return v.ctx.Err()
}

// With GStreamer installed, a viewer and a campaign read the camera through
// the paths every camera's take: StreamVideo by its stable ID, and the camera
// adapter by its source, each joining the one hub.
func TestUSBThermalCameraIsViewedAndRecordedLikeAnyCamera(t *testing.T) {
	if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
		t.Skip("GStreamer is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()
	svc.globDevices = func() ([]string, error) { return nil, nil }
	if _, err := svc.derivedLayerFor(nil, videoCodecMJPEG, "", 256, 192, 0); err != nil {
		t.Skipf("this GStreamer cannot derive H.264 from JPEG: %v", err)
	}
	driver := newFakeUSBThermal(utListing())
	svc.SetUSBThermalDriver(driver)
	go func() {
		for sequence := uint16(100); ctx.Err() == nil; sequence++ {
			select {
			case driver.pics <- utPicture(sequence, time.Now()):
			case <-ctx.Done():
			}
			time.Sleep(40 * time.Millisecond)
		}
	}()

	viewing, stopViewing := context.WithCancel(ctx)
	stream := &utViewer{ctx: viewing, frames: make(chan *agentpb.VideoFrame, 8)}
	viewed := make(chan error, 1)
	go func() { viewed <- svc.StreamVideo(&agentpb.StreamVideoRequest{StableId: utStableID}, stream) }()
	select {
	case frame := <-stream.frames:
		if frame.GetCodec() != agentpb.VideoCodec_VIDEO_CODEC_H264 || len(frame.GetData()) == 0 {
			t.Fatalf("a viewer got codec %v, %d bytes", frame.GetCodec(), len(frame.GetData()))
		}
	case err := <-viewed:
		t.Fatalf("the view ended before a frame: %v", err)
	case <-ctx.Done():
		t.Fatal("no frame reached the viewer")
	}

	// The campaign joins the viewer's hub and stores the camera's own frames.
	adapter := &cameraDataAdapter{video: svc, monotonicMapping: steadyMonotonicMapping()}
	source, listed := sourceByID(adapter.Discover(ctx), utSource)
	if !listed {
		t.Fatal("the camera is not a campaign source")
	}
	source.Capture = &data.SourceCapture{Store: data.CaptureStoreFrames}
	episode := t.TempDir()
	capture, err := adapter.Start(ctx, data.CaptureSession{ID: "episode-test", Directory: episode}, []data.Source{source})
	if err != nil || capture == nil {
		t.Fatalf("Start = %v, %v", capture, err)
	}
	if n := driver.pictureSubscriptions(); n != 1 {
		t.Fatalf("a viewer and a recording hold %d subscriptions to the camera, want the hub's one", n)
	}
	recording := stopRecording(t, capture, filepath.Join(episode, "cameras", safeCaptureName(utSource)), 3)
	records := recording.recordsOf(t, "VIDEO_CODEC_MJPEG")
	if len(records) < 3 || recording.result.Count == 0 {
		t.Fatalf("%d of the camera's own frames indexed, count %d (%s)", len(records), recording.result.Count, recording.result.SourceDetail)
	}
	for i, record := range records {
		if record.Sequence == nil || *record.Sequence < 100 || record.NativeClockDomain != producedFrameClock {
			t.Fatalf("record %d: number %v on %s", i, record.Sequence, record.NativeClockDomain)
		}
		if i > 0 && *record.Sequence <= *records[i-1].Sequence {
			t.Fatalf("records %d and %d are numbered %d and %d", i-1, i, *records[i-1].Sequence, *record.Sequence)
		}
	}

	stopViewing()
	if err := <-viewed; err != nil && !errors.Is(err, context.Canceled) && status.Code(err) != codes.Canceled {
		t.Fatalf("the view ended with %v", err)
	}
	waitUntil(t, "the camera to be left idle", func() bool { return driver.pictureSubscriptions() == 0 })
}
