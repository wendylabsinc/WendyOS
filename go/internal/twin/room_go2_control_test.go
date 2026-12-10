package twin

import (
	"context"
	"errors"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type testRoomDriver struct {
	reopenRobot
	calls          int
	x, z, height   float64
	await, entered chan struct{}
}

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
	s := &Server{Store: store, Context: t.Context(), Conn: previewRobotConn{t: t}}
	s.Handler()
	driver := &testRoomDriver{reopenRobot: reopenRobot{state: twinrobot.SiteRobotSnapshot{Frame: frame, Ready: true, Pose: true, Aligned: true, MeasurementsReady: true}}}
	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(time.Hour, cancel)
	t.Cleanup(func() { cancel(); timer.Stop() })
	owner := &roomControlOwner{ctx: ctx, room: saved.Site.ID, frame: frame, digest: digest, cancel: cancel, idle: timer, guard: func() error { return ctx.Err() }}
	q := roomControlRequest{Action: "poll", Serial: "GO2ONE", Frame: frame, Digest: digest, Handle: "control"}
	s.robots[q.Handle] = &robotSession{serial: q.Serial, roomControl: owner, robot: driver, lastActivity: time.Now()}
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
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || got.Token != "" || got.Reason != "motor temperature exceeds the limit" {
		t.Fatal(got)
	}
	c.guard = func() error { return nil }
	d.state.Aligned = false
	d.state.TimingUnavailable = true
	if got := s.useRoomControl(t.Context(), id, q); got.Status != "blocked" || got.Pose != nil || got.Reason != "Waiting for capture-timed Go2 LiDAR and odometry." {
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
	conn := &controlSensorConn{}
	s.Conn = conn
	delete(s.robots, req.Handle)
	req.Handle = ""
	req.Action = "select"
	selected := s.selectRoomControl(t.Context(), id, req)
	if selected.Status != "selected" || selected.Handle == "" || conn.commands.Load() != 0 {
		t.Fatal(selected, conn.commands.Load())
	}
	if second := s.selectRoomControl(t.Context(), id, req); second.Status != "blocked" {
		t.Fatal(second)
	}
	owner := s.robots[selected.Handle]
	t.Cleanup(func() { owner.roomControl.cancel(); owner.roomControl.idle.Stop(); owner.robot.Close() })
}
