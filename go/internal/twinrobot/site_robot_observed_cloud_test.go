package twinrobot

import (
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func typedFloorPoints() []sitenav.Vertex {
	points := make([]sitenav.Vertex, 0, 3721)
	for x := -30; x <= 30; x++ {
		for y := -30; y <= 30; y++ {
			points = append(points, sitenav.Vertex{X: float64(x) * .05, Y: float64(y) * .05})
		}
	}
	return points
}

func pendingCloud(t *testing.T, r *SiteRobot, captured time.Time) typedCloudWork {
	t.Helper()
	r.mu.Lock()
	work, err := r.beginTypedCloudLocked()
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := work.snapshot.ReceiveCloud(typedFloorPoints(), captured, captured, time.Now(), .05); err != nil {
		t.Fatal(err)
	}
	return work
}

func TestCloudCommitPreservesNewPoseAndStop(t *testing.T) {
	r, commands := trackingRobot()
	now := time.Now()
	old := sitenav.Pose{Height: .8, Captured: now.Add(-40 * time.Millisecond), Received: now.Add(-40 * time.Millisecond)}
	r.observed.Pose = old
	work := pendingCloud(t, r, old.Captured)
	// These are normal controller operations while extraction is pending.
	// A commit owns scan data only, never this latest pose or Stop authority.
	latest := old
	latest.Captured, latest.Received = now.Add(-20*time.Millisecond), now.Add(-20*time.Millisecond)
	latest.Position.X = .01
	if err := r.ReceiveOdometry(latest, 1); err != nil {
		t.Fatal(err)
	}
	r.Stop(12)
	r.mu.Lock()
	err := r.commitTypedCloudLocked(work, old.Captured, old.Received, time.Now(), nil)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if r.observed.Pose != latest || r.moving || r.commandSequence != 12 || r.message != "Stopped" || len(commands.commands) != 1 {
		t.Fatal("pending scan overwrote pose/Stop", r.observed.Pose, r.message, r.commandSequence)
	}
}

func TestCloudCommitRejectsResetAndNewerState(t *testing.T) {
	for _, change := range []string{"epoch", "cloud", "clear", "timing", "lease"} {
		t.Run(change, func(t *testing.T) {
			r, _ := trackingRobot()
			captured := time.Now().Add(-30 * time.Millisecond)
			r.observed.Pose.Captured, r.observed.Pose.Received = captured, captured
			work := pendingCloud(t, r, captured)
			switch change {
			case "epoch":
				r.poseEpoch++
			case "cloud":
				r.observed.CloudCapture = float64(captured.Add(time.Millisecond).UnixNano()) / 1e9
			case "clear":
				r.observed.ClearCloud("newer fault")
			case "timing":
				r.observed.AllowArrivalTime = !r.observed.AllowArrivalTime
			case "lease":
				r.observed.ShortForwardLease = !r.observed.ShortForwardLease
			}
			beforeAt, beforeCapture, beforeFault := r.observed.CloudAt, r.observed.CloudCapture, r.observed.Fault
			r.mu.Lock()
			err := r.commitTypedCloudLocked(work, captured, captured, time.Now(), nil)
			r.mu.Unlock()
			if err == nil || !strings.Contains(err.Error(), "superseded") || r.observed.CloudAt != beforeAt || r.observed.CloudCapture != beforeCapture || r.observed.Fault != beforeFault {
				t.Fatalf("old computation replaced newer sensor state: %v", err)
			}
		})
	}
}

func TestCloudCommitRechecksCompletionFreshness(t *testing.T) {
	r, commands := trackingRobot()
	captured := time.Now()
	pose := r.observed.Pose
	pose.Captured, pose.Received = captured, captured
	if err := r.ReceiveOdometry(pose, 1); err != nil {
		t.Fatal(err)
	}
	work := pendingCloud(t, r, captured)
	if err := r.DiscoveryStep(1, 1); err != nil {
		t.Fatal(err)
	}
	// Processing finished after the source packet expired. Old successful
	// extraction must not be presented as a fresh scan or permit another MOVE.
	finished := captured.Add(time.Second)
	r.observed.Pose.Captured, r.observed.Pose.Received = finished, finished
	r.mu.Lock()
	err := r.commitTypedCloudLocked(work, captured, captured, finished, nil)
	r.mu.Unlock()
	if err == nil || r.moving || !r.observed.CloudAt.IsZero() || len(commands.commands) == 0 {
		t.Fatalf("late computation granted scan freshness: %v", err)
	}
}

func TestCloudFailureKeepsReplayHighWater(t *testing.T) {
	r, _ := trackingRobot()
	now := time.Now()
	r.observed.Pose.Captured, r.observed.Pose.Received = now, now
	if err := r.ReceiveCloud(typedFloorPoints(), now, now); err != nil {
		t.Fatal(err)
	}
	capture := r.observed.CloudCapture
	if err := r.ReceiveCloud(typedFloorPoints(), now, now.Add(time.Millisecond)); err == nil {
		t.Fatal("accepted replay")
	}
	if r.observed.CloudCapture != capture || !r.observed.CloudAt.IsZero() {
		t.Fatal("replay changed high-water or stayed fresh")
	}
}

func TestCloudCommitCannotEraseNewerFault(t *testing.T) {
	r, _ := trackingRobot()
	now := time.Now()
	r.observed.Pose.Captured, r.observed.Pose.Received = now, now
	r.observed.CloudAt = time.Time{}
	work := pendingCloud(t, r, now)
	// An invalid newer input leaves the capture/arrival high-water fields
	// unchanged and CloudAt zero. Input generation must still invalidate work.
	if err := r.ReceiveCloud(nil, now.Add(time.Millisecond), now.Add(time.Millisecond)); err == nil {
		t.Fatal("accepted empty new input")
	}
	fault := r.observed.Fault
	r.mu.Lock()
	err := r.commitTypedCloudLocked(work, now, now, time.Now(), nil)
	r.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "superseded") || r.observed.Fault != fault || !r.observed.CloudAt.IsZero() {
		t.Fatal("older good cloud erased newer invalid packet", err, r.observed.Fault)
	}
}
