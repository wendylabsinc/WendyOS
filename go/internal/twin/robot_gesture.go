package twin

import (
	"context"
	"errors"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Never acquire, prepare, replace or renew a controller for a gesture. A
// released operator can leave a passive observer running. Wait for any old
// handle requests to drain and refuse active jobs, including between steps.
func (s *Server) gestureIdle(serial string, reserved bool) bool {
	if !s.openMu.TryLock() {
		return false
	}
	defer s.openMu.Unlock()
	s.mu.Lock()
	busy := s.manual[serial] != nil || (!reserved && len(s.commandSetups[serial]) != 0)
	for _, owner := range s.robots {
		if owner.serial == serial {
			busy = true
		}
	}
	session := s.observers[serial]
	s.mu.Unlock()
	if busy || session == nil {
		return !busy
	}
	if !session.operatorMu.TryLock() {
		return false
	}
	defer session.operatorMu.Unlock()
	if _, ok := session.robot.(robotCommander); !ok {
		return false
	}
	state := session.robot.Status()
	if state.Moving || state.Disconnected || state.StopUnconfirmed {
		return false
	}
	return session.jobsIdle()
}

func (session *robotSession) jobsIdle() bool {
	if controller, ok := session.robot.(robotCommander); ok && controller.CommandActive() {
		return false
	}
	session.searchMu.Lock()
	searching := session.searchState == "searching"
	session.searchMu.Unlock()
	session.findMu.Lock()
	finding := session.find.State == "searching"
	session.findMu.Unlock()
	session.tasksMu.Lock()
	run := session.tasks
	session.tasksMu.Unlock()
	if run != nil {
		select {
		case <-run.done:
		default:
			return false
		}
	}
	session.commandMu.Lock()
	defer session.commandMu.Unlock()
	for _, receipt := range session.commandReceipts {
		if receipt.result.State == "running" {
			return false
		}
	}
	return !searching && !finding && !session.commandRetired
}

// A gesture uses fresh, stationary sport-state samples and the same motor,
// battery and gateway temperature guard as navigation. It needs no map,
// camera, LiDAR, alignment, controller startup or obstacle mode change.
func (s *Server) checkGesture(ctx context.Context, serial string, guard func() error) (displayMotion, error) {
	stream, err := pb.NewWendyUnitreeRobotServiceClient(s.Conn).Stream(ctx, &pb.UnitreeStreamRequest{
		Serial: serial, Topics: []string{sitenav.PoseTopic},
	})
	if err != nil {
		return displayMotion{}, errors.New("Go2 motion readings are unavailable.")
	}
	var previous displayMotion
	var thermal error
	for {
		packet, err := stream.Recv()
		if err != nil {
			if thermal != nil {
				return displayMotion{}, thermal
			}
			return displayMotion{}, errors.New("Waiting for fresh Go2 motion readings.")
		}
		m, ok := parseDisplayMotion(packet.GetTopic(), time.Now())
		if !ok || m.at.Before(previous.at) || m.received.Before(previous.received) {
			return displayMotion{}, errors.New("Go2 motion readings are missing, stale or out of order.")
		}
		if !m.quiet {
			return displayMotion{}, errors.New("Wait for Go2 to stop moving before requesting a gesture.")
		}
		if m.at.Equal(previous.at) || m.received.Equal(previous.received) {
			continue
		}
		m.quietSince = previous.quietSince
		if m.at.Sub(previous.at) > sitenav.MaxAge || m.received.Sub(previous.received) > sitenav.MaxAge {
			m.quietSince = m.at
		}
		previous = m
		thermal = guard()
		if thermal == nil && m.at.Sub(m.quietSince) >= 500*time.Millisecond {
			return m, nil
		}
	}
}

func (s *Server) invokeGesture(ctx context.Context, q gestureRequest, offer gestureOffer, command pb.UnitreeCommand) *mcp.CallToolResult {
	serial := offer.pair.serial
	ctx, done := s.beginCommandSetup(ctx, serial, true)
	if done == nil {
		return actionResult(409, "Go2 is busy.", "busy")
	}
	defer done()
	if !s.gestureIdle(serial, true) {
		return actionResult(409, "Release the robot controller and wait for Go2 to be idle.", "busy")
	}
	// Re-resolve the exact entity for this request. A cached label, pose or
	// previous app instance never identifies the target of an RPC.
	pair, err := s.gesturePair(ctx, q.Entity)
	if err != nil || pair.serial != serial || !pair.connected || !pair.guarded {
		return actionResult(409, "The Go2 pairing or agent capabilities have changed.", "unavailable")
	}
	// A compact Air can emit lowstate at only 1 Hz. Allow several samples
	// to arrive without extending any individual reading's freshness limit.
	sensing, stopSensing := context.WithTimeout(ctx, 6*time.Second)
	defer stopSensing()
	guard := s.motionGuard(sensing, serial)
	m, err := s.checkGesture(sensing, serial, guard)
	if err != nil {
		return actionResult(409, err.Error(), "not_ready")
	}
	// The Agent could have changed while waiting for stationary readings.
	if current, err := s.gesturePair(sensing, q.Entity); err != nil || current != pair {
		return actionResult(409, "The Go2 pairing or agent capabilities have changed.", "unavailable")
	}
	if err := guard(); err != nil {
		return actionResult(409, err.Error(), "not_ready")
	}
	if !s.gestureIdle(serial, true) {
		return actionResult(409, "Go2 is no longer idle.", "busy")
	}
	now := time.Now()
	if ctx.Err() != nil || !now.Before(offer.expires) || !sitenav.Fresh(m.at, now) || !sitenav.Fresh(m.received, now) {
		return actionResult(409, "The gesture was canceled or its measurements expired.", "stale_gesture")
	}
	call, cancel := context.WithTimeout(ctx, unitree.PostureAckTimeout+500*time.Millisecond)
	defer cancel()
	_, err = pb.NewWendyUnitreeRobotServiceClient(s.Conn).Command(call, &pb.UnitreeCommandRequest{Serial: serial, Command: command})
	result := "acknowledged"
	if err != nil {
		result = status.Code(err).String()
	}
	if s.capture != nil {
		s.capture.Event(serial, "command", map[string]any{
			"sentAt": now, "command": command.String(), "commandId": int32(command), "requestId": q.RequestID, "result": result,
		})
	}
	if status.Code(err) == codes.FailedPrecondition {
		return actionResult(409, "The gateway refused the gesture. Check that Go2 is idle.", "busy")
	}
	if err != nil {
		return actionResult(502, "Go2 did not acknowledge the gesture. Check the robot before issuing another command.", "outcome_unknown")
	}
	return nil
}
