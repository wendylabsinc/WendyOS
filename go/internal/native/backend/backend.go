// Package backend is the process-local Go implementation shared by the Apple and Android products.
package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cameraclient "github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/dialfailure"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/pairing"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/unpin"
	"github.com/wendylabsinc/wendy/go/meshhost"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/telemetry"
	"github.com/wendylabsinc/wendy/go/thermal"
	"github.com/wendylabsinc/wendy/go/vpn"
)

type EventKind uint32

const (
	EventLoginURL EventKind = iota + 1
	EventLoginDone
	EventLoginError
	EventLog
	EventLogsError
	EventVideo
	EventCameraError
	EventJPEG
	EventThermal
	EventVPNError
	EventAccountChanged // A retired sign-in saved credentials. Refresh without closing the current browser.
)

type Event struct {
	loginAttempt    uint64
	Kind            EventKind
	Session, Stream uint64
	Text            string
	Err             error
	Bytes           []byte
	Log             *LogRecord
	Thermal         *ThermalFrame
}
type Backend struct {
	services                Services
	pairingPolicy           pairing.Policy
	deviceRPCSession        atomic.Pointer[deviceRPCSession]
	previews                cameraPreviews
	deviceWiFi              deviceWiFiSessions
	osUpdate                mobileOSRun
	recordings              recordingReads
	gallery                 galleryConnections
	discovery               nearbyDiscovery
	discoverNearby          func(context.Context) ([]discovery.Target, error)
	operationMu             sync.Mutex
	operationCancel         context.CancelFunc
	mobileMu                sync.Mutex
	mobileScope             string
	tunnelSession           tunnelsession.Session
	appTunnelContext        func(context.Context) context.Context
	nearby                  nearbySetup
	UnitreeControl          UnitreeController
	modelRun                *ModelRun
	chatTurn                *ChatTurn
	chatEnvironment         *desktopChatEnvironment
	chatToolsFactory        desktopChatToolsFactory
	deviceSelector          string
	appForwards             map[uint32]*appForward
	connectMu               sync.Mutex
	connectSequence         uint64
	connectCancel           context.CancelFunc
	top                     telemetry.Sampler
	networkPrevious         *pb.NetworkStats
	networkSession          uint64
	networkSampleAt         time.Time
	pinSelector, pinTarget  string
	connectTarget           func(context.Context, string) (*grpcclient.AgentConnection, liteConnection, error)
	lite                    liteConnection
	connectDevice           func(context.Context, string) (*grpcclient.AgentConnection, error)
	unpinDevice             func(string) error
	cameraFirstFrameTimeout time.Duration
	// Operations are serialized. Stream producers communicate only through events.
	mu                  sync.Mutex
	conn                *grpcclient.AgentConnection
	life                context.Context
	stop                context.CancelFunc
	logsStop, loginStop context.CancelFunc
	loginAttempt        atomic.Uint64
	logsDone            <-chan struct{}
	logStream           uint64
	cameraDevices       map[uint32]*pb.VideoDevice
	videoStops          map[uint32]cameraSubscription
	session             uint64
	events              chan Event
	reader              eventReader
	automaticVPN        *vpn.Automatic
	relay               *vpn.Relay
	vpnProbes           *vpnProbes
}

type secureLANConnectionKey struct{}

func New(services Services) *Backend { return newBackend(services, pairing.Configured()) }

func newBackend(services Services, policy pairing.Policy) *Backend {
	if services == nil {
		panic("backend requires host services")
	}
	b := &Backend{services: services, pairingPolicy: policy, events: make(chan Event, 64), cameraFirstFrameTimeout: 15 * time.Second, unpinDevice: unpin.Device}
	b.tunnelSession.SetActive(true)
	b.appTunnelContext = b.tunnelSession.Context
	b.connectTarget = func(ctx context.Context, selector string) (*grpcclient.AgentConnection, liteConnection, error) {
		ctx = b.tunnelSession.Context(ctx)
		if secure, _ := ctx.Value(secureLANConnectionKey{}).(bool); secure {
			conn, err := b.services.ConnectSecureLAN(ctx, selector)
			return conn, nil, err
		}
		return b.connectDesktopTarget(ctx, selector)
	}
	return b
}

// IdentityRecoveryError exposes a recovery action without exposing a caller-
// supplied unpin target. The backend retains the target from the CLI refusal.
type IdentityRecoveryError struct{ Err error }

func (e *IdentityRecoveryError) Error() string { return e.Err.Error() }
func (e *IdentityRecoveryError) Unwrap() error { return e.Err }
func (b *Backend) emit(ctx context.Context, event Event) {
	select {
	case b.events <- event:
		b.reader.notify()
	case <-ctx.Done():
	}
}
func (b *Backend) emitError(ctx context.Context, kind EventKind, session, stream uint64, err error) {
	b.emit(ctx, Event{Kind: kind, Session: session, Stream: stream, Text: err.Error(), Err: err})
}
func (b *Backend) emitText(ctx context.Context, kind EventKind, session, stream uint64, text string) {
	b.emit(ctx, Event{Kind: kind, Session: session, Stream: stream, Text: text})
}

// Poll preserves the nonblocking API for hosts without an active reader.
func (b *Backend) Poll() []Event {
	b.reader.mu.Lock()
	defer b.reader.mu.Unlock()
	if b.reader.ready != nil {
		return []Event{}
	}
	return b.drainEvents([]Event{})
}

func (b *Backend) drainEvents(out []Event) []Event {
	for len(out) < 32 && b.eventAvailable() {
		out = append(out, b.reader.next)
		b.reader.next, b.reader.hasNext = Event{}, false
	}
	return out
}

type cameraSubscription struct {
	stream uint64
	stop   context.CancelFunc
	done   <-chan struct{}
}

func (b *Backend) stopCameras() {
	for id, subscription := range b.videoStops {
		subscription.stop()
		if subscription.done != nil {
			<-subscription.done
		}
		delete(b.videoStops, id)
	}
}
func (b *Backend) disconnect() {
	b.deviceRPCSession.Store(nil)
	b.cameraDevices = nil
	b.logStream = 0
	if b.chatEnvironment != nil {
		b.chatEnvironment.close()
		b.chatEnvironment = nil
	}
	b.deviceSelector = ""
	if b.modelRun != nil {
		b.modelRun.cancel()
		b.modelRun = nil
	}
	if b.chatTurn != nil {
		b.chatTurn.cancel()
		b.chatTurn = nil
	}
	for _, forward := range b.appForwards {
		forward.Close()
	}
	b.appForwards = nil
	b.top = telemetry.Sampler{}
	if b.logsStop != nil {
		b.logsStop()
		b.logsStop = nil
	}
	if b.logsDone != nil {
		<-b.logsDone
		b.logsDone = nil
	}
	b.stopCameras()
	if b.stop != nil {
		b.stop()
		b.stop = nil
	}
	if b.lite != nil {
		b.lite.Close()
		b.lite = nil
	}
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
	b.session++
}

// Public operations serialize access to the CLI connection and configuration.
func (b *Backend) begin() (context.Context, func()) { return b.beginWithTimeout(65 * time.Second) }

func (b *Backend) beginWithTimeout(timeout time.Duration) (context.Context, func()) {
	b.mu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	b.operationMu.Lock()
	b.operationCancel = cancel
	b.operationMu.Unlock()
	return ctx, func() {
		cancel()
		b.operationMu.Lock()
		b.operationCancel = nil
		b.operationMu.Unlock()
		b.mu.Unlock()
	}
}

func (b *Backend) cancelOperation() {
	b.operationMu.Lock()
	defer b.operationMu.Unlock()
	if b.operationCancel != nil {
		b.operationCancel()
	}
}
func (b *Backend) connection(session uint64) (*grpcclient.AgentConnection, error) {
	if err := b.validSession(session); err != nil {
		return nil, err
	}
	if b.lite != nil {
		return nil, errors.New("this operation requires a WendyOS agent and is unavailable on Wendy Lite")
	}
	return b.conn, nil
}
func (b *Backend) Initialize(cli string) error {
	_, done := b.begin()
	defer done()
	if err := meshhost.Configure(cli); err != nil {
		return err
	}
	// Finder launches GUI applications without the usual Homebrew paths.
	if runtime.GOOS == "darwin" {
		path := os.Getenv("PATH")
		for _, directory := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
			if !strings.Contains(":"+path+":", ":"+directory+":") {
				path += ":" + directory
			}
		}
		if err := os.Setenv("PATH", path); err != nil {
			return err
		}
	}

	return nil
}
func (b *Backend) Cloud() ([]discovery.Target, error) {
	ctx, done := b.begin()
	defer done()
	return b.services.Cloud(ctx)
}
func (b *Backend) Login(development bool) error {
	return b.loginWithSelection(development, b.services.Login)
}

func (b *Backend) loginWithSelection(development bool, start func(context.Context, bool, func(string)) (browserlogin.Selection, error)) error {
	_, done := b.begin()
	defer done()
	attempt := b.retireLogin()
	loginCtx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	b.loginStop = stop
	go func() {
		defer stop()
		saved, err := start(loginCtx, development, func(url string) {
			b.emit(loginCtx, Event{Kind: EventLoginURL, Text: url, loginAttempt: attempt})
		})
		if err == nil {
			// A saved account must survive cancellation and a full event queue.
			// Only shutting down the host can abandon its notification.
			payload, _ := json.Marshal(saved)
			select {
			case b.events <- Event{Kind: EventLoginDone, loginAttempt: attempt, Text: string(payload)}:
				b.reader.notify()
			case <-b.reader.shutdownSignal():
			}
			return
		}
		if errors.Is(err, context.Canceled) || attempt != b.loginAttempt.Load() {
			return
		}
		delivery, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		b.emit(delivery, Event{Kind: EventLoginError, loginAttempt: attempt, Text: err.Error(), Err: err})
	}()
	return nil
}

// Caller holds b.mu. Backgrounding to visit the browser keeps the attempt alive.
func (b *Backend) retireLogin() uint64 {
	attempt := b.loginAttempt.Add(1)
	if b.loginStop != nil {
		b.loginStop()
		b.loginStop = nil
	}
	return attempt
}

func (b *Backend) CancelLogin() error {
	_, done := b.begin()
	defer done()
	b.retireLogin()
	return nil
}

// ReserveConnection cancels an in-flight dial without locking ordinary device
// operations. Swift calls this before enqueueing a connection attempt.
func (b *Backend) ReserveConnection() uint64 {
	b.connectMu.Lock()
	defer b.connectMu.Unlock()
	b.connectSequence++
	if b.connectCancel != nil {
		b.connectCancel()
		b.connectCancel = nil
	}
	return b.connectSequence
}
func (b *Backend) Connect(selector string, forgetIdentity bool) (uint64, error) {
	return b.ConnectRequest(selector, forgetIdentity, b.ReserveConnection())
}
func (b *Backend) ConnectRequest(selector string, forgetIdentity bool, request uint64) (uint64, error) {
	return b.ConnectTargetRequest(selector, forgetIdentity, request, false)
}
func (b *Backend) ConnectTargetRequest(selector string, forgetIdentity bool, request uint64, requiresMTLS bool) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	b.connectMu.Lock()
	if request != b.connectSequence {
		b.connectMu.Unlock()
		return 0, context.Canceled
	}
	b.connectCancel = cancel
	b.connectMu.Unlock()

	b.mu.Lock()
	if ctx.Err() != nil {
		b.mu.Unlock()
		return 0, ctx.Err()
	}
	if forgetIdentity {
		if b.pinTarget == "" || b.pinSelector != selector {
			b.mu.Unlock()
			return 0, errors.New("connect to this device before forgetting its saved identity")
		}
		if err := b.unpinDevice(b.pinTarget); err != nil {
			b.mu.Unlock()
			return 0, &IdentityRecoveryError{Err: err}
		}
	}
	b.pinSelector, b.pinTarget = "", ""
	// USB Lite connections own an exclusive serial port. Release it before redialing the same board.
	if b.lite != nil && b.deviceSelector == selector {
		b.disconnect()
	}
	b.mu.Unlock()

	// A Lite cloud relay retains its dial context for the stream lifetime.
	// Forward setup cancellation until commit, then keep it until disconnect.
	targetCtx, targetCancel := context.WithCancel(context.Background())
	cancelSetup := context.AfterFunc(ctx, targetCancel)
	committed := false
	defer func() {
		cancelSetup()
		if !committed {
			targetCancel()
		}
	}()
	// Keep the current connection and its streams alive while dialing.
	var conn *grpcclient.AgentConnection
	var lite liteConnection
	var err error
	if requiresMTLS {
		// Preview backends inherit this callback and therefore the parent's
		// account-scoped pool, including for explicit secure LAN selections.
		conn, lite, err = b.connectTarget(context.WithValue(targetCtx, secureLANConnectionKey{}, true), selector)
	} else if b.connectDevice != nil {
		conn, err = b.connectDevice(targetCtx, selector)
	} else {
		conn, lite, err = b.connectTarget(targetCtx, selector)
	}
	if err == nil && lite != nil {
		client := lite
		interrupt := context.AfterFunc(ctx, func() { client.Close() })
		_, err = lite.GetDeviceInfo(3 * time.Second)
		interrupt()
		if err != nil {
			lite.Close()
			lite = nil
		}
	}
	if err == nil && conn == nil && lite == nil {
		err = errors.New("device connector returned no connection")
	}
	if err == nil && conn != nil {
		_, err = conn.AgentService.GetAgentVersion(ctx, &pb.GetAgentVersionRequest{})
		if err != nil {
			conn.Close()
			conn = nil
		}
	}

	cancelSetup()
	b.mu.Lock()
	b.connectMu.Lock()
	if request != b.connectSequence || ctx.Err() != nil {
		sameRequest := request == b.connectSequence
		b.connectMu.Unlock()
		b.mu.Unlock()
		if lite != nil {
			lite.Close()
		}
		if conn != nil {
			conn.Close()
		}
		if sameRequest && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, context.Canceled
	}
	b.connectCancel = nil
	if err != nil {
		if target := dialfailure.PinRecovery(err); target != "" {
			b.pinSelector, b.pinTarget = selector, target
			err = &IdentityRecoveryError{Err: err}
		}
		b.connectMu.Unlock()
		b.mu.Unlock()
		return 0, err
	}
	previousConnection, previousLite := b.conn, b.lite
	b.lite = nil
	b.conn = nil
	b.disconnect()
	b.conn, b.lite = conn, lite
	b.deviceSelector = selector
	b.life, b.stop = targetCtx, targetCancel
	b.publishDeviceRPCSession()
	committed = true
	session := b.session
	b.connectMu.Unlock()
	b.mu.Unlock()
	// A tunnel's Close may wait for transport shutdown; never hold UI control
	// or device-operation locks while doing that work.
	if previousLite != nil {
		previousLite.Close()
	}
	if previousConnection != nil {
		previousConnection.Close()
	}
	return session, nil
}

func (b *Backend) Disconnect() error {
	b.ReserveConnection()
	_, done := b.begin()
	defer done()
	b.pinSelector, b.pinTarget = "", ""
	b.disconnect()
	return nil
}
func (b *Backend) StartVPN(routes []vpn.Route, gateway ...string) (vpn.Config, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	b.stopVPN()
	if len(gateway) > 0 && gateway[0] == "auto" {
		automatic, cfg, err := b.newAutomaticVPN()
		b.automaticVPN = automatic
		return cfg, err
	}
	probes := newVPNProbes(routes, b.services.ConnectTunnel)
	dial := reportVPNDialFailures(probes.Dial, func(err error) {
		// A full UI event queue must not stall a failed network flow.
		select {
		case b.events <- Event{Kind: EventVPNError, Text: err.Error(), Err: err}:
			b.reader.notify()
		default:
		}
	})
	var internet *vpn.Internet
	if len(gateway) > 0 && gateway[0] != "" {
		var err error
		internet, err = openVPNInternet(ctx, gateway[0])
		if err != nil {
			probes.Close()
			return vpn.Config{}, err
		}
	}
	relay, config, err := vpn.NewRelayWithInternet(routes, dial, probes.Probe, internet)
	if err != nil {
		if internet != nil {
			internet.Close()
		}
		probes.Close()
		return vpn.Config{}, err
	}
	b.relay, b.vpnProbes = relay, probes
	return config, nil
}
func (b *Backend) StopVPN() error {
	_, done := b.begin()
	defer done()
	b.stopVPN()
	return nil
}

// Caller holds b.mu, including when replacing routes or shutting down the app.
func (b *Backend) stopVPN() {
	if b.automaticVPN != nil {
		b.automaticVPN.Close()
		b.automaticVPN = nil
	}
	if b.vpnProbes != nil {
		b.vpnProbes.Close()
		b.vpnProbes = nil
	}
	if b.relay != nil {
		b.relay.Close()
		b.relay = nil
	}
}
func (b *Backend) Shutdown() error {
	b.reader.shutdown()
	b.deviceWiFiReset(true)
	b.previewsReset(true)
	b.recordings.setActive(false)
	b.tunnelSession.SetActive(false)
	b.resetNearbyDiscovery(true)
	b.galleryReset(true)
	b.cancelOperation()
	b.ReserveConnection()
	b.NearbyClose(0)
	b.UnitreeControl.Shutdown()
	b.ReserveConnection()
	_, done := b.begin()
	defer done()
	b.disconnect()
	drain, stopDrain := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopDrain()
	meshErr := sessionbroker.SetEmbeddedActive(drain, false)
	b.retireLogin()
	b.stopVPN()
	return meshErr
}
func (b *Backend) Apps() ([]*pb.AppContainer, error) {
	ctx, conn, done, err := b.deviceRPC(0)
	if err != nil {
		return nil, err
	}
	defer done()
	return listDesktopApps(ctx, conn)
}

func listDesktopApps(ctx context.Context, conn *grpcclient.AgentConnection) ([]*pb.AppContainer, error) {
	stream, err := conn.ContainerService.ListContainers(ctx, &pb.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	apps := []*pb.AppContainer{}
	for {
		v, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return apps, nil
		}
		if err != nil {
			return nil, err
		}
		if v.Container != nil {
			apps = append(apps, v.Container)
		}
	}
}
func (b *Backend) Cameras() ([]*pb.VideoDevice, error) {
	ctx, done := b.begin()
	defer done()
	if b.lite != nil {
		return b.liteCameras()
	}
	conn, err := b.connection(0)
	if err != nil {
		return nil, err
	}
	devices, err := cameraclient.List(ctx, conn.VideoService, cameraclient.ListOptions{})
	if err != nil {
		return nil, err
	}
	b.cameraDevices = make(map[uint32]*pb.VideoDevice, len(devices))
	for _, d := range devices {
		b.cameraDevices[d.GetId()] = d
	}
	return devices, nil
}
func (b *Backend) StopLogs(streamID, sessionID uint64) error {
	_, done := b.begin()
	defer done()
	err := b.validSession(sessionID)
	if err != nil {
		return err
	}
	if b.logsStop != nil && b.logStream == streamID && sessionID != 0 {
		b.logsStop()
	}
	return nil
}
func (b *Backend) StopCamera(camera uint32, streamID, sessionID uint64) error {
	_, done := b.begin()
	defer done()
	err := b.validSession(sessionID)
	if err != nil {
		return err
	}
	if subscription, ok := b.videoStops[camera]; ok && (streamID == 0 || subscription.stream == streamID) {
		subscription.stop()
		if subscription.done != nil {
			<-subscription.done
		}
		delete(b.videoStops, camera)
	}
	return nil
}
func (b *Backend) StopCameras(sessionID uint64) error {
	_, done := b.begin()
	defer done()
	err := b.validSession(sessionID)
	if err != nil {
		return err
	}
	b.stopCameras()
	return nil
}
func (b *Backend) StartLogs(app string, streamID, sessionID uint64) error {
	_, done := b.begin()
	defer done()
	if err := b.validSession(sessionID); err != nil {
		return err
	}
	if sessionID == 0 || streamID == 0 || streamID <= b.logStream {
		return errors.New("log subscription changed")
	}
	if b.logsStop != nil {
		b.logsStop()
	}
	if b.logsDone != nil {
		<-b.logsDone
		b.logsDone = nil
	}
	b.logStream = streamID
	if b.lite != nil {
		return b.startLiteLogs(app, streamID)
	}
	conn, err := b.connection(sessionID)
	if err != nil {
		return err
	}
	streamCtx, stop := context.WithCancel(b.life)
	b.logsStop = stop
	last := int32(200)
	req := &pb.StreamLogsRequest{LastN: &last}
	if app != "" {
		req.AppName = &app
	}
	stream, err := conn.TelemetryService.StreamLogs(streamCtx, req)
	if err != nil {
		stop()
		return err
	}
	session := b.session
	go func() {
		defer stop()
		err := telemetry.Follow(streamCtx, stream, func(frame *pb.StreamLogsResponse) {
			telemetry.VisitLogs(frame, func(log *telemetry.LogRecord) {
				b.emit(streamCtx, Event{Kind: EventLog, Session: session, Stream: streamID, Log: log})
			})
		})
		if err != nil && streamCtx.Err() == nil {
			b.emitError(streamCtx, EventLogsError, session, streamID, err)
		}
	}()
	return nil
}

// vp8CameraMessage explains a camera whose agent chose VP8, which the app
// cannot play. Older agents fall back to VP8 whenever the device lacks
// h264parse (gstreamer1.0-plugins-bad); newer ones only when it also lacks
// x264enc. PresentedFailure matches "sends VP8 video", so keep that phrase.
const vp8CameraMessage = "This device sends VP8 video, which the Wendy app cannot play yet. Update the device’s Wendy agent, or install gstreamer1.0-plugins-bad on it."

func (b *Backend) StartCamera(camera uint32, streamID, sessionID uint64, expectedStableID ...string) error {
	_, done := b.begin()
	defer done()
	if err := b.validSession(sessionID); err != nil {
		return err
	}
	if len(expectedStableID) > 0 && expectedStableID[0] != "" && b.cameraDevices[camera].GetStableId() != expectedStableID[0] {
		return errors.New("camera identity changed; refresh cameras before starting video")
	}
	if b.lite != nil {
		return b.startLiteCamera(camera, streamID)
	}
	conn, err := b.connection(sessionID)
	if err != nil {
		return err
	}
	if subscription, ok := b.videoStops[camera]; ok {
		subscription.stop()
	}
	if b.videoStops == nil {
		b.videoStops = make(map[uint32]cameraSubscription)
	}
	streamCtx, stop := context.WithCancel(b.life)
	b.videoStops[camera] = cameraSubscription{stream: streamID, stop: stop}
	device := b.cameraDevices[camera]
	if request, thermalProfile := thermal.StreamRequest(device); thermalProfile != nil {
		session, timeout := b.session, b.cameraFirstFrameTimeout
		go func() {
			defer stop()
			b.runThermalCamera(streamCtx, conn.VideoService, request, thermalProfile, session, streamID, timeout)
		}()
		return nil
	}
	request := &pb.StreamVideoRequest{DeviceId: camera, StableId: device.GetStableId(), Codec: pb.VideoCodec_VIDEO_CODEC_H264}
	stream, err := cameraclient.Open(streamCtx, conn.VideoService, request, nil)
	if err != nil {
		stop()
		return err
	}
	session := b.session
	timeout := b.cameraFirstFrameTimeout
	go func() {
		defer stop()
		firstFrame := time.AfterFunc(timeout, func() {
			b.emitText(streamCtx, EventCameraError, session, streamID, "This camera is not sending video. Check its source, or choose another camera.")
			stop()
		})
		defer firstFrame.Stop()
		for {
			v, err := stream.Recv()
			if err != nil {
				if streamCtx.Err() == nil {
					b.emitError(streamCtx, EventCameraError, session, streamID, err)
				}
				return
			}
			if len(v.Data) == 0 {
				continue
			}
			firstFrame.Stop()
			if v.GetCodec() != pb.VideoCodec_VIDEO_CODEC_H264 {
				message := "This camera did not provide H.264 video."
				if v.GetCodec() == pb.VideoCodec_VIDEO_CODEC_VP8 {
					message = vp8CameraMessage
				}
				b.emitText(streamCtx, EventCameraError, session, streamID, message)
				return
			}
			if len(v.Data) > 16<<20 {
				b.emitText(streamCtx, EventCameraError, session, streamID, "Camera chunk exceeds 16 MB.")
				return
			}
			b.emit(streamCtx, Event{Kind: EventVideo, Session: session, Stream: streamID, Bytes: v.Data})
		}
	}()
	return nil
}

func (b *Backend) Account() (savedaccount.Info, error) {
	_, done := b.begin()
	defer done()
	return savedaccount.Current()
}

func (b *Backend) Accounts() ([]SavedAccountInfo, error) {
	_, done := b.begin()
	defer done()
	return savedAccountInfos()
}
