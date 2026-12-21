package twin

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

const manualIdle = time.Minute

// Keep this observer outside the handles and observers used for maps,
// autonomous commands and tasks. A display or status read never acquires it.
type manualObserver struct {
	id      string
	session *robotSession
	cancel  context.CancelFunc
	guard   func() error

	// Protected by Server.mu. Status polls never extend this deadline.
	deadline time.Time
	timer    *time.Timer
	stepping bool
	stopped  bool
	stops    int
}

type manualObservationReply struct {
	State         string                      `json:"state"`
	Message       string                      `json:"message"`
	ManualSession string                      `json:"manual_session"`
	IdleSeconds   int                         `json:"idle_seconds"`
	Snapshot      twinrobot.SiteRobotSnapshot `json:"snapshot"`
}

func (q robotCommandRequest) manualAction() bool {
	return q.Action == "observe_manual" || q.Action == "release_manual" || q.Action == "manual_step"
}

func (q robotCommandRequest) manualOrder() twinrobot.Command {
	return twinrobot.Command{Action: q.Step, Degrees: q.Degrees, DistanceMeters: q.DistanceMeters}
}

func validateManualRequest(q robotCommandRequest) error {
	if !unitree.ValidSerial(q.Serial) {
		return errors.New("invalid robot serial")
	}
	expected := robotCommandRequest{Action: q.Action, Serial: q.Serial}
	if q.Action != "observe_manual" {
		if q.ManualSession == "" {
			return errors.New("select the current manual session")
		}
		expected.ManualSession = q.ManualSession
	}
	if q.Action == "manual_step" {
		if !q.Confirmed || len(q.RequestID) < 8 || len(q.RequestID) > 80 ||
			strings.TrimSpace(q.RequestID) != q.RequestID || strings.ContainsFunc(q.RequestID, unicode.IsControl) {
			return errors.New("each manual step requires confirmation and a request ID")
		}
		expected.Confirmed, expected.RequestID, expected.Step = true, q.RequestID, q.Step
		if !q.manualOrder().ValidManualStep() {
			return errors.New("choose one 0.25 m step or one 15 degree turn")
		}
		expected.Degrees, expected.DistanceMeters = q.Degrees, q.DistanceMeters
	}
	if q != expected {
		return errors.New("unexpected manual control arguments")
	}
	return nil
}

func (s *Server) observeManual(ctx context.Context, serial string) (manualObservationReply, error) {
	var out manualObservationReply
	if s.Conn == nil || s.Context == nil || s.Store == nil {
		return out, errors.New("manual observation is unavailable on this gateway")
	}
	// Drain any open already in progress. The caller's exclusive setup blocks
	// new opens and jobs for this serial, but never blocks an explicit Stop.
	s.openMu.Lock()
	defer s.openMu.Unlock()
	s.mu.Lock()
	previous := s.observers[serial]
	busy := s.manual[serial] != nil
	for _, owner := range s.robots {
		if owner.serial == serial {
			busy = true
		}
	}
	s.mu.Unlock()
	if busy {
		return out, ErrRobotBusy
	}
	if previous != nil {
		if !previous.operatorMu.TryLock() {
			return out, ErrRobotBusy
		}
		defer previous.operatorMu.Unlock()
		v := previous.robot.Status()
		if v.Moving || v.StopUnconfirmed || !previous.jobsIdle() {
			return out, ErrRobotBusy
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	life, cancel := context.WithCancel(s.Context)
	stop := context.AfterFunc(ctx, cancel)
	// Do not subscribe to temperature telemetry before checking the pairing.
	startGuard := sync.OnceValue(func() func() error { return s.motionGuard(life, serial) })
	guard := func() error { return startGuard()() }
	robot, err := twinrobot.OpenManualObserver(life, s.Conn, serial, s.capture, guard)
	stopped := stop()
	if err != nil || !stopped || ctx.Err() != nil || life.Err() != nil {
		cancel()
		if robot != nil {
			robot.Close()
		}
		if err == nil {
			err = context.Canceled
		}
		return out, err
	}
	m := &manualObserver{id: uuid.NewString(), session: &robotSession{serial: serial, robot: robot}, cancel: cancel, guard: startGuard()}
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		cancel()
		robot.Close()
		return out, ctx.Err()
	}
	if s.manual == nil {
		s.manual = make(map[string]*manualObserver)
	}
	s.manual[serial] = m
	m.deadline = time.Now().Add(manualIdle)
	m.timer = time.AfterFunc(manualIdle, func() { s.expireManual(m) })
	s.mu.Unlock()
	return manualObservationReply{
		State: "completed", Message: "Manual observations started. Wait for fresh measurements before stepping.",
		ManualSession: m.id, IdleSeconds: int(manualIdle / time.Second), Snapshot: m.readiness(robot.Status()),
	}, nil
}

func (m *manualObserver) readiness(v twinrobot.SiteRobotSnapshot) twinrobot.SiteRobotSnapshot {
	if v.MeasurementsReady {
		switch {
		case v.StopUnconfirmed, v.Moving, v.Disconnected, !v.Pose:
			v.MeasurementsReady = false
			v.ReadinessMessage = "Wait for a stationary Go2 with fresh odometry and an acknowledged stop."
		default:
			if err := m.guard(); err != nil {
				v.MeasurementsReady = false
				v.ReadinessMessage = err.Error()
			}
		}
	}
	return v
}

func (s *Server) beginManualStep(q robotCommandRequest) (*manualObserver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.manual[q.Serial]
	if m == nil || m.id != q.ManualSession || m.stopped || !time.Now().Before(m.deadline) {
		return nil, actionFailure("session_expired", "Manual session expired. Start observations again.")
	}
	if m.stepping || m.stops != 0 {
		return nil, ErrRobotBusy
	}
	m.stepping = true
	return m, nil
}

func (s *Server) endManualStep(m *manualObserver, completed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.stepping = false
	if completed && !m.stopped {
		m.deadline = time.Now().Add(manualIdle)
		m.timer.Reset(manualIdle)
	}
}

func (s *Server) endManualStop(m *manualObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.stops--
}

func (s *Server) releaseManual(serial, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.manual[serial]
	if m == nil || m.id != id {
		return actionFailure("session_expired", "Manual session expired.")
	}
	return s.closeManualLocked(m)
}

func (s *Server) expireManual(m *manualObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.manual[m.session.serial] != m || s.Context.Err() != nil {
		return
	}
	if remaining := time.Until(m.deadline); remaining > 0 {
		m.timer.Reset(remaining)
		return
	}
	if s.closeManualLocked(m) != nil {
		m.timer.Reset(time.Second)
	}
}

// Release only an idle observer. Never initiate Stop or clear an
// unacknowledged Stop to make a controller available to another session.
func (s *Server) closeManualLocked(m *manualObserver) error {
	if m.stepping || m.stops != 0 {
		return ErrRobotBusy
	}
	v := m.session.robot.Status()
	if v.Moving || v.StopUnconfirmed {
		return errors.New("Confirm Go2 has stopped before releasing manual control.")
	}
	delete(s.manual, m.session.serial)
	m.timer.Stop()
	m.cancel()
	m.session.robot.Close()
	return nil
}
