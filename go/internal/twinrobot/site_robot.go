package twinrobot

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twincapture"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// ErrObservationUnavailable identifies a preflight sensor wait, never a motion fault.
var ErrObservationUnavailable = errors.New("robot observations are temporarily unavailable")

var ErrLocalMapChanged = errors.New("Go2's map changed. Choose a destination again.")

const stopUnconfirmedMessage = "Stop was not acknowledged. Use the Go2 controller to verify it has stopped."

type SiteRobotSnapshot struct {
	SupervisedArrivalWait                     string              `json:",omitempty"`
	SupervisedArrival, SupervisedArrivalReady bool                `json:"-"`
	OperatorLeaseExpired                      bool                `json:"-"`
	StopUnconfirmed                           bool                `json:"-"`
	CommandSequence                           uint64              `json:"-"`
	LocalMap                                  *LocalNavigationMap `json:",omitempty"`
	// Search compares settled observations in odometry space before it has a room alignment.
	Odometry       sitenav.Pose `json:"-"`
	OdometryEpoch  uint64       `json:"-"`
	Frame          string
	SuggestedFrame string `json:",omitempty"`
	Disconnected   bool
	LookDirection  int
	LookState      int // 0 idle, 1 turning, 2 completed, 3 aborted
	DiscoveryState int // 0 idle, 1 advancing, 2 completed, 3 aborted
	Message        string
	// Message retains the operation's terminal reason for existing search and
	// UI consumers. These fields distinguish current measurement readiness
	// from an earlier aborted movement without acknowledging that failure.
	ReadinessMessage, LastMotionFailure                    string
	IdleMeasurementsReady                                  bool
	IdleReadinessMessage                                   string
	PoseReceivedAgeMS, PoseCaptureAgeMS, ScanAgeMS         *float64
	LastCloudProcessingMS, LastObservationLockWaitMS       float64
	LastObservationTopic                                   string
	CoalescedCloudObservations, CoalescedJointObservations uint64
	ObservationPoseQueuePeak                               int
	LatestObservationFault                                 *SiteObservationFault
	ControlWarning                                         string
	Pose, Ready, Aligned, Moving                           bool
	ArrivalTiming, UsingArrivalTiming, TimingUnavailable   bool
	ScanReady, MeasurementsReady                           bool
	UnderBodyAllowance                                     bool
	AllowUnobservedFloor                                   bool
	X, Z, Yaw, FloorY                                      float64
	ObservationRevision                                    uint64
	ScanReceivedUnixNanos                                  int64
	MotionRecoveryAllowed                                  bool
	DiscoveryDiagnostics                                   *DiscoveryDiagnostics
	LookDiagnostics                                        *LookDiagnostics
	G1TrackingDiagnostics                                  *G1TrackingDiagnostics `json:",omitempty"`
	Route                                                  []sitenav.Point        // site X, -Z
	RoomStopsReached                                       int                    `json:"-"`
	RouteHeights                                           []float64              `json:",omitempty"` // room Y for measured ramp waypoints
	Joints                                                 []float64
	JointsAtUnixNanos                                      int64 `json:"-"`
	Hazards                                                []SiteRobotHazard
	HazardsReady                                           bool
	PoseCapturedUnixNanos                                  int64
}

type SiteRobotHazard struct {
	HeightAboveFloorMetres float64 `json:",omitempty"`
	X, Z, Size, Yaw        float64
	Drop                   bool
}

// Each handle is bound to one authenticated device session and robot serial.
// UI polling renews the operator lease. The gateway independently stops
// unrenewed velocity commands if this process or its transport disappears.
type SiteRobot struct {
	manualGuard                     func() error // isolated keyboard observer, no route admission
	arrivalLeg                      *arrivalLeg
	routeGuard                      func() error // active for a guarded, operator-supervised route
	capture                         *twincapture.Recorder
	geometryCache                   layeredGeometryCache
	commandFaultSink                func(siteCommandFault)
	pendingCommandFaults            []siteCommandFault
	commandSequence                 uint64
	intentGeneration                uint64
	intentActive                    bool
	mu                              sync.Mutex
	ctx                             context.Context
	cancel                          context.CancelFunc
	done                            chan struct{}
	client                          pb.WendyUnitreeRobotServiceClient
	commandTransport                func(context.Context, pb.UnitreeCommand, float64, float64, float64) error
	observationProfile              *ObservationRobotProfile
	serial                          string
	videoFrames                     chan []byte
	localizationVideo               atomic.Pointer[localizationVideoBuffer]
	observed                        sitenav.Observations
	alignment                       sitenav.Alignment
	frame                           string
	floorY                          float64
	alignedFloor                    *float64 // odometry height at the room alignment
	goalHeight                      *float64 // room height selected in the 3D view
	roomTrip                        *roomTrip
	roomStopsReached                int
	route                           []sitenav.Point
	localRouteOrigin                *sitenav.Point
	routeOrigin                     sitenav.Point
	routeGaits                      []routeGait // One per waypoint for body-axis routes.
	blockedRouteScan                time.Time   // Scan for which a stopped map order found no route.
	forwardOrigin                   *sitenav.Pose
	lastRouteRequest                *siteRouteRequest
	navigationCommands              []siteNavigationCommand
	preview                         []sitenav.Point
	goal                            sitenav.Point
	moving                          bool
	lookTurn                        *siteLookTurn
	lookDiagnostics                 *LookDiagnostics
	g1TrackingDiagnostics           *G1TrackingDiagnostics
	discoveryMove                   *discoveryMove
	discoveryDiagnostics            *DiscoveryDiagnostics
	discoveryState                  int
	discoveryHistory                discoveryHistory
	approachTrail                   approachTrail
	lastStopAt                      time.Time
	lookState                       int
	lookDirection                   int
	started, heartbeat              time.Time
	message                         string
	motionFailure                   string
	motionRecoveryAllowed           bool
	controlWarning                  string
	closed                          bool
	retired                         bool
	streamDisconnected              bool
	lastPosePacket                  time.Time
	lastCloudProcessingMS           float64
	typedCloudSequence              uint64
	lastObservationLockWaitMS       float64
	lastObservationTopic            string
	coalescedCloudObservations      uint64
	coalescedJointObservations      uint64
	observationPoseQueuePeak        int
	latestObservationFault          *SiteObservationFault
	stopUnconfirmed                 bool
	underBodyAllowance              bool
	strictMeasuredFloor             bool
	doorwayCorridor                 *sitenav.Corridor
	doorwaySequence                 uint64
	allowUnobservedFloor            bool
	departure                       *sitenav.Departure
	localizations                   []siteRobotLocalization
	localizationSequence, poseEpoch uint64
	poseHistory                     []sitenav.Pose
	roomTracking                    *roomTracking
	lastTrackingScan                time.Time
	fusionTracker                   sitenav.PoseTracker
	fusionFrame                     string
	fusionEpoch                     uint64
	lastObservationLog              time.Time
	lastNavigationLog               time.Time
	lastLocalizationLog             time.Time
}

// Every new desktop/mobile connection starts with the supervised settings enabled.
// Creating the handle does not issue a motion command; telemetry and route checks
// still gate all movement.
func newSiteRobot(ctx context.Context, cancel context.CancelFunc, client pb.WendyUnitreeRobotServiceClient, serial string) *SiteRobot {
	r := &SiteRobot{ctx: ctx, cancel: cancel, done: make(chan struct{}), client: client, serial: serial,
		message: "Waiting for robot observations.", heartbeat: time.Now(), lastPosePacket: time.Now(), commandFaultSink: recordSiteCommandFault,
		underBodyAllowance: true, allowUnobservedFloor: true}
	r.observed.SetArrivalTiming(true)
	return r
}

// Open uses the Linux agent's local, entitlement-protected connection.
func Open(ctx context.Context, conn grpc.ClientConnInterface, serial string, capture *twincapture.Recorder) (*SiteRobot, error) {
	return openRobotStream(ctx, conn, serial, capture, true, nil)
}

// OpenSupervised starts a passive sensor stream. Selecting a robot from the
// room view must preserve its existing onboard avoidance configuration.
func OpenSupervised(ctx context.Context, conn grpc.ClientConnInterface, serial string, capture *twincapture.Recorder) (*SiteRobot, error) {
	return openRobotStream(ctx, conn, serial, capture, false, nil)
}

// OpenManualObserver starts sensor subscriptions without probing command
// capabilities, sending Stop or changing onboard avoidance. Only this
// operator's bounded steps use the existing supervised arrival-time policy.
func OpenManualObserver(ctx context.Context, conn grpc.ClientConnInterface, serial string, capture *twincapture.Recorder, guard func() error) (*SiteRobot, error) {
	if guard == nil {
		return nil, errors.New("Manual controller preflight is unavailable.")
	}
	return openRobotStream(ctx, conn, serial, capture, false, guard)
}

func openRobotStream(ctx context.Context, conn grpc.ClientConnInterface, serial string, capture *twincapture.Recorder, prepare bool, manualGuard func() error) (*SiteRobot, error) {
	if !unitree.ValidSerial(serial) {
		return nil, errors.New("Invalid robot serial")
	}
	client := pb.NewWendyUnitreeServiceClient(conn)
	setup, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	listed, err := client.ListUnitreePairings(setup, &pb.ListUnitreePairingsRequest{})
	if err != nil {
		return nil, err
	}
	connected, matches := false, 0
	for _, robot := range listed.GetRobots() {
		if robot.GetSerial() != serial {
			continue
		}
		matches++
		if robot.GetPaired() {
			if !robot.GetConnected() {
				return nil, errors.New("The Go2 is paired but currently disconnected from this gateway. Check its link and retry once it is connected")
			}
			connected = true
			if manualGuard == nil {
				break
			}
		}
	}
	if manualGuard != nil && matches > 1 {
		return nil, errors.New("Multiple pairings match this robot serial.")
	}
	if !connected {
		return nil, errors.New("This robot serial has no saved pairing on the selected gateway. Check the selected robot and gateway")
	}

	life, cancel := context.WithCancel(ctx)
	r := newSiteRobot(life, cancel, pb.NewWendyUnitreeRobotServiceClient(conn), serial)
	r.capture = capture
	if manualGuard != nil {
		r.manualGuard = manualGuard
		r.allowUnobservedFloor = false
	} else if prepare {
		r.prepareDirectMovement(setup)
	} else {
		// Only the foreground room operator can use rounded timestamps.
		// Each movement revalidates the actual received scan sequence.
		r.allowUnobservedFloor = false
		r.observed.TrackSupervisedArrival = true
		r.observed.SetArrivalTiming(true)
	}
	r.observed.ClockOffset = measureRobotClock(life, pb.NewWendyTimeSyncServiceClient(conn))
	openStream := func() (siteRobotStream, error) {
		return r.client.Stream(life, &pb.UnitreeStreamRequest{Serial: serial, Topics: []string{sitenav.PoseTopic, sitenav.CloudTopic, sitenav.JointTopic}})
	}
	stream, err := openStream()
	if err != nil {
		cancel()
		return nil, err
	}
	r.lastPosePacket = time.Now()
	// Video has its own subscription so decoding/backpressure cannot delay
	// the observations used by the motion watchdog. Both end with this session.
	if manualGuard == nil {
		r.videoFrames = make(chan []byte, 8)
		go r.receiveVideo()
		go r.runRoomTracking()
	} else {
		// A terminal stream error must invalidate the keyboard session.
		// Never resume a previous operator's keypress on a new stream.
		openStream = nil
	}
	go r.observeStreams(stream, openStream)
	go r.run()
	return r, nil
}

type siteRobotStream interface {
	Recv() (*pb.UnitreeStreamMessage, error)
}

func retrySiteStream(ctx context.Context, err error, delay time.Duration) bool {
	if !errors.Is(err, io.EOF) && status.Code(err) != codes.Unavailable && status.Code(err) != codes.DeadlineExceeded {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return ctx.Err() == nil
	}
}

func (r *SiteRobot) observeStreams(stream siteRobotStream, open func() (siteRobotStream, error)) {
	defer r.cancel()
	delay := 200 * time.Millisecond
	var err error
	for {
		if stream != nil {
			delivered := false
			delivered, err = r.receiveObservationBatch(stream)
			if delivered {
				delay = 200 * time.Millisecond
			}
			if err == nil || r.ctx.Err() != nil {
				return
			}
			if open == nil {
				break
			}
			r.mu.Lock()
			if !r.closed && r.ctx.Err() == nil {
				r.message = "Reconnecting to Go2 telemetry."
				if r.moving {
					r.stopForReplanLocked()
				}
				r.observed.ClearCloud(r.message)
			}
			r.mu.Unlock()
		}
		if !retrySiteStream(r.ctx, err, delay) {
			break
		}
		delay = min(2*delay, time.Second)
		stream, err = open()
	}
	r.endObservationStream(err)
}

func (r *SiteRobot) endObservationStream(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() == nil {
		log.Printf("Go2 observation receive failed serial=%s: %v", r.serial, err)
		message := "Go2 observation stream disconnected. Reconnecting to receive telemetry."
		if r.manualGuard != nil {
			message = "Go2 observation stream disconnected. Start a new manual session."
		}
		r.disconnectStreamLocked(message)
	}
}

func (r *SiteRobot) receiveObservationBatch(stream siteRobotStream) (bool, error) {
	mailbox := newObservationMailbox()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.processObservationMailbox(mailbox)
	}()
	defer func() {
		mailbox.close("")
		<-done
	}()
	delivered := false
	for {
		m, err := stream.Recv()
		if err != nil {
			return delivered, err
		}
		if t := m.GetTopic(); t != nil {
			r.capture.Topic(r.serial, t)
			if !mailbox.push(t) {
				return delivered, nil
			}
			delivered = true
		}
	}
}

// Configuration support must not prevent telemetry from older gateways.
func (r *SiteRobot) prepareDirectMovement(ctx context.Context) {
	// Older gateways cancel their move lease even for an unknown command.
	// Stop explicitly before probing the new configuration command.
	var header metadata.MD
	if _, err := r.recordedCommand(ctx, &pb.UnitreeCommandRequest{Serial: r.serial, Command: pb.UnitreeCommand_UNITREE_COMMAND_STOP}, grpc.Header(&header)); err != nil {
		log.Printf("Go2 STOP failed during observer setup before configuring obstacle avoidance serial=%s: %v", r.serial, err)
		r.stopUnconfirmed = true
		r.motionRecoveryAllowed = false
		return
	}
	supported := header.Get(unitree.ShortForwardCapability)
	r.observed.ShortForwardLease = len(supported) == 1 && supported[0] == "1"
	if _, err := r.recordedCommand(ctx, &pb.UnitreeCommandRequest{Serial: r.serial,
		Command: pb.UnitreeCommand_UNITREE_COMMAND_SET_OBSTACLE_AVOIDANCE, ObstacleAvoidanceEnabled: false}); err != nil {
		r.controlWarning = "Could not disable onboard avoidance. Existing controls remain available. The gateway and robot must support the avoidance switch: " + err.Error()
	}
}

// Caller holds mu. Packet rejection must not erase continuity for the next pose.
func (r *SiteRobot) receiveObservationLocked(topic string, raw []byte, binary bool, received, now time.Time) {
	if r.closed || r.ctx.Err() != nil {
		return
	}
	if topic == sitenav.CloudTopic {
		started := time.Now()
		defer func() { r.lastCloudProcessingMS = time.Since(started).Seconds() * 1000 }()
	}
	if topic == sitenav.PoseTopic {
		// Receipt here detects a silent subscription; it never renews pose freshness.
		r.lastPosePacket = now
	}
	received = received.Add(-r.observed.ClockOffset)
	previousCapture := r.observed.Pose.Captured
	wasRamp := r.observed.Grid.HasRamp()
	err := r.observed.Receive(topic, raw, binary, received, now)
	r.finishObservationLocked(topic, received, now, previousCapture, wasRamp, err)
}

func (r *SiteRobot) finishObservationLocked(topic string, received, now, previousCapture time.Time, wasRamp bool, err error) {
	if leg := r.arrivalLeg; leg != nil && (topic == sitenav.PoseTopic || topic == sitenav.CloudTopic) {
		if topic == sitenav.PoseTopic && err == nil {
			leg.travelled += leg.last.Distance(r.observed.Pose.Position)
			leg.last = r.observed.Pose.Position
		}
		if fault := r.checkArrivalLeg(time.Now()); fault != nil {
			r.message = fault.Error()
			r.stopLocked()
		}
	}
	if err != nil && r.capture != nil {
		r.capture.Event(r.serial, "observation-rejected", map[string]any{"topic": topic, "received": received, "reason": err.Error()})
	}
	if err == nil && topic == sitenav.PoseTopic {
		r.observeApproachLocked(previousCapture)
		r.poseHistory = append(r.poseHistory, r.observed.Pose)
		if len(r.poseHistory) > 128 {
			r.poseHistory = r.poseHistory[len(r.poseHistory)-128:]
		}
	}
	if err == nil && topic == sitenav.CloudTopic && r.observed.Ready(now) == nil {
		if r.frame != "" && r.alignedFloor == nil {
			r.captureAlignedFloor(now)
		}
		r.recordNavigationEvidence(now)
	}
	if err == nil && topic == sitenav.CloudTopic && r.moving {
		if navErr := r.observed.Ready(now); navErr != nil {
			r.message = navErr.Error()
			r.stopForReplanLocked()
		} else if wasRamp && !r.observed.Grid.HasRamp() {
			r.message = "The scan lost the measured ramp. Choose a new route."
			r.stopLocked()
			return
		}
	}
	if err == nil && topic == sitenav.CloudTopic && !r.moving && len(r.preview) == 0 && !r.stopUnconfirmed && r.motionFailure == "" {
		r.message = "Live LiDAR and odometry."
	}
	if err != nil && topic != sitenav.JointTopic {
		// Rejected packets never renew the lease. A delayed/duplicate pose
		// also must not poison a newer accepted pose that is still fresh.
		if topic == sitenav.PoseTopic && sitenav.TransientPoseError(err) && r.observed.Ready(now) == nil {
			r.recordObservationFault(topic, err, received, now)
			return
		}
		if !errors.Is(err, sitenav.ErrDuplicatePose) {
			r.message = err.Error()
		}
		r.recordObservationFault(topic, err, received, now)
		if topic == sitenav.PoseTopic && !sitenav.TransientPoseError(err) {
			r.poseEpoch++
			r.preview = nil
			r.localRouteOrigin = nil
			r.approachTrail = approachTrail{}
			r.poseHistory = nil
			r.fusionTracker = sitenav.PoseTracker{}
			r.localizations = nil
			r.frame = ""
			r.observed.Pose = sitenav.Pose{}
			r.observed.ClearCloud("Waiting for a new LiDAR packet after Go2's pose changed.")
			r.observed.ResetRoomFloor()
		}
		if r.moving {
			if topic == sitenav.CloudTopic || topic == sitenav.PoseTopic && sitenav.TransientPoseError(err) {
				r.stopForReplanLocked()
			} else {
				r.stopLocked()
			}
		}
	}
}

func (r *SiteRobot) receiveVideo() {
	defer close(r.videoFrames)
	waitingForKeyframe := false
	delay := 200 * time.Millisecond
	var stream siteRobotStream
	for r.ctx.Err() == nil {
		var err error
		var message *pb.UnitreeStreamMessage
		if stream == nil {
			stream, err = r.client.Stream(r.ctx, &pb.UnitreeStreamRequest{Serial: r.serial, Video: true})
		}
		if err == nil {
			message, err = stream.Recv()
		}
		if err != nil {
			if !retrySiteStream(r.ctx, err, delay) {
				return
			}
			delay = min(2*delay, time.Second)
			stream = nil
			waitingForKeyframe = true
			continue
		}
		delay = 200 * time.Millisecond
		video := message.GetVideo()
		frame := video.GetAnnexb()
		if len(frame) == 0 {
			continue
		}
		if buffer := r.localizationVideo.Load(); buffer != nil {
			buffer.capture(video)
		}
		if r.capture != nil {
			if annotation, ok := r.cameraFramePosition(video, time.Now()); ok {
				r.capture.CameraFramePosition(annotation)
			}
		}
		queueSiteVideo(r.videoFrames, frame, &waitingForKeyframe)
	}
}

// The producer is the only writer. A dropped compressed picture invalidates
// later dependent pictures, so overflow must resume at an IDR, not the next P.
func queueSiteVideo(frames chan []byte, frame []byte, waitingForKeyframe *bool) {
	valid := len(frame) <= 8<<20
	if valid && (!*waitingForKeyframe || unitree.IsH264Keyframe(frame)) {
		select {
		case frames <- frame:
			*waitingForKeyframe = false
			return
		default:
		}
	} else if valid {
		return
	}
	for len(frames) > 0 {
		select {
		case <-frames:
		default:
		}
	}
	*waitingForKeyframe = true
	if valid && unitree.IsH264Keyframe(frame) {
		frames <- frame
		*waitingForKeyframe = false
	}
}

// Camera reads never acquire the navigation lock or issue robot commands.
func (r *SiteRobot) NextVideo() ([]byte, error) {
	if r.ctx.Err() != nil {
		return nil, errors.New("Go2 camera is disconnected.")
	}
	select {
	case <-r.ctx.Done():
		return nil, errors.New("Go2 camera is disconnected.")
	case frame, ok := <-r.videoFrames:
		if !ok {
			return nil, errors.New("Go2 camera stream ended. Reconnect Go2 to reopen it.")
		}
		// A remote reader pays an HTTP round trip for each call. Deliver the
		// contiguous queued access units together instead of falling behind at
		// one request per picture. Bound both the work and response size.
		for count := 1; count < cap(r.videoFrames) && len(frame) < 1<<20; count++ {
			select {
			case next, open := <-r.videoFrames:
				if !open {
					return frame, nil
				}
				frame = append(frame, next...)
			default:
				return frame, nil
			}
		}
		return frame, nil
	case <-time.After(250 * time.Millisecond):
		return nil, nil
	}
}

func (r *SiteRobot) run() {
	defer close(r.done)
	ticker := time.NewTicker(r.controlInterval())
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			r.mu.Lock()
			r.closed = true
			if r.moving {
				r.stopLocked()
			}
			r.mu.Unlock()
			return
		case <-ticker.C:
			r.mu.Lock()
			// Scan processing can delay this lock beyond the queued tick.
			// Compare observations with the current time, not that old tick:
			// otherwise a newly accepted pose looks spuriously future-dated.
			now := time.Now()
			r.checkObservationStreamLocked(now)
			if r.moving {
				r.stepLocked(now)
			}
			r.recordControlState()
			r.mu.Unlock()
		}
	}
}

// A live gRPC stream can stop delivering without returning an error. Give a
// subscription five seconds to deliver odometry before replacing it. Invalid
// packets still use the normal observation faults and cannot authorize motion.
func (r *SiteRobot) checkObservationStreamLocked(now time.Time) {
	if !r.closed && r.ctx.Err() == nil && now.Sub(r.lastPosePacket) > 5*time.Second {
		r.disconnectStreamLocked("Go2 odometry stream stopped delivering packets. Reconnect to receive telemetry.")
	}
}

func (r *SiteRobot) disconnectStreamLocked(message string) {
	log.Printf("Go2 observation disconnected serial=%s moving=%t reason=%q", r.serial, r.moving, message)
	r.closed = true
	r.streamDisconnected = true
	r.message = message
	if r.moving {
		_ = r.stopLocked()
	}
	// Old alignment, candidates and orders cannot survive a new subscription.
	r.frame = ""
	r.route = nil
	r.preview = nil
	r.localizations = nil
	r.cancel()
}
func (r *SiteRobot) command(command pb.UnitreeCommand, forward, turn float64) error {
	return r.commandAxes(command, forward, 0, turn)
}

func (r *SiteRobot) commandAxes(command pb.UnitreeCommand, forward, lateral, turn float64) error {
	if r.retired {
		return errors.New("robot controller has been replaced")
	}
	if command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE && (r.roomTrip != nil || r.arrivalLeg != nil || r.observed.TrackSupervisedArrival && r.roundedScan()) {
		// Recheck after clearance calculations, before handing anything to the wire.
		now := time.Now()
		if r.roomTrip != nil {
			if r.routeGuard == nil || !r.moving || r.closed || r.ctx.Err() != nil || r.streamDisconnected || r.stopUnconfirmed ||
				now.Sub(r.heartbeat) > 600*time.Millisecond || now.Sub(r.started) > 30*time.Second ||
				r.roomTrip.plan.epoch != r.poseEpoch || r.observed.Ready(now) != nil {
				return errors.New("The Go2 needs a fresh route check.")
			}
		}
		if err := r.checkArrivalLeg(now); err != nil {
			return err
		}
		if err := r.routeGuard(); err != nil {
			return err
		}
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	wireCommand := command
	if r.observed.ShortForwardLease && command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE && forward > 0 && lateral == 0 && turn == 0 {
		wireCommand = pb.UnitreeCommand(unitree.CommandShortForward)
	}
	var err error
	if r.commandTransport != nil {
		err = r.commandTransport(ctx, command, forward, lateral, turn)
	} else {
		_, err = r.recordedCommand(ctx, &pb.UnitreeCommandRequest{Serial: r.serial, Command: wireCommand, Forward: forward, Lateral: lateral, Yaw: turn})
	}
	if err == nil && command == pb.UnitreeCommand_UNITREE_COMMAND_MOVE && turn != 0 {
		if m := r.turnMeasurement(); m != nil {
			m.MoveCommands++
		}
	}
	if err != nil && r.commandFaultSink != nil {
		code, message := siteCommandError(err)
		r.pendingCommandFaults = append(r.pendingCommandFaults, siteCommandFault{At: time.Now(), Command: command, Code: code.String(), Message: message, DurationMS: time.Since(started).Milliseconds()})
	}
	return err
}

// A new accepted operation acknowledges the previous terminal motion result.
// Telemetry alone must never acknowledge a failure that the search has not read.
func (r *SiteRobot) clearMotionFailureLocked() {
	r.g1TrackingDiagnostics = nil
	r.motionRecoveryAllowed = false
	if r.motionFailure == "" {
		return
	}
	r.motionFailure = ""
	if r.lookState == 3 {
		r.lookState = 0
	}
	if r.discoveryState == 3 {
		r.discoveryState = 0
	}
	r.message = "Checking robot observations."
}

// A search may discard a leg after observation loss or a settled drift stop. This
// does not restart motion: each later command must pass all live safety checks.
func (r *SiteRobot) stopForReplanLocked() {
	// If measurements disappear during drift braking, settling was never
	// confirmed. Keep that stop terminal even if later packets arrive.
	if move := r.discoveryMove; move != nil && move.sidestep != 0 && move.relativeSpeed == 0 {
		r.discoveryHistory.abortedSide = move.sidestep
		r.discoveryHistory.abortedSidePose = r.observed.Pose
	}
	retry := r.lookTurn != nil || (r.discoveryMove != nil && r.discoveryMove.turnDrift == 0 && !r.discoveryMove.settlingSidestep)
	if err := r.stopLocked(); err == nil && retry && !r.closed && r.ctx.Err() == nil && time.Since(r.heartbeat) <= 600*time.Millisecond {
		r.motionRecoveryAllowed = true
	}
}

func (r *SiteRobot) stopLocked() error {
	r.routeGuard = nil
	r.arrivalLeg = nil
	r.roomTrip = nil
	r.captureDiscoveryDiagnosticsLocked(time.Now(), r.message)
	r.captureLookDiagnosticsLocked(time.Now(), r.message)
	if m := r.turnMeasurement(); m != nil {
		m.observe(r)
		defer func() { m.StopReason = r.message }()
	}
	lookActive, discoveryActive := r.lookTurn != nil, r.discoveryMove != nil
	if lookActive || discoveryActive {
		r.motionRecoveryAllowed = false
	}
	// Latch the final reason, including an unacknowledged STOP, before a
	// later telemetry packet or readiness message can replace r.message.
	defer func() {
		if lookActive && r.lookState == 3 || discoveryActive && r.discoveryState == 3 {
			r.motionFailure = r.message
		}
		if r.capture != nil {
			r.capture.Event(r.serial, "stop", map[string]any{"sequence": r.commandSequence, "reason": r.message, "unconfirmed": r.stopUnconfirmed})
		}
		r.flushCommandFaults()
	}()
	r.moving = false
	r.goalHeight = nil
	r.routeGaits = nil
	r.blockedRouteScan = time.Time{}
	r.localRouteOrigin = nil
	r.strictMeasuredFloor = false
	r.forwardOrigin = nil
	if r.lookTurn != nil && r.lookState != 2 {
		r.lookState = 3
	}
	r.lookTurn = nil
	if r.discoveryMove != nil && r.discoveryState != 2 {
		r.discoveryState = 3
	}
	r.discoveryMove = nil
	r.departure = nil
	r.route = nil
	r.preview = nil
	if err := r.command(pb.UnitreeCommand_UNITREE_COMMAND_STOP, 0, 0); err != nil {
		r.message = stopUnconfirmedMessage
		r.stopUnconfirmed = true
		r.motionRecoveryAllowed = false
		if lookActive {
			r.lookState = 3
		}
		if discoveryActive {
			r.discoveryState = 3
		}
		return errors.New(r.message)
	}
	r.stopUnconfirmed = false
	r.lastStopAt = time.Now()
	return nil
}
func (r *SiteRobot) stepLocked(now time.Time) {
	if r.manualGuard != nil {
		if err := r.manualGuard(); err != nil {
			r.message = err.Error()
			r.stopLocked()
			return
		}
	}
	if r.routeGuard != nil {
		if err := r.checkArrivalLeg(now); err != nil {
			r.message = err.Error()
			r.stopLocked()
			return
		}
		if err := r.routeGuard(); err != nil {
			r.message = err.Error()
			r.stopLocked()
			return
		}
	}
	var fault error
	observationLoss := false
	switch {
	case r.ctx.Err() != nil || r.closed:
		fault = errors.New("Robot connection closed.")
	case now.Sub(r.heartbeat) > 600*time.Millisecond:
		fault = errors.New(MovementLeaseLostMessage)
	case now.Sub(r.started) > 30*time.Second:
		fault = errors.New("The 30-second movement limit was reached.")
	case r.frame == "" && r.localRouteOrigin == nil && r.lookTurn == nil && r.discoveryMove == nil:
		fault = errors.New("Align Go2 with this site again.")
	default:
		fault = r.observed.Ready(now)
		observationLoss = fault != nil
	}
	if fault != nil {
		r.message = fault.Error()
		if observationLoss {
			r.stopForReplanLocked()
		} else {
			r.stopLocked()
		}
		return
	}
	if r.discoveryMove != nil {
		r.stepDiscoveryLocked(now)
		return
	}
	if r.lookTurn != nil {
		r.stepLookLocked(now)
		return
	}
	p := r.observed.Pose.Position
	if !r.checkForwardProgressLocked() {
		return
	}
	origin := r.alignment.Origin
	if r.localRouteOrigin != nil {
		origin = *r.localRouteOrigin
	}
	if p.Distance(origin) > sitenav.MaxDistance {
		r.message = "Align Go2 again before moving farther."
		r.stopLocked()
		return
	}
	if r.goalHeight != nil {
		if err := r.checkGoalHeight(r.goal, *r.goalHeight); err != nil {
			r.message = err.Error()
			r.stopLocked()
			return
		}
	}
	if r.roomTrip != nil && (p.Distance(r.goal) < .08 || !r.roomTrip.arrived.IsZero()) {
		r.stepRoomVisitLocked(now)
		return
	}
	if p.Distance(r.goal) < .08 {
		r.message = "Arrived"
		r.stopLocked()
		return
	}
	if !r.blockedRouteScan.IsZero() {
		if r.observed.CloudAt.After(r.blockedRouteScan) {
			r.replanLocked(r.navigationGridLocked(r.departure), p)
		}
		return
	}
	if !r.advanceRouteLocked() {
		return
	}
	if len(r.route) == 0 {
		r.message = "Route unavailable."
		r.stopLocked()
		return
	}
	grid := r.navigationGridLocked(r.departure)
	gait := r.currentRouteGait()
	if !gait.transition(grid, p, r.observed.Pose.Yaw, r.route[0]) {
		r.replanLocked(grid, p)
		return
	}
	travelYaw := r.observed.Pose.Yaw + gait.offset()
	speed, turn := sitenav.Velocity(p, travelYaw, r.route[0])
	forward, lateral := gait.axes(speed)
	speed = math.Hypot(forward, lateral)
	// Check the stopping horizon as well as the full planned segment.
	if turn != 0 {
		braking := sitenav.TurnStoppingAngle
		if r.arrivalLeg != nil {
			braking += math.Abs(turn) * sitenav.SupervisedArrivalMaxAge.Seconds()
		}
		stopYaw := r.observed.Pose.Yaw + math.Copysign(braking, turn)
		if !grid.Turn(p, r.observed.Pose.Yaw, stopYaw) {
			r.replanLocked(grid, p)
			return
		}
	}
	if speed > 0 {
		horizon := grid.StoppingDistance(forward, lateral)
		if r.arrivalLeg != nil {
			horizon += speed * sitenav.SupervisedArrivalMaxAge.Seconds()
		}
		look := sitenav.Point{X: p.X + math.Cos(travelYaw)*horizon, Y: p.Y + math.Sin(travelYaw)*horizon}
		if !grid.Sweep(p, look, r.observed.Pose.Yaw) {
			r.replanLocked(grid, p)
			return
		}
	}
	if speed > 0 && r.forwardOrigin == nil {
		pose := r.observed.Pose
		r.forwardOrigin = &pose
	} else if turn != 0 {
		r.forwardOrigin = nil
	}
	r.navigationCommands = append(r.navigationCommands, siteNavigationCommand{At: now, Pose: r.observed.Pose, Forward: forward, Lateral: lateral, Yaw: turn})
	if len(r.navigationCommands) > 100 {
		r.navigationCommands = r.navigationCommands[len(r.navigationCommands)-100:]
	}
	if err := r.commandAxes(pb.UnitreeCommand_UNITREE_COMMAND_MOVE, forward, lateral, turn); err != nil {
		r.message = siteCommandFailure("Movement command", err)
		r.stopLocked()
	}
}

func (r *SiteRobot) Align(sequence uint64, frame string, x, z, floor, yaw float64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	p := sitenav.Point{X: x, Y: -z}
	if r.closed || r.ctx.Err() != nil || len(frame) == 0 || len(frame) > 200 || !p.Valid() || math.IsNaN(yaw) || math.IsInf(yaw, 0) || math.IsNaN(floor) || math.IsInf(floor, 0) || math.Abs(floor) > 1000 {
		return errors.New("Invalid site alignment.")
	}
	if !sitenav.Fresh(r.observed.Pose.Received, time.Now()) {
		return errors.New("Wait for a live Go2 pose before aligning.")
	}
	r.alignment = sitenav.Alignment{Origin: r.observed.Pose.Position, Site: p, Rotation: yaw - r.observed.Pose.Yaw}
	r.frame = frame
	r.floorY = floor
	r.captureAlignedFloor(time.Now())
	r.preview = nil
	r.clearMotionFailureLocked()
	r.message = "Aligned to this site using robot odometry."
	return nil
}
func (r *SiteRobot) Destination(sequence uint64, frame string, x, z float64, move bool) error {
	return r.siteDestination(sequence, frame, x, z, nil, move, nil)
}

func (r *SiteRobot) SurfaceDestination(sequence uint64, frame string, x, z, height float64, move bool) error {
	return r.siteDestination(sequence, frame, x, z, &height, move, nil)
}

// GuardedSurfaceDestination uses the native route planner with a supervisor
// checked at acceptance and every subsequent movement tick.
func (r *SiteRobot) GuardedSurfaceDestination(sequence uint64, frame string, x, z, height float64, guard func() error) error {
	if guard == nil {
		return errors.New("Route supervisor unavailable.")
	}
	return r.siteDestination(sequence, frame, x, z, &height, true, guard)
}

func (r *SiteRobot) siteDestination(sequence uint64, frame string, x, z float64, height *float64, move bool, guard func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.siteDestinationLocked(sequence, frame, x, z, height, move, guard)
}

func (r *SiteRobot) siteDestinationLocked(sequence uint64, frame string, x, z float64, height *float64, move bool, guard func() error) error {
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	r.commandSequence = sequence
	r.roomStopsReached = 0
	if guard != nil {
		if r.roundedScan() {
			if err := r.observed.SupervisedArrivalReady(time.Now()); err != nil {
				return err
			}
		}
		if err := guard(); err != nil {
			return err
		}
	}
	err := r.planDestinationLocked(frame, x, z, move, guard != nil, height)
	if err == nil {
		r.routeGuard = guard
		if guard != nil && r.roundedScan() {
			r.arrivalLeg = &arrivalLeg{last: r.observed.Pose.Position}
		}
	}
	return err
}

func (r *SiteRobot) destinationLocked(frame string, x, z float64, move bool) error {
	return r.destinationWithPolicyLocked(frame, x, z, move, false)
}

func (r *SiteRobot) destinationWithPolicyLocked(frame string, x, z float64, move, strict bool) error {
	return r.planDestinationLocked(frame, x, z, move, strict, nil)
}

func (r *SiteRobot) checkGoalHeight(goal sitenav.Point, height float64) error {
	if r.observed.Grid.HasRamp() {
		z, ok := r.observed.Grid.MeasuredHeight(goal)
		if ok && r.alignedFloor != nil && math.Abs(height-r.roomHeight(z)) < .08 {
			return nil
		}
		return errors.New("Choose a destination on the measured ramp or landing.")
	}
	if math.Abs(height-r.roomHeight(r.observed.FloorHeight)) < .15 {
		return nil
	}
	return errors.New("Choose a destination on the current floor.")
}

func (r *SiteRobot) planDestinationLocked(frame string, x, z float64, move, strict bool, height *float64) error {
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	if r.closed || r.ctx.Err() != nil || frame == "" || !strings.EqualFold(r.frame, frame) {
		return errors.New("Align Go2 with this site first.")
	}
	p := sitenav.Point{X: x, Y: -z}
	return r.planRouteLocked(r.alignment, p, move, strict, height)
}

// LocalDestination accepts a point on the live odometry grid. An order from an
// earlier map cannot become a room goal after a match or an odometry reset.
func (r *SiteRobot) LocalDestination(sequence, epoch uint64, goal sitenav.Point, move bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence || r.closed || r.ctx.Err() != nil || r.frame != "" || epoch != r.poseEpoch {
		return ErrLocalMapChanged
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	r.preview = nil
	r.localRouteOrigin = nil
	if err := r.observed.ManualNavigationGrid().CheckLocalDestination(goal, r.allowUnobservedFloor); err != nil {
		return err
	}
	return r.planRouteLocked(sitenav.Alignment{}, goal, move, false, nil)
}

func (r *SiteRobot) planRouteLocked(alignment sitenav.Alignment, p sitenav.Point, move, strict bool, height *float64) (result error) {
	if r.capture != nil {
		defer func() {
			event := map[string]any{"sequence": r.commandSequence, "siteTarget": p, "odometryTarget": alignment.ToRobot(p), "move": move, "frame": r.frame}
			if result != nil {
				event["reason"] = result.Error()
			} else {
				event["route"] = r.preview
			}
			r.capture.Event(r.serial, "route", event)
		}()
	}
	if time.Since(r.heartbeat) > 600*time.Millisecond {
		return ErrOperatorLease
	}
	if err := r.observed.Ready(time.Now()); err != nil {
		return err
	}
	if !p.Valid() {
		return errors.New("Invalid destination.")
	}
	r.localRouteOrigin = nil
	goal := alignment.ToRobot(p)
	if height != nil {
		if err := r.checkGoalHeight(goal, *height); err != nil {
			return err
		}
	}
	r.strictMeasuredFloor = strict
	defer func() {
		if !r.moving {
			r.strictMeasuredFloor = false
		}
	}()
	r.preview = nil
	r.departure = r.departureLocked(time.Now())
	grid := r.navigationGridLocked(r.departure)
	pose := r.observed.Pose
	path, gaits, err := planRoute(grid, pose, goal, r.frame == "" || height != nil, false)
	if err != nil {
		r.departure = nil
		return err
	}
	arrivalYaw := routeArrivalYaw(path, gaits, pose.Yaw)
	// The fixed departure allowance must never authorize hidden floor at a goal.
	if err := r.navigationGridLocked(nil).PoseClearanceError(goal, arrivalYaw, "the destination"); err != nil {
		r.departure = nil
		return err
	}
	if move && r.observed.TrackSupervisedArrival && r.roundedScan() {
		if !strict || height == nil {
			r.departure = nil
			return errors.New("Rounded LiDAR requires a supervised floor selection.")
		}
		if err := verifyShortPath(path); err != nil {
			r.departure = nil
			return err
		}
		if err := r.observed.SupervisedArrivalReady(time.Now()); err != nil {
			r.departure = nil
			return err
		}
	}
	r.lastRouteRequest = &siteRouteRequest{At: time.Now(), Pose: r.observed.Pose, Alignment: alignment, SiteTarget: p, OdometryTarget: goal, Route: append([]sitenav.Point(nil), path...), Move: move}
	r.navigationCommands = nil
	r.preview = path
	r.routeOrigin = r.observed.Pose.Position
	r.forwardOrigin = nil
	r.goal = goal
	r.clearMotionFailureLocked()
	r.message = "Route ready"
	if move {
		if r.frame == "" {
			origin := pose.Position
			r.localRouteOrigin = &origin
		}
		r.routeGaits = gaits
		r.goalHeight = height
		r.route = append([]sitenav.Point(nil), path[1:]...)
		r.moving = true
		r.started = time.Now()
		r.message = "Moving"
	}
	return nil
}
func (r *SiteRobot) Stop(sequence uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return
	}
	r.commandSequence = sequence
	r.motionRecoveryAllowed = false
	r.message = "Stopped"
	r.stopLocked()
}
func (r *SiteRobot) Close() { r.cancel(); <-r.done }

// Retire drains shutdown before fencing all commands, including late Stop calls
// captured by an expired desktop handle. A replacement performs its own Stop.
func (r *SiteRobot) Retire() {
	r.Close()
	r.mu.Lock()
	r.retired = true
	r.mu.Unlock()
}

func (r *SiteRobot) SetUnderBodyAllowance(sequence uint64, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	if r.closed || r.ctx.Err() != nil {
		return errors.New("Robot connection closed.")
	}
	// Repeated desktop settings do not take ownership of an active chat goal.
	// A real policy change still supersedes it and requires acknowledged Stop.
	if r.intentActive && r.underBodyAllowance == enabled {
		return nil
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	r.underBodyAllowance = enabled
	r.preview = nil
	r.route = nil
	r.departure = nil
	r.localizations = nil
	r.message = "Departure allowance changed. Choose a destination to preview its route."
	return nil
}

func (r *SiteRobot) SetAllowUnobservedFloor(sequence uint64, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	if r.closed || r.ctx.Err() != nil {
		return errors.New("Robot connection closed.")
	}
	// Repeated desktop settings do not take ownership of an active chat goal.
	// A real policy change still supersedes it and requires acknowledged Stop.
	if r.intentActive && r.allowUnobservedFloor == enabled {
		return nil
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	r.allowUnobservedFloor = enabled
	r.preview = nil
	r.route = nil
	r.departure = nil
	r.localizations = nil
	r.message = "Supervised navigation changed. Choose a destination to preview its route."
	return nil
}

func (r *SiteRobot) departureLocked(now time.Time) *sitenav.Departure {
	if !r.underBodyAllowance {
		return nil
	}
	return r.observed.Departure(now)
}

// Never use this planning-only grid as measured evidence for localization.
func (r *SiteRobot) navigationGridLocked(departure *sitenav.Departure) (grid sitenav.Grid) {
	defer func() {
		if r.doorwayCorridor != nil && r.doorwaySequence == r.commandSequence && r.intentActive {
			grid = grid.WithCorridor(*r.doorwayCorridor)
		}
	}()
	// Camera-derived destinations require measured floor throughout execution,
	// including replans; operator allowances apply only to manual navigation.
	if r.strictMeasuredFloor {
		return r.observed.Grid
	}
	grid = r.observed.ManualNavigationGrid()
	if r.allowUnobservedFloor {
		return grid.WithUnobservedFloor(r.observed.Pose.Position)
	}
	return grid.WithDeparture(departure)
}

func (r *SiteRobot) SetArrivalTiming(sequence uint64, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sequence <= r.commandSequence {
		return errors.New("This robot order was superseded.")
	}
	if r.closed || r.ctx.Err() != nil {
		return errors.New("Robot connection closed.")
	}
	// Repeated desktop settings do not take ownership of an active chat goal.
	// A real policy change still supersedes it and requires acknowledged Stop.
	if r.intentActive && r.observed.AllowArrivalTime == enabled {
		return nil
	}
	r.commandSequence = sequence
	if r.moving || r.stopUnconfirmed {
		if err := r.stopLocked(); err != nil {
			return err
		}
	}
	r.preview = nil
	r.route = nil
	r.localizations = nil
	r.typedCloudSequence++
	r.observed.SetArrivalTiming(enabled)
	r.fusionTracker = sitenav.PoseTracker{}
	r.message = "Timing mode changed. Waiting for a new scan."
	return nil
}

func (r *SiteRobot) Snapshot() SiteRobotSnapshot { return r.snapshot(true, false) }

// Status is for Linux jobs and never renews the operator lease.
func (r *SiteRobot) Status() SiteRobotSnapshot           { return r.snapshot(false, false) }
func (r *SiteRobot) LocalMapSnapshot() SiteRobotSnapshot { return r.snapshot(true, true) }
func (r *SiteRobot) snapshot(renew, includeMap bool) SiteRobotSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if now.Sub(r.heartbeat) > 600*time.Millisecond {
		r.motionRecoveryAllowed = false
	}
	if renew {
		r.heartbeat = now
	}
	s := SiteRobotSnapshot{Frame: r.frame, Message: r.message, LastMotionFailure: r.motionFailure, Pose: sitenav.Fresh(r.observed.Pose.Received, now) && !r.closed, Aligned: r.frame != "", Moving: r.moving, FloorY: r.roomHeight(r.observed.FloorHeight)}
	s.OperatorLeaseExpired = now.Sub(r.heartbeat) > 600*time.Millisecond
	s.StopUnconfirmed = r.stopUnconfirmed
	s.CommandSequence = r.commandSequence
	s.RoomStopsReached = r.roomStopsReached
	s.Odometry, s.OdometryEpoch = r.observed.Pose, r.poseEpoch
	s.PoseReceivedAgeMS = observationAgeMS(r.observed.Pose.Received, now)
	s.PoseCaptureAgeMS = observationAgeMS(r.observed.Pose.Captured, now)
	s.ScanAgeMS = observationAgeMS(r.observed.CloudAt, now)
	s.LastCloudProcessingMS = r.lastCloudProcessingMS
	s.LastObservationLockWaitMS = r.lastObservationLockWaitMS
	s.LastObservationTopic = r.lastObservationTopic
	s.CoalescedCloudObservations = r.coalescedCloudObservations
	s.CoalescedJointObservations = r.coalescedJointObservations
	s.ObservationPoseQueuePeak = r.observationPoseQueuePeak
	if r.latestObservationFault != nil {
		fault := *r.latestObservationFault
		fault.PoseAgeMS = copyObservationAge(fault.PoseAgeMS)
		fault.CaptureAgeMS = copyObservationAge(fault.CaptureAgeMS)
		s.LatestObservationFault = &fault
	}
	s.ControlWarning = r.controlWarning
	if r.stopUnconfirmed {
		s.ControlWarning = "Go2 did not confirm Stop. Movement is blocked until Stop succeeds."
	}
	// Report terminal stream failures before readiness can replace them with a
	// generic stale-pose message. Deliberate Close/replacement must not reconnect.
	if r.closed || r.ctx.Err() != nil {
		s.Disconnected = r.streamDisconnected
		s.Pose, s.Ready, s.Aligned, s.Moving = false, false, false, false
		if !r.streamDisconnected && !r.stopUnconfirmed {
			s.Message = "Go2 connection closed."
		}
		s.ReadinessMessage = s.Message
		s.IdleReadinessMessage = s.ReadinessMessage
		return s
	}
	if !s.Aligned && s.Pose && !s.Moving && r.commandSequence == r.localizationSequence && len(r.localizations) == 1 {
		candidate := r.localizations[0]
		if candidate.current(r.observed.Pose, now) {
			s.SuggestedFrame = candidate.frame
		}
	}
	s.LookState = r.lookState
	s.DiscoveryState = r.discoveryState
	if r.discoveryDiagnostics != nil {
		diagnostic := *r.discoveryDiagnostics
		s.DiscoveryDiagnostics = &diagnostic
	}
	if r.lookDiagnostics != nil {
		diagnostic := *r.lookDiagnostics
		s.LookDiagnostics = &diagnostic
	}
	if r.g1TrackingDiagnostics != nil {
		diagnostic := *r.g1TrackingDiagnostics
		diagnostic.Grid.Rows = append([]string(nil), diagnostic.Grid.Rows...)
		diagnostic.Grid.Voxels = append([]sitenav.HazardFootprint(nil), diagnostic.Grid.Voxels...)
		diagnostic.Candidates = append([]G1VelocityCandidate(nil), diagnostic.Candidates...)
		for i := range diagnostic.Candidates {
			cells := &diagnostic.Candidates[i].Blocker
			if cells.Occupied != nil {
				cell := *cells.Occupied
				cells.Occupied = &cell
			}
			if cells.MissingFloor != nil {
				cell := *cells.MissingFloor
				cells.MissingFloor = &cell
			}
		}
		s.G1TrackingDiagnostics = &diagnostic
	}
	s.LookDirection = r.lookDirection
	s.ObservationRevision = r.observed.LocalizationRevision()
	if !r.observed.Pose.Captured.IsZero() {
		s.PoseCapturedUnixNanos = r.observed.Pose.Captured.UnixNano()
	}
	if !r.observed.CloudAt.IsZero() {
		s.ScanReceivedUnixNanos = r.observed.CloudAt.UnixNano()
	}
	s.MotionRecoveryAllowed = r.motionRecoveryAllowed && !r.stopUnconfirmed && !r.moving &&
		(r.lookState == 3 || r.discoveryState == 3) && now.Sub(r.heartbeat) <= 600*time.Millisecond
	s.ArrivalTiming = r.observed.AllowArrivalTime
	s.UsingArrivalTiming = r.observed.UsingArrivalTime
	s.TimingUnavailable = r.observed.TimingUnavailable
	s.SupervisedArrival = r.observed.TrackSupervisedArrival
	if s.SupervisedArrival {
		if err := r.observed.SupervisedArrivalReady(now); err == nil {
			s.SupervisedArrivalReady = true
		} else if r.roundedScan() {
			s.SupervisedArrivalWait = err.Error()
		}
	}
	s.UnderBodyAllowance = r.underBodyAllowance
	s.AllowUnobservedFloor = r.allowUnobservedFloor
	measurementErr := r.observed.MeasurementsReady(now)
	if r.manualGuard != nil {
		// In the keyboard panel readiness includes a measured floor. Each
		// particular translation or turn still needs its swept clearance.
		measurementErr = r.observed.Ready(now)
	}
	s.MeasurementsReady = measurementErr == nil && !r.closed && !r.stopUnconfirmed
	switch {
	case r.stopUnconfirmed:
		s.ReadinessMessage = stopUnconfirmedMessage
	case measurementErr != nil:
		s.ReadinessMessage = measurementErr.Error()
	default:
		s.ReadinessMessage = "Fresh Go2 odometry and LiDAR measurements."
	}
	idleErr := r.observed.IdleMeasurementsReady(now)
	switch {
	case r.stopUnconfirmed:
		s.IdleReadinessMessage = stopUnconfirmedMessage
	case r.moving || r.intentActive:
		s.IdleReadinessMessage = "Idle observation tolerance is unavailable while a movement goal is active."
	case idleErr != nil:
		s.IdleReadinessMessage = idleErr.Error()
	default:
		s.IdleMeasurementsReady = true
		s.IdleReadinessMessage = s.ReadinessMessage
		if !s.MeasurementsReady {
			s.IdleReadinessMessage = "Idle observations are available with older odometry; movement still requires fresh odometry."
		}
	}
	s.ScanReady = (r.observed.SurfaceReady(now) == nil || r.observed.LocalizationReady(now) == nil) && !r.closed && !r.stopUnconfirmed
	if includeMap && !s.Aligned {
		// Keep the last measured grid legible during telemetry delays. A pose
		// discontinuity clears the grid; only fresh observations accept orders.
		s.LocalMap = r.localNavigationMap()
		s.LocalMap.Navigable = r.observed.Ready(now) == nil && !r.stopUnconfirmed && len(s.LocalMap.Cells) != 0
	}
	if err := r.observed.Ready(now); err == nil {
		s.HazardsReady = s.Aligned
		if s.HazardsReady {
			for _, h := range r.observed.Grid.HazardFootprints() {
				p := r.alignment.ToSite(h.Position)
				s.Hazards = append(s.Hazards, SiteRobotHazard{X: p.X, Z: -p.Y, Size: h.Size, Yaw: r.alignment.Rotation, Drop: h.Drop, HeightAboveFloorMetres: h.HeightAboveFloorMetres})
			}
		}
		s.Ready = s.Aligned && !r.closed && !r.stopUnconfirmed
		if s.Ready && !r.moving {
			departure := r.departureLocked(now)
			if err := r.navigationGridLocked(departure).PoseClearanceError(r.observed.Pose.Position, r.observed.Pose.Yaw, "Go2"); err != nil {
				s.Ready = false
				s.Message = err.Error()
			}
		}
	} else if !r.moving {
		s.Message = err.Error()
	}
	if !s.Aligned && s.Pose && !s.ScanReady && !r.moving {
		if err := r.observed.LocalizationReady(now); err != nil {
			s.Message = err.Error()
		}
	}
	if r.stopUnconfirmed {
		s.Message = stopUnconfirmedMessage
	} else if r.motionFailure != "" && (r.lookState == 3 || r.discoveryState == 3) {
		s.Message = r.motionFailure
	}
	if (s.Pose || s.IdleMeasurementsReady) && s.Aligned {
		p := r.alignment.ToSite(r.observed.Pose.Position)
		s.X = p.X
		s.Z = -p.Y
		s.Yaw = r.observed.Pose.Yaw + r.alignment.Rotation
	}
	if sitenav.Fresh(r.observed.JointsAt, now) {
		s.Joints = append([]float64(nil), r.observed.Joints...)
		s.JointsAtUnixNanos = r.observed.JointsAt.UnixNano()
	}
	path := r.preview
	if r.moving {
		path = append([]sitenav.Point{r.observed.Pose.Position}, r.route...)
		if trip := r.roomTrip; trip != nil {
			for _, p := range trip.plan.Path[trip.plan.ends[r.roomStopsReached]+1:] {
				path = append(path, r.alignment.ToRobot(p))
			}
		}
	}
	if !s.Aligned && (!r.moving || r.localRouteOrigin != nil) {
		if s.LocalMap != nil {
			s.LocalMap.Route = append([]sitenav.Point(nil), path...)
		}
		return s
	}
	for _, p := range path {
		s.Route = append(s.Route, r.alignment.ToSite(p))
		if r.observed.Grid.HasRamp() {
			height := s.FloorY
			if z, ok := r.observed.Grid.MeasuredHeight(p); ok {
				height = r.roomHeight(z)
			}
			s.RouteHeights = append(s.RouteHeights, height)
		}
	}
	return s
}
