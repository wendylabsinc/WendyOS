package twinrobot

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestGo2MapQueue(t *testing.T) {
	for _, fault := range []string{"none", "epoch", "typed cloud", "disconnect", "invalid packet", "close"} {
		t.Run(fault, func(t *testing.T) {
			r, f := readySiteRobot()
			now := time.Now()
			r.lastNavigationLog = now
			r.observed = sitenav.Observations{TrackSupervisedArrival: true}
			r.observed.SetArrivalTiming(true)
			source := newObservationMailbox()
			var q go2MapQueue
			pose := func(age time.Duration, x float64) {
				stamp := now.Add(-age * time.Millisecond)
				packet := mailboxPose(t, stamp, x)
				r.receiveObservationLocked(packet.Topic, packet.Data, packet.Binary, stamp, now)
				q.poseLocked(r, now)
			}
			// Holding the lock blocks publication, while the independent worker
			// extracts a grid. The stream can still advance through poses and maps.
			r.mu.Lock()
			pose(80, 0)
			var last time.Time
			for _, age := range []time.Duration{60, 50, 40} {
				last = now.Add(-age * time.Millisecond)
				packet := mailboxCloud(t, last)
				q.submitLocked(r, source, packet.Data, packet.Binary, last, now)
			}
			pose(30, .001)
			pose(10, .002)
			if q.replaced != 1 || !r.observed.CloudAt.IsZero() || r.observed.Pose.Position.X != .002 {
				t.Errorf("before publication: replaced=%d cloud=%v pose=%+v fault=%q", q.replaced, r.observed.CloudAt, r.observed.Pose, r.observed.Fault)
			}
			switch fault {
			case "epoch":
				r.poseEpoch++
			case "typed cloud":
				r.typedCloudSequence++
			case "disconnect":
				source.close("disconnected")
			case "invalid packet":
				q.submitLocked(r, source, []byte("malformed"), true, now, now)
			case "close":
				r.closed = true
			}
			r.mu.Unlock()
			q.worker.Wait()
			if fault == "none" {
				if !r.observed.CloudReceived.Equal(last) || !r.observed.Pose.Received.Equal(now.Add(-10*time.Millisecond)) || r.observed.Pose.Position.X != .002 || r.observed.Fault != "" {
					t.Fatalf("published %v, want %v, pose=%+v fault=%s", r.observed.CloudReceived, last, r.observed.Pose, r.observed.Fault)
				}
			} else if !r.observed.CloudAt.IsZero() {
				t.Fatal("abandoned grid was published")
			}
			if q.running || q.waiting != nil || q.active != nil || r.moving || len(f.commands) != 0 {
				t.Fatal("worker survived or triggered a motion command")
			}
		})
	}
}
