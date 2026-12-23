package services

import (
	"context"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const teleopRobotTimeout = 200 * time.Millisecond

type unitreeMotionLink interface {
	unitreeLink
	Move(context.Context, float64, float64, float64) error
	Stop(context.Context) error
	StandUp(context.Context) error
	LieDown(context.Context) error
	Hello(context.Context) error
}

// UnitreeRobotService never connects a robot or sees its key. It streams robot
// data and sends a small fixed set of commands over the retained paired
// connection. A move expires unless refreshed, so a crashed caller cannot
// leave the robot walking.
type UnitreeRobotService struct {
	pb.UnimplementedWendyUnitreeRobotServiceServer
	pairing  *UnitreeService
	lease    time.Duration
	mu       sync.Mutex
	commands map[string]*robotCommandState
	logger   *zap.Logger
}

type robotCommandState struct {
	generation uint64
	cancelMove context.CancelFunc
	timer      *time.Timer
	expires    time.Time
}

func NewUnitreeRobotService(pairing *UnitreeService, loggers ...*zap.Logger) *UnitreeRobotService {
	logger := zap.NewNop()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	return &UnitreeRobotService{pairing: pairing, lease: unitree.MoveLease,
		commands: make(map[string]*robotCommandState), logger: logger}
}

func (s *UnitreeRobotService) Command(ctx context.Context, req *pb.UnitreeCommandRequest) (_ *pb.UnitreeCommandResponse, rpcErr error) {
	if err := requireUnitreeTransport(ctx); err != nil {
		return nil, err
	}
	if !unitree.ValidSerial(req.GetSerial()) {
		return nil, status.Error(codes.InvalidArgument, "a paired Go2 serial is required")
	}
	started := time.Now()
	var err error
	defer func() {
		level, message := zap.DebugLevel, "Go2 command"
		if rpcErr != nil {
			level, message = zap.ErrorLevel, "Go2 command failed"
		}
		entry := s.logger.Check(level, message)
		if entry == nil {
			return
		}
		transport := "unknown"
		if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
			transport = p.Addr.Network()
		}
		command := req.GetCommand().String()
		if req.GetCommand() == pb.UnitreeCommand(unitree.CommandBark) {
			command = "UNITREE_COMMAND_BARK"
		} else if req.GetCommand() == pb.UnitreeCommand(unitree.CommandShortForward) {
			command = "UNITREE_COMMAND_SHORT_FORWARD"
		}
		// The RPC maps several robot errors to Unavailable. Keep the original
		// error for diagnostics when the command reached the link.
		cause := err
		if cause == nil {
			cause = rpcErr
		}
		entry.Write(zap.Time("started", started), zap.Duration("duration", time.Since(started)),
			zap.String("command", command), zap.String("serial", req.GetSerial()), zap.String("transport", transport),
			zap.Float64("forward", req.GetForward()), zap.Float64("lateral", req.GetLateral()),
			zap.Float64("yaw", req.GetYaw()), zap.Error(cause))
	}()
	shortForward := req.GetCommand() == pb.UnitreeCommand(unitree.CommandShortForward)
	move := shortForward || req.GetCommand() == pb.UnitreeCommand_UNITREE_COMMAND_MOVE
	if shortForward && (req.GetForward() <= 0 || req.GetLateral() != 0 || req.GetYaw() != 0) {
		return nil, status.Error(codes.InvalidArgument, "short forward commands require positive forward velocity only")
	}
	if move && !unitree.ValidMotion(req.GetForward(), req.GetLateral(), req.GetYaw()) {
		return nil, status.Error(codes.InvalidArgument, "Go2 velocity outside limits")
	}
	link, err := s.link(ctx, req.GetSerial())
	if err != nil {
		return nil, err
	}

	// Sound is not a motion command: leave any pending move expiry armed.
	if req.GetCommand() == pb.UnitreeCommand(unitree.CommandBark) {
		speaker, ok := link.(interface{ Bark(context.Context) error })
		if !ok {
			return nil, status.Error(codes.Unimplemented, "this robot connection cannot play sound")
		}
		barkCtx, cancel := context.WithTimeout(ctx, unitree.BarkTimeout)
		defer cancel()
		if err = speaker.Bark(barkCtx); err != nil {
			return nil, status.Error(codes.Unavailable, "Go2 did not play the bark: "+err.Error())
		}
		return &pb.UnitreeCommandResponse{}, nil
	}

	timeout := teleopRobotTimeout
	switch req.GetCommand() {
	case pb.UnitreeCommand_UNITREE_COMMAND_STAND_UP, pb.UnitreeCommand_UNITREE_COMMAND_LIE_DOWN, pb.UnitreeCommand_UNITREE_COMMAND_HELLO, pb.UnitreeCommand_UNITREE_COMMAND_SET_OBSTACLE_AVOIDANCE:
		timeout = unitree.PostureAckTimeout
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var moveCancel context.CancelFunc
	if move {
		moveCancel = cancel
	}
	gen := s.beginCommand(req.GetSerial(), moveCancel)
	var expires time.Time
	switch req.GetCommand() {
	case pb.UnitreeCommand_UNITREE_COMMAND_MOVE, pb.UnitreeCommand(unitree.CommandShortForward):
		if req.GetForward() != 0 || req.GetLateral() != 0 || req.GetYaw() != 0 {
			lease := s.lease
			if shortForward {
				lease = min(lease, unitree.ShortForwardLease)
			}
			expires = time.Now().Add(lease)
		}
		err = link.Move(commandCtx, req.GetForward(), req.GetLateral(), req.GetYaw())
	case pb.UnitreeCommand_UNITREE_COMMAND_STOP:
		err = link.Stop(commandCtx)
	case pb.UnitreeCommand_UNITREE_COMMAND_STAND_UP:
		err = link.StandUp(commandCtx)
	case pb.UnitreeCommand_UNITREE_COMMAND_LIE_DOWN:
		err = link.LieDown(commandCtx)
	case pb.UnitreeCommand_UNITREE_COMMAND_HELLO:
		err = link.Hello(commandCtx)
	case pb.UnitreeCommand_UNITREE_COMMAND_SET_OBSTACLE_AVOIDANCE:
		// A failed stop must never be followed by a mode change.
		err = link.Stop(commandCtx)
		if err == nil {
			if configurable, ok := link.(interface {
				SetObstacleAvoidance(context.Context, bool) error
			}); ok {
				err = configurable.SetObstacleAvoidance(commandCtx, req.GetObstacleAvoidanceEnabled())
			} else {
				return nil, status.Error(codes.Unimplemented, "this robot connection cannot configure obstacle avoidance")
			}
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "unknown Go2 command")
	}
	if err == nil && !s.finishCommand(req.GetSerial(), gen, expires, link) {
		err = context.Canceled
	}
	if err != nil {
		if move {
			stopRobot(link)
		}
		return nil, status.Error(codes.Unavailable, "robot did not acknowledge the command")
	}
	if req.GetCommand() == pb.UnitreeCommand_UNITREE_COMMAND_STOP {
		// The twin learns the lease capability from its normal setup Stop.
		_ = grpc.SetHeader(ctx, metadata.Pairs(unitree.ShortForwardCapability, "1"))
	}
	return &pb.UnitreeCommandResponse{}, nil
}

type unitreeStreamLink interface {
	unitreeLink
	Subscribe(topics []string, video bool) (<-chan unitree.TopicMessage, <-chan unitree.VideoFrame, func(), error)
}

func (s *UnitreeRobotService) Stream(req *pb.UnitreeStreamRequest, stream grpc.ServerStreamingServer[pb.UnitreeStreamMessage]) error {
	ctx := stream.Context()
	if err := requireUnitreeTransport(ctx); err != nil {
		return err
	}
	if !unitree.ValidSerial(req.GetSerial()) {
		return status.Error(codes.InvalidArgument, "a paired Go2 serial is required")
	}
	for _, topic := range req.GetTopics() {
		if !unitree.ValidTopic(topic) {
			return status.Error(codes.InvalidArgument, "invalid Go2 topic name")
		}
	}
	paired, err := s.pairedLink(ctx, req.GetSerial())
	if err != nil {
		return err
	}
	link, ok := paired.(unitreeStreamLink)
	if !ok {
		return status.Error(codes.Unavailable, "paired Go2 cannot stream")
	}
	messages, video, cancel, err := link.Subscribe(req.GetTopics(), req.GetVideo())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	defer cancel()
	for {
		var out *pb.UnitreeStreamMessage
		select {
		case <-ctx.Done():
			return nil
		case <-link.Done():
			return status.Error(codes.Unavailable, "Go2 disconnected")
		case m := <-messages:
			out = &pb.UnitreeStreamMessage{Kind: &pb.UnitreeStreamMessage_Topic{Topic: &pb.UnitreeTopicMessage{
				Topic: m.Topic, Data: m.Data, Binary: m.Binary, ReceivedUnixNanos: m.Received.UnixNano()}}}
		case f := <-video:
			out = &pb.UnitreeStreamMessage{Kind: &pb.UnitreeStreamMessage_Video{Video: &pb.UnitreeVideoFrame{
				Annexb: f.AnnexB, RtpTimestamp: f.RTPTimestamp, ReceivedUnixNanos: f.Received.UnixNano()}}}
		}
		if err := stream.Send(out); err != nil {
			return err
		}
	}
}

func (s *UnitreeRobotService) link(ctx context.Context, serial string) (unitreeMotionLink, error) {
	paired, err := s.pairedLink(ctx, serial)
	if err != nil {
		return nil, err
	}
	link, ok := paired.(unitreeMotionLink)
	if !ok {
		return nil, status.Error(codes.Unavailable, "paired Go2 is not connected")
	}
	return link, nil
}

// pairedLink returns the retained connection after the pairing-owner check,
// which applies even when the common listener's scope enforcement is in
// grace/off mode.
func (s *UnitreeRobotService) pairedLink(ctx context.Context, serial string) (unitreeLink, error) {
	if !s.pairing.opMu.TryLock() {
		return nil, status.Error(codes.Unavailable, "pairing is changing; try again")
	}
	defer s.pairing.opMu.Unlock()
	if err := s.pairing.authorize(ctx); err != nil {
		return nil, err
	}
	s.pairing.mu.RLock()
	defer s.pairing.mu.RUnlock()
	var link unitreeLink
	if session := s.pairing.sessions[serial]; session != nil {
		link = session.link
	}
	if link == nil || !link.Connected() {
		return nil, status.Error(codes.Unavailable, "paired Go2 is not connected")
	}
	return link, nil
}

// Keep the last successful move's timer armed during dispatch. A blocked or
// failing renewal must not give the robot additional time to walk.
func (s *UnitreeRobotService) beginCommand(serial string, cancelMove context.CancelFunc) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.commands[serial]
	if state == nil {
		state = &robotCommandState{}
		s.commands[serial] = state
	}
	if state.cancelMove != nil {
		state.cancelMove()
	}
	state.cancelMove = cancelMove
	state.generation++
	return state.generation
}

func (s *UnitreeRobotService) finishCommand(serial string, gen uint64, expires time.Time, link unitreeMotionLink) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.commands[serial]
	if state.generation != gen {
		return false
	}
	state.cancelMove = nil
	now := time.Now()
	if !expires.IsZero() && (!now.Before(expires) || (state.timer != nil && !now.Before(state.expires))) {
		return false
	}
	if state.timer != nil {
		state.timer.Stop()
		state.timer = nil
	}
	state.expires = expires
	if !expires.IsZero() {
		var timer *time.Timer
		timer = time.AfterFunc(time.Until(expires), func() {
			s.mu.Lock()
			if state.timer != timer {
				s.mu.Unlock()
				return
			}
			state.timer = nil
			if state.cancelMove != nil {
				state.cancelMove()
				state.cancelMove = nil
				state.generation++
			}
			s.mu.Unlock()
			stopRobot(link)
			s.logger.Debug("Go2 move lease expired", zap.Uint64("generation", gen))
		})
		state.timer = timer
	}
	return true
}

func stopRobot(link unitreeMotionLink) {
	ctx, cancel := context.WithTimeout(context.Background(), teleopRobotTimeout)
	defer cancel()
	_ = link.Stop(ctx)
}
