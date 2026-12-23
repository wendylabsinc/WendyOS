//go:build linux && regression_camera_fixture

package services

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sys/unix"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ipcam"
	"github.com/wendylabsinc/wendy/go/internal/agent/mcusource"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink/sim"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

// Two apps each read a node of their own on one camera paired over SensorLink,
// the whole way through real kernel nodes. The SensorLink simulator stands in
// for the board, and from its TCP stream on everything is the production path:
// the sensor supervisor and the node it mounts in the MCU band, the frame
// feed, the hub's SensorLink source, the share policy, the share nodes and
// their pumps. It proves what the unit tests, whose node I/O is a stub, cannot:
// that the camera is listed and shared as the loopback node it really is, and
// that two raw V4L2 readers stream from their nodes at once.
//
// The board sends flat gray JPEG frames, each of its own shade, numbered and
// stamped on a clock of its own. A subscriber of the hub that opens no node
// says which frame the hub gave which number.
func TestCameraShareTwoAppsReadASensorLinkCamera(t *testing.T) {
	requireShareCaptureFixture(t)
	jpegs := derivedTestJPEGs(t)
	sentAs := map[string]int{}
	for i, jpeg := range jpegs {
		if _, twice := sentAs[string(jpeg)]; twice {
			t.Fatalf("the board's frames: frame %d is the same bytes as an earlier one, so a buffer cannot be told to hold either", i)
		}
		sentAs[string(jpeg)] = i
	}
	const nativeApp, pixelsApp = "ci-app-native-frame", "ci-app-pixels-time"
	cells := []shareCell{
		{nativeApp, appconfig.CameraFormatNative, appconfig.CameraStampFrame,
			[]appconfig.Entitlement{sfCameraEntitlement(appconfig.CameraFormatNative, appconfig.CameraStampFrame)}},
		{pixelsApp, appconfig.CameraFormatPixels, appconfig.CameraStampTime,
			[]appconfig.Entitlement{sfCameraEntitlement(appconfig.CameraFormatPixels, "")}},
	}
	fx, identity := startSensorLinkShareFixture(t, jpegs, shareCellIDs(cells)...)

	devices, err := fx.svc.listCameras(fx.ctx)
	if err != nil {
		t.Fatalf("listing cameras: %v", err)
	}
	var listed *agentpb.VideoDevice
	for _, dev := range devices {
		if dev.GetPath() == fx.path {
			listed = dev
		}
	}
	if listed == nil || listed.GetStableId() != identity || !listed.GetOnline() {
		t.Fatalf("the camera at %s is not listed as %s: listed %v among %v", fx.path, identity, listed, devices)
	}
	t.Logf("listed the SensorLink camera %q at %s as %s, transport %v", listed.GetName(), fx.path, listed.GetStableId(), listed.GetTransport())

	readers := createShareCells(t, fx, cells, map[string]uint32{
		appconfig.CameraFormatNative: v4l2PixFmtMJPEG,
		appconfig.CameraFormatPixels: v4l2PixFmtYUYV,
	})
	// The capture starts with the first reader, so its hub is joined once it
	// is there.
	hubSaw := &derivedFramesSeen{}
	joined := make(chan error, 1)
	go func() {
		for fx.ctx.Err() == nil {
			if _, _, ch, _, _, _, ok, err := fx.svc.subscribeExistingHub(fx.path, nativeFrames, noPreset); err != nil || ok {
				if err == nil {
					go hubSaw.collect(ch)
				}
				joined <- err
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		joined <- fx.ctx.Err()
	}()
	const wantFrames = 20
	read := readShareCells(t, fx, cells, readers, wantFrames)
	if err := <-joined; err != nil {
		t.Fatalf("joining the camera's hub for its own frames: %v", err)
	}
	checkShareCellStamps(t, fx, cells, read)

	hubSaw.mu.Lock()
	captured := slices.Clone(hubSaw.frames)
	hubSaw.mu.Unlock()
	if len(captured) < wantFrames {
		t.Fatalf("the hub handed on %d frames of the camera while its nodes were read, want at least %d", len(captured), wantFrames)
	}
	bySample := map[uint64]*videoFrame{}
	for i, frame := range captured {
		if frame.codec != videoCodecMJPEG || !frame.native || frame.sampleID == 0 || (i > 0 && frame.sampleID <= captured[i-1].sampleID) {
			t.Fatalf("hub frame %d: codec %v, native %v, frame number %d after %d; want the camera's own JPEG frames, numbered in order",
				i, frame.codec, frame.native, frame.sampleID, captured[max(i, 1)-1].sampleID)
		}
		if !frame.sequenceValid || !bytes.Equal(frame.data, jpegs[int(frame.sequence)%len(jpegs)]) {
			t.Fatalf("hub frame %d (frame number %d): its board's number is %d (carried: %v), and it is not the JPEG the board sent under that number",
				i, frame.sampleID, frame.sequence, frame.sequenceValid)
		}
		if frame.nativeClock != producedFrameClock {
			t.Fatalf("hub frame %d (frame number %d) is timed on %q, want %q: the time its board stamped it with, placed on this device's clock",
				i, frame.sampleID, frame.nativeClock, producedFrameClock)
		}
		bySample[frame.sampleID] = frame
	}
	first, last := captured[0], captured[len(captured)-1]
	t.Logf("the hub captured %d frames from the feed, numbered %d to %d: each is the JPEG its board sent under the number it carries (%d to %d), timed by its board's stamp",
		len(captured), first.sampleID, last.sampleID, first.sequence, last.sequence)

	// The node of the camera's own frames: under each frame number, the frame
	// the hub gave that number. A frame from before the hub was joined, or
	// after its frames were copied above, has no hub frame to be held to; that
	// its number is one the capture minted, checkShareCellStamps has checked.
	own := read[nativeApp]
	ownHeld := map[uint64]bool{}
	for i, frame := range own.frames {
		sentFrame, sent := sentAs[string(frame)]
		if !sent {
			t.Fatalf("%s: frame %d (%d bytes) is not, byte for byte, one of the %d JPEG frames the board sends", nativeApp, i, len(frame), len(jpegs))
		}
		sampleID := uint64(own.stamps[i] / 1000)
		source, seen := bySample[sampleID]
		if !seen {
			continue
		}
		if !bytes.Equal(frame, source.data) {
			t.Fatalf("%s: frame %d is stamped with frame number %d but holds the board's frame %d of %d; the hub gave that number to the board's frame %d",
				nativeApp, i, sampleID, sentFrame, len(jpegs), int(source.sequence)%len(jpegs))
		}
		ownHeld[sampleID] = true
	}
	if len(ownHeld) < wantFrames/2 {
		t.Fatalf("%s: %d of its %d frames could be held to the hub's frame of their number, want at least %d; its stamps: %v", nativeApp, len(ownHeld), len(own.frames), wantFrames/2, own.stamps)
	}
	t.Logf("%s: %d of %d JPEG frames are, byte for byte, the frame the hub gave the frame number they are stamped with", nativeApp, len(ownHeld), len(own.frames))

	// The node of pictures: each is the size the board sends and shows the
	// frame taken at its stamp. The pump moves a frame's time to
	// CLOCK_MONOTONIC as it writes it, so the two agree to well within the
	// 67 ms between frames and no closer. A picture stamped with no captured
	// frame's time counts against the number that must be.
	const (
		frameBytes  = pixelsFixtureWidth * pixelsFixtureHeight * 2
		sameInstant = 10 * time.Millisecond
	)
	toMonotonic := monotonicNs() - time.Now().UnixNano()
	pictures := read[pixelsApp]
	var gray decodedGray
	shown, together := 0, 0
	for i, picture := range pictures.frames {
		if len(picture) != frameBytes {
			t.Fatalf("%s: frame %d is %d bytes, want a %dx%d YUYV picture of %d, the size the board sends", pixelsApp, i, len(picture), pixelsFixtureWidth, pixelsFixtureHeight, frameBytes)
		}
		stamp := pictures.stamps[i]
		at := func(frame *videoFrame) time.Duration {
			return time.Duration(int64(frame.tsNs) + toMonotonic - stamp).Abs()
		}
		source := slices.MinFunc(captured, func(a, b *videoFrame) int { return cmp.Compare(at(a), at(b)) })
		if at(source) > sameInstant {
			continue
		}
		shade := derivedTestShade(uint64(sentAs[string(source.data)]))
		if luma := yuyvMeanLuma(picture); !gray.shows(luma, shade) {
			t.Fatalf("%s: frame %d is stamped with the time of the hub's frame number %d but shows luma %d; that frame is gray level %d, which decodes to %s",
				pixelsApp, i, source.sampleID, luma, shade, gray.lumasOf(shade))
		}
		shown++
		if ownHeld[source.sampleID] {
			together++
		}
	}
	if shown < wantFrames/2 {
		t.Fatalf("%s: %d of its %d pictures could be held to the hub's frame taken at their stamp, want at least %d; its stamps: %v; the hub's frames were taken, on that clock, from %d to %d",
			pixelsApp, shown, len(pictures.frames), wantFrames/2, pictures.stamps, int64(first.tsNs)+toMonotonic, int64(last.tsNs)+toMonotonic)
	}
	t.Logf("%s: %d of %d pictures are %dx%d YUYV and show the frame the hub captured at their stamp", pixelsApp, shown, len(pictures.frames), pixelsFixtureWidth, pixelsFixtureHeight)

	// Read at once: the two readers took the same captured frames, each off
	// its own node.
	if together < wantFrames/2 {
		t.Fatalf("%d captured frames were read off both nodes, want at least %d: the two readers did not stream at the same time", together, wantFrames/2)
	}
	t.Logf("both apps streamed at once, each from its own node: %d captured frames were read off both %s and %s",
		together, readers[nativeApp].path, readers[pixelsApp].path)
}

type sensorLinkFixtureDialer struct{}

func (sensorLinkFixtureDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// startSensorLinkShareFixture is startShareFixture for a camera paired over
// SensorLink: the simulator sends frames in turn at pixelsFixtureFPS, and the
// service is wired to the sensor supervisor as the agent wires it, with a
// loopback manager, registry and state file of its own. Nothing of the
// camera's is made up: the supervisor mounts its node, the first of the MCU
// band, and how it is classified and identified is the production code's to
// say. The device list holds only that node.
//
// WENDY_TEST_LITE_CAMERA_LABEL names the pairing, so that a caller can remove
// by its label a node this process was stopped before it could remove.
func startSensorLinkShareFixture(t *testing.T, frames [][]byte, containers ...string) (fx *shareCaptureFixture, identity string) {
	t.Helper()
	fx = &shareCaptureFixture{containers: containers}
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	t.Cleanup(func() {
		if t.Failed() {
			for _, entry := range logs.All() {
				t.Logf("agent log: %s %s %v", entry.Level, entry.Message, entry.ContextMap())
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)

	path := shareNodePath(ipcam.MCUBandStart)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the fixture's board is mounted at the first node of the SensorLink band, and %s is taken: %v", path, err)
	}
	prevStatePath := cameraSharesPath
	statePath := filepath.Join(t.TempDir(), "camera-shares.json")
	cameraSharesPath = statePath
	t.Cleanup(func() { cameraSharesPath = prevStatePath })
	store := t.TempDir()
	loopback := ipcam.NewLoopback(ctx, logger, ipcam.NewRegistry(filepath.Join(store, "ipcams.json")),
		ipcam.NewCredentialStore(filepath.Join(store, "ipcam-credentials.json")), nil)
	feed := NewSensorFrameFeed()
	supervisor := mcusource.NewSupervisor(logger, loopback,
		func(_ mcusource.SensorPairing, addr string) (mcusource.SensorTransport, error) {
			return mcusource.NewTCPTransport(sensorLinkFixtureDialer{}, addr), nil
		}, feed.WrapWriters(ros2camera.NewFrameWriter), nil)
	supervisor.SetFrameClocks(func(opened time.Time) mcusource.FrameClock { return ros2sensor.NewFrameClock(opened) })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The board's clock started with the board, as a Wendy Lite's does.
	const period, boardUptime = time.Second / pixelsFixtureFPS, 5 * time.Second
	boardCtx, stopBoard := context.WithCancel(ctx)
	board := &fixtureFeed{cancel: stopBoard, done: make(chan struct{})}
	fx.fedFrom = monotonicNs()
	go func() {
		defer close(board.done)
		board.result = sim.Serve(boardCtx, listener, sim.Options{
			Manifest: &sensorlinkpb.SensorManifest{Sensors: []*sensorlinkpb.SensorDescriptor{{
				ChannelId: 1, Name: "camera",
				Format: &sensorlinkpb.SensorDescriptor_Video{Video: &sensorlinkpb.VideoFormat{
					Codec: sensorlinkpb.VideoFormat_MJPEG, Width: pixelsFixtureWidth, Height: pixelsFixtureHeight, Fps: pixelsFixtureFPS}},
			}}},
			Frames:        frames,
			FrameInterval: period,
			TsUs:          func(seq uint32) uint64 { return uint64((boardUptime + time.Duration(seq)*period) / time.Microsecond) },
		})
	}()
	name := os.Getenv("WENDY_TEST_LITE_CAMERA_LABEL")
	if name == "" {
		name = fmt.Sprintf("wendy-test-lite-%d", os.Getpid())
	}
	pairing := mcusource.SensorPairing{SourceAssetID: 42, OrgID: 1, Name: name}
	runner := mcusource.NewRunner(logger, supervisor)
	runner.Start(pairing, listener.Addr().String())
	mountedAt := time.Now()
	// Registered before the service's cleanup, so it runs after it: the board
	// is unpaired, which removes its node, once nothing captures it.
	t.Cleanup(func() {
		waitForUdevBeforeRemoval(t, ipcam.MCUBandStart, mountedAt)
		runner.StopPairing(pairing)
		if err := board.stop(); err != nil {
			t.Errorf("the simulated board failed: %v", err)
		}
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%s remained after its board was unpaired", path)
				return
			}
		}
	})
	for deadline := time.Now().Add(10 * time.Second); !supervisor.IsPairingConnected(pairing); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the simulated board's camera was not mounted within 10 s; board: %v", board.err())
		}
	}
	identity = supervisor.CameraIdentities()[ipcam.MCUBandStart]
	if want := "sensorlink:" + pairing.Key() + ":1"; identity != want {
		t.Fatalf("the board's camera is mounted as %v, want %s at node %d", supervisor.CameraIdentities(), want, ipcam.MCUBandStart)
	}

	svcCtx, svcCancel := context.WithCancel(ctx)
	svc := &VideoService{
		logger:           logger,
		ctx:              svcCtx,
		cancel:           svcCancel,
		hubs:             map[string]*deviceHub{},
		sampleSeqs:       map[string]*atomic.Uint64{},
		encoderIdleGrace: 300 * time.Millisecond,
		loopback:         loopback,
		globDevices:      func() ([]string, error) { return []string{path}, nil },
		// NewVideoService's QUERYCAP check.
		hasVideoCapture: func(path string) bool {
			fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return false
			}
			defer unix.Close(fd) //nolint:errcheck
			var caps v4l2Capability
			_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), vidiocQueryCap, uintptr(unsafe.Pointer(&caps)))
			return errno == 0 && caps.hasVideoCapture()
		},
		enumerateLibcamera:  func(context.Context) (map[string]string, error) { return nil, nil },
		classifyTransport:   camera.Classify,
		capturePixelFormats: v4l2CapturePixelFormats,
		readDeviceName: func(base string) (string, error) {
			b, err := os.ReadFile(filepath.Join("/sys/class/video4linux", base, "name"))
			return string(bytes.TrimSpace(b)), err
		},
		findCameraSource: func(context.Context, string) (uint64, bool) { return 0, false },
		cameraIdentity:   camera.IdentityOf,
		presentCameras:   camera.PresentIdentities,
	}
	svc.SetSensorFrameFeed(feed)
	svc.SetSensorCameraIdentities(supervisor.CameraIdentities)
	svc.startProducer = func(ctx context.Context, h *deviceHub, path string, req *agentpb.StreamVideoRequest) {
		svc.wg.Add(1)
		go svc.runProducer(ctx, h, path, req)
	}
	// As startShareFixture's: the shares go and their nodes are removed before
	// Shutdown, which would cancel a removal still waiting for its node.
	t.Cleanup(func() {
		for _, id := range fx.containers {
			svc.RemoveCameraShares(id)
		}
		if problem := waitShareNodesRemoved(svc, fx.made, statePath, 15*time.Second); problem != "" {
			t.Errorf("cleanup: %s", problem)
		}
		svc.Shutdown()
	})
	if _, _, err := svc.gstElements(); err != nil {
		t.Fatalf("listing GStreamer elements: %v", err)
	}
	fx.ctx, fx.logs, fx.path, fx.feed, fx.statePath, fx.svc = ctx, logs, path, board, statePath, svc
	return fx, identity
}
