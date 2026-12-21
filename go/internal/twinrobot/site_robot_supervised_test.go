package twinrobot

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func roundedCloud(t *testing.T, at time.Time, marker byte) []byte {
	t.Helper()
	raw := bytes.Repeat([]byte{255}, 2048)
	raw[0] = marker
	packet := voxelCloudPacket(t, at, raw, []float64{-2, -2, 0}).Data
	n := int(binary.LittleEndian.Uint32(packet[4:]))
	stamp := float64(at.UnixNano()) / 1e9
	header := bytes.Replace(packet[12:12+n], []byte(fmt.Sprintf("%.9f", stamp)), []byte(fmt.Sprintf("%.6e", stamp)), 1)
	binary.LittleEndian.PutUint32(packet[4:], uint32(len(header)))
	return append(append(packet[:12], header...), packet[12+n:]...)
}

// Feed actual compressed maps and timestamped sport poses through the controller.
func arrivalController(t *testing.T) (*SiteRobot, *robotCommands) {
	t.Helper()
	r, wire := readySiteRobot()
	r.observed = sitenav.Observations{TrackSupervisedArrival: true}
	r.observed.SetArrivalTiming(true)
	now := time.Now()
	r.lastNavigationLog = now
	for i := 0; i < 3; i++ {
		at := now.Add(time.Duration(i-2) * 100 * time.Millisecond)
		before := at.Add(-40 * time.Millisecond)
		r.receiveObservationLocked(sitenav.PoseTopic, mailboxPose(t, before, 0).Data, false, before, before)
		scan := at.Add(-20 * time.Millisecond)
		r.receiveObservationLocked(sitenav.CloudTopic, roundedCloud(t, scan, byte(i)), true, scan, scan)
		r.receiveObservationLocked(sitenav.PoseTopic, mailboxPose(t, at, 0).Data, false, at, at)
	}
	if s := r.Status(); !s.SupervisedArrivalReady || !s.Ready || !s.TimingUnavailable || !s.UsingArrivalTiming {
		t.Fatalf("did not verify live rounded-clock stream: %s %s %v", s.Message, s.ReadinessMessage, r.observed.SupervisedArrivalReady(time.Now()))
	}
	return r, wire
}

// Only simulated sensor times and the explicit fault in each case should
// age a reading. Decoding the test maps under -race can take a full window.
func runArrivalCase(t *testing.T, name string, run func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Start at the recorded firmware epoch. The default virtual clock
			// in 2000 produces e+08 timestamps, which the controller rejects.
			time.Sleep(time.Until(time.Unix(1_792_944_000, 0)))
			run(t)
		})
	})
}

func TestSupervisedArrivalRequiresGuardAndShortRoute(t *testing.T) {
	for _, test := range []string{"plain", "no evidence", "long", "long bend", "new mode"} {
		runArrivalCase(t, test, func(t *testing.T) {
			r, wire := arrivalController(t)
			var err error
			switch test {
			case "plain":
				err = r.SurfaceDestination(1, r.frame, 1, 0, 0, true)
			case "no evidence":
				r.observed.TrackSupervisedArrival = false
				err = r.GuardedSurfaceDestination(1, r.frame, .4, 0, 0, func() error { return nil })
			case "long":
				err = r.GuardedSurfaceDestination(1, r.frame, 2.1, 0, 0, func() error { return nil })
			case "long bend":
				err = verifyShortPath([]sitenav.Point{{}, {X: 1}, {X: 1, Y: 1}, {Y: 1}})
			case "new mode":
				r.observed.TimingUnavailable = false
				err = r.GuardedSurfaceDestination(1, r.frame, .4, 0, 0, func() error { return nil })
			}
			if err == nil || r.moving || len(wire.commands) != 0 {
				t.Fatal(err, r.moving, wire.commands)
			}
		})
	}
}

func TestSupervisedArrivalStopsWithoutResuming(t *testing.T) {
	for _, test := range []string{"stall", "time", "travel", "replay", "mode", "obstacle", "lost operator", "thermal"} {
		runArrivalCase(t, test, func(t *testing.T) {
			r, wire := arrivalController(t)
			var fault error
			if err := r.GuardedSurfaceDestination(1, r.frame, .5, 0, 0, func() error { return fault }); err != nil {
				t.Fatal(err)
			}
			if len(wire.commands) != 0 {
				t.Fatal("command issued during planning")
			}
			r.stepLocked(time.Now())
			if len(wire.commands) != 1 || wire.commands[0].Command != pb.UnitreeCommand_UNITREE_COMMAND_MOVE {
				t.Fatal("did not move", r.message, wire.commands)
			}
			now := time.Now()
			switch test {
			case "stall":
				now = now.Add(sitenav.SupervisedArrivalMaxAge + time.Millisecond)
			case "time":
				r.started = now.Add(-maxSupervisedTime + time.Nanosecond)
				if err := r.checkArrivalLeg(now); err != nil {
					t.Fatalf("leg ended before the deadline: %v", err)
				}
				time.Sleep(time.Nanosecond)
				now = time.Now()
			case "travel":
				r.arrivalLeg.travelled = MaxSupervisedLegMeters
			case "replay":
				later := r.observed.CloudReceived.Add(90 * time.Millisecond)
				r.receiveObservationLocked(sitenav.CloudTopic, roundedCloud(t, later, 1), true, later, later)
			case "mode":
				r.observed.TimingUnavailable = false
				r.observed.UsingArrivalTime = false
			case "obstacle":
				r.observed.Grid.Obstacles[sitenav.Cell{X: 9}] = true
			case "lost operator":
				r.heartbeat = now.Add(-time.Second)
			case "thermal":
				fault = fmt.Errorf("temperature unavailable")
			}
			if r.moving {
				r.stepLocked(now)
			}
			if r.moving || r.arrivalLeg != nil || len(wire.commands) != 2 || wire.commands[1].Command != pb.UnitreeCommand_UNITREE_COMMAND_STOP {
				t.Fatal(r.message, wire.commands)
			}
		})
	}
}
