package twinrobot

import (
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"testing"
	"time"
)

func TestDisplayScanSamplerNeedsIndependentFreshEvidence(t *testing.T) {
	now := time.Unix(1796733100, 0)
	pose := sitenav.Pose{Height: .32, Received: now, Captured: now}
	g := sitenav.VoxelMap{CaptureSeconds: 1796733000, CapturePrecision: 1000, Occupancy: []byte{1}}
	var sample displayScanSampler
	var out SensorReading
	sample.pose(pose)
	sample.add(&out, g, now, 0)
	if !out.DisplayObserved.IsZero() {
		t.Fatal("first packet produced a fit input")
	}
	pose.Captured = now.Add(150 * time.Millisecond)
	pose.Received = pose.Captured
	sample.pose(pose)
	sample.add(&out, g, pose.Received, 0)
	if !out.DisplayObserved.IsZero() {
		t.Fatal("unchanged accumulated map produced fit input")
	}
	g.Occupancy = []byte{2}
	sample.add(&out, g, pose.Received.Add(20*time.Millisecond), 0)
	if out.DisplayObserved.IsZero() {
		t.Fatal("advancing maps with fresh stationary odometry were rejected")
	}
	g.CaptureSeconds -= 1000
	g.Occupancy = []byte{3}
	sample.add(&out, g, pose.Received.Add(30*time.Millisecond), 0)
	if !out.DisplayObserved.IsZero() {
		t.Fatal("stale rounded map produced fit input")
	}
	pose.Position.X += .32
	pose.Captured = pose.Captured.Add(100 * time.Millisecond)
	pose.Received = pose.Captured
	if !sample.pose(pose) {
		t.Fatal("moving robot kept prior registration samples")
	}
}
