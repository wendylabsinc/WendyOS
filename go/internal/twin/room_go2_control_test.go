package twin

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type testRoomDriver struct {
	reopenRobot
	robotCommander
	calls          int
	x, z, height   float64
	await, entered chan struct{}
}

func (d *testRoomDriver) CommandActive() bool { return false }

func (d *testRoomDriver) Snapshot() twinrobot.SiteRobotSnapshot {
	if d.await != nil {
		close(d.entered)
		<-d.await
	}
	return d.state
}
func (d *testRoomDriver) GuardedSurfaceDestination(_ uint64, _ string, x, z, height float64, guard func() error) error {
	if err := guard(); err != nil {
		return err
	}
	d.x, d.z, d.height = x, z, height
	d.calls++
	d.state.Moving = true
	return nil
}

func roomControlsFixture(t *testing.T) (*Server, *testRoomDriver, roomControlRequest, string) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	input := room()
	input.Model = []byte("PK\x03\x04model")
	saved, err := store.Put(input)
	if err != nil {
		t.Fatal(err)
	}
	frame, digest, err := store.poseRoomIdentity(saved.Site.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved.LocalizationGeometry = &RoomLocalizationGeometry{Frame: frame, Architecture: []float64{0, 0, 0, 4, 0, 0, 0, 0, -4}}
	store.mu.Lock()
	err = store.write(saved)
	store.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Context: t.Context(), Conn: &controlSensorConn{}}
	s.Handler()
	driver := &testRoomDriver{reopenRobot: reopenRobot{state: twinrobot.SiteRobotSnapshot{Frame: frame, Ready: true, Pose: true, Aligned: true, MeasurementsReady: true}}}
	q := roomControlRequest{Action: "poll", Serial: "GO2ONE", Frame: frame, Digest: digest, Handle: "control"}
	session := &robotSession{serial: q.Serial, robot: driver, lastActivity: time.Now()}
	owner := s.newRoomControl(saved.Site.ID, q.Handle, session, q)
	owner.guard = owner.ctx.Err
	session.roomControl = owner
	s.robots[q.Handle] = session
	t.Cleanup(func() { owner.cancel(); owner.idle.Stop() })
	return s, driver, q, saved.Site.ID
}

func TestRoomGo2ControlOrderedDrive(t *testing.T) {
	s, d, q, id := roomControlsFixture(t)
	ready := s.useRoomControl(t.Context(), id, q)
	if ready.Status != "ready" || ready.Token == "" {
		t.Fatal(ready)
	}
	x, y, h := 1., 2., 0.
	q.Action = "move"
	q.Sequence = 1
	q.Token = ready.Token
	q.X = &x
	q.Y = &y
	q.Floor = &h
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "moving" || d.x != 1 || d.z != -2 || d.height != 0 || d.calls != 1 {
		t.Fatal(got, d.calls)
	}
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || d.calls != 1 {
		t.Fatal("replayed move", got)
	}
	q.Action = "stop"
	q.Sequence = 2
	q.Frame = "stale"
	q.Serial = "old"
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "stopped" || d.lastStop <= desktopSequenceStride {
		t.Fatal(got, d.lastStop)
	}
	q.Action = "release"
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "released" || d.releases != 1 {
		t.Fatal(got)
	}
}

func TestRoomGo2ControlRefusesExpiredHotAndDisplayOnly(t *testing.T) {
	s, d, q, id := roomControlsFixture(t)
	c := s.robots[q.Handle].roomControl
	c.guard = func() error { return errors.New("motor temperature exceeds the limit") }
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || got.Terminal || got.Token != "" || got.Reason != "motor temperature exceeds the limit" {
		t.Fatal(got)
	}
	c.guard = func() error { return nil }
	d.state.Aligned = false
	d.state.TimingUnavailable = true
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || !got.Terminal || got.Pose != nil || got.Reason != go2NavigationTimingBlocked {
		t.Fatal(got)
	}
	d.state.Aligned = true
	d.state.TimingUnavailable = false
	ready := s.useRoomControl(t.Context(), id, q)
	q.Action = "move"
	q.Token = ready.Token
	q.Sequence = 1
	c.tokenAt = time.Now().Add(-4 * time.Second)
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || d.calls != 0 {
		t.Fatal(got)
	}
}

func TestRoomGo2ControlStopSealsInFlightPoll(t *testing.T) {
	s, d, q, id := roomControlsFixture(t)
	d.await = make(chan struct{})
	d.entered = make(chan struct{})
	result := make(chan roomControlReply, 1)
	go func(q roomControlRequest) { result <- s.useRoomControl(t.Context(), id, q) }(q)
	<-d.entered
	stop := q
	stop.Action = "stop"
	stop.Sequence = 2
	if got := s.useRoomControl(t.Context(), id, stop); got.Status != "stopped" {
		t.Fatal(got)
	}
	close(d.await)
	if got := <-result; got.Token != "" || got.Status != "blocked" {
		t.Fatalf("obsolete poll rearmed drive: %+v", got)
	}
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" {
		t.Fatal(got)
	}
}

func TestRoomGo2IdleReleasesLostHandle(t *testing.T) {
	for _, action := range []string{"poll", "stop"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, d, q, id := roomControlsFixture(t)
				session := s.robots[q.Handle]
				s.observers[q.Serial] = session
				c := session.roomControl
				time.Sleep(roomControlIdle - time.Second)
				if got := s.useRoomControl(t.Context(), id, q); got.Token == "" {
					t.Fatal(got)
				}
				if action == "stop" {
					q.Action = action
					if got := s.useRoomControl(t.Context(), id, q); got.Status != "stopped" || d.lastStop == 0 {
						t.Fatal(got)
					}
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if s.gestureIdle(q.Serial, false) {
					t.Fatal("renewed owner released too early")
				}
				time.Sleep(roomControlIdle)
				synctest.Wait()
				if s.robots[q.Handle] != nil || c.ctx.Err() == nil || !c.sealed || c.token != "" || d.releases != 1 || !s.gestureIdle(q.Serial, false) {
					t.Fatal("lost controller did not release its handle and return to idle")
				}
				d.state.StopUnconfirmed = true
				if s.gestureIdle(q.Serial, false) {
					t.Fatal("removing a handle bypassed the controller Stop check")
				}
				q.Action = "release"
				if got := s.useRoomControl(t.Context(), id, q); !got.Terminal || d.releases != 1 {
					t.Fatal("late release affected the observer", got)
				}
			})
		})
	}
}

func TestRoomGo2ExpiryCannotStopNewOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, d, q, id := roomControlsFixture(t)
		session := s.robots[q.Handle]
		s.observers[q.Serial] = session
		old := session.roomControl
		// The operator became eligible for replacement before its timer ran.
		session.lastActivity = time.Now().Add(-roomControlIdle)
		next := q
		next.Handle = ""
		selected := s.selectRoomControl(t.Context(), id, next)
		if selected.Status != "selected" || s.robots[selected.Handle] != session {
			t.Fatal("expected to reuse the same observer", selected)
		}
		current := session.roomControl
		defer current.cancel()
		defer current.idle.Stop()
		// Simulate the old callback already queued when the timer was stopped.
		s.expireRoomControl(session, old)
		if d.releases != 0 || current.ctx.Err() != nil || s.robots[selected.Handle] != session {
			t.Fatal("old timer released replacement operator")
		}
		q.Action = "stop"
		if got := s.useRoomControl(t.Context(), id, q); !got.Terminal || d.lastStop != 0 {
			t.Fatal("late Stop reached replacement operator", got)
		}
	})
}

func TestRoomGo2ExpiryDefersReleaseDuringCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, d, q, id := roomControlsFixture(t)
		session := s.robots[q.Handle]
		_, done := s.beginCommandSetup(t.Context(), q.Serial, false)
		time.Sleep(roomControlIdle + time.Millisecond)
		synctest.Wait()
		if got := s.useRoomControl(t.Context(), id, q); !got.Terminal || got.Token != "" || d.releases != 0 {
			t.Fatal("late room poll interrupted the command or rearmed motion", got)
		}
		session.commandMu.Lock()
		session.commandReceipts = map[string]robotCommandReceipt{"job": {result: twinrobot.CommandResult{State: "running"}}}
		session.commandMu.Unlock()
		done()
		time.Sleep(time.Second)
		synctest.Wait()
		if d.releases != 0 {
			t.Fatal("idle release interrupted a background job")
		}
		session.commandMu.Lock()
		delete(session.commandReceipts, "job")
		session.commandMu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		if d.releases != 1 || s.robots[q.Handle] != nil {
			t.Fatal("idle handle remained after the job finished")
		}
	})
}

func TestRoomGo2TerminalPollBlocks(t *testing.T) {
	s, d, q, id := roomControlsFixture(t)
	d.state.Aligned = false
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || got.Terminal {
		t.Fatal("stationary alignment should be allowed to finish", got)
	}
	for _, state := range []twinrobot.SiteRobotSnapshot{
		{UsingArrivalTiming: true}, {Disconnected: true}, {StopUnconfirmed: true, Message: "Stop not acknowledged"},
		{Aligned: true, Frame: "other/room"},
	} {
		d.state = state
		if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || !got.Terminal || got.Token != "" || got.Reason == "" {
			t.Fatal("expected a terminal poll failure", got)
		}
	}
}

type controlSensorConn struct {
	grpc.ClientConnInterface
	commands atomic.Int32
}

func (c *controlSensorConn) Invoke(ctx context.Context, method string, _ any, out any, _ ...grpc.CallOption) error {
	switch method {
	case pb.WendyUnitreeService_ListUnitreePairings_FullMethodName:
		out.(*pb.ListUnitreePairingsResponse).Robots = []*pb.UnitreeRobot{
			{Serial: "GO2ONE", Paired: true, Connected: true}, {Serial: "another", Paired: true, Connected: true},
		}
	case pb.WendyTimeSyncService_GetClock_FullMethodName:
		out.(*pb.GetClockResponse).UnixNanos = time.Now().UnixNano()
	case pb.WendyUnitreeRobotService_Command_FullMethodName:
		c.commands.Add(1)
	default:
		return errors.New("unexpected test RPC")
	}
	return nil
}

type silentSensors struct {
	grpc.ClientStream
	ctx context.Context
}

func (s silentSensors) SendMsg(any) error { return nil }
func (s silentSensors) CloseSend() error  { return nil }
func (s silentSensors) RecvMsg(any) error { <-s.ctx.Done(); return s.ctx.Err() }
func (c *controlSensorConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	return silentSensors{ctx: ctx}, nil
}

func TestRoomGo2SelectPreservesOnboardConfiguration(t *testing.T) {
	s, _, req, id := roomControlsFixture(t)
	conn := s.Conn.(*controlSensorConn)
	delete(s.robots, req.Handle)
	req.Handle = ""
	req.Action = "select"
	selected := s.selectRoomControl(t.Context(), id, req)
	if selected.Status != "selected" || selected.Handle == "" || conn.commands.Load() != 0 {
		t.Fatal(selected, conn.commands.Load())
	}
	if second := s.selectRoomControl(t.Context(), id, req); second.Status != "blocked" || second.RetryAfterMS != 2000 || second.Handle != "" || second.Token != "" {
		t.Fatal(second)
	}
	owner := s.robots[selected.Handle]
	t.Cleanup(func() { owner.roomControl.cancel(); owner.roomControl.idle.Stop(); owner.robot.Close() })
}
