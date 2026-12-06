package twinrobot

import (
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func TestSearchReadinessDoesNotAcquireOrMutateMotionAuthority(t *testing.T) {
	r, commands := readySiteRobot()
	beforeHeartbeat := r.heartbeat
	r.heartbeat = beforeHeartbeat.Add(-time.Second)
	result := r.SearchReadiness()
	if !result.MeasurementsReady || !result.Turn || !result.FullScan || !result.Discovery || result.DiscoveryTurnRequired || result.DiscoveryDistance != .4 {
		t.Fatalf("unexpected clearance report: %+v", result)
	}
	if len(commands.commands) != 0 || r.moving || r.commandSequence != 0 || r.discoveryHistory.starts != 0 || !r.heartbeat.Equal(beforeHeartbeat.Add(-time.Second)) {
		t.Fatal("readiness changed robot authority or issued a command")
	}
	if err := r.DiscoveryStep(1, 1); err == nil {
		t.Fatal("readiness restored an expired operator lease")
	}
}

func TestSearchReadinessKeepsUnknownFloorAndStaleSensorsBlocked(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.Grid.Floor = map[sitenav.Cell]bool{}
	result := r.SearchReadiness()
	if result.Turn || result.FullScan || result.Discovery || result.TurnReason == "" || result.DiscoveryReason == "" {
		t.Fatalf("unknown floor admitted: %+v", result)
	}
	r.observed.Pose.Captured = time.Now().Add(-time.Second)
	result = r.SearchReadiness()
	if result.MeasurementsReady || result.Turn || result.Discovery || result.Reason == "" {
		t.Fatalf("stale observations admitted: %+v", result)
	}
	if len(commands.commands) != 0 || r.moving {
		t.Fatal("blocked check issued a command")
	}
}

func TestSearchReadinessSeparatesMatchingFromBlockedMotion(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.Surfaces.Surfaces = make([]sitenav.Surface, 24)
	r.observed.Grid = sitenav.Grid{}
	r.observed.FloorFault = "surrounding floor is occluded"
	result := r.SearchReadiness()
	if !result.MatchingReady || result.PoseCapturedUnixNanos == 0 || result.MeasurementsReady || result.Turn || result.FullScan || result.Discovery {
		t.Fatalf("matching and motion readiness were conflated: %+v", result)
	}
	if len(commands.commands) != 0 || r.moving || r.commandSequence != 0 {
		t.Fatal("matching readiness issued a command or changed authority")
	}
	r.observed.Pose.Captured = time.Now().Add(-time.Second)
	result = r.SearchReadiness()
	if result.MatchingReady || result.MatchingReason == "" {
		t.Fatalf("stale geometry admitted for matching: %+v", result)
	}
}
