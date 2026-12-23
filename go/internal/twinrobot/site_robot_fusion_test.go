package twinrobot

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"math"
	"testing"
	"time"
)

func TestCameraEvidenceRequiresFreshPairedOdometry(t *testing.T) {
	now := time.Now()
	at := now.Add(-time.Second)
	original := sitenav.VisualHint{Position: sitenav.Point{X: 2, Y: 3}, Yaw: math.Pi / 2, At: float64(at.UnixNano()) / 1e9, Inliers: 20, Residual: 2}
	for _, fault := range []string{"valid", "old", "future", "nonfinite", "unpaired", "few-inliers", "bad-residual"} {
		t.Run(fault, func(t *testing.T) {
			hint := original
			history := []sitenav.Pose{{Position: sitenav.Point{}, Yaw: 0, Received: at}}
			switch fault {
			case "old":
				hint.At -= 4
			case "future":
				hint.At += 2
			case "nonfinite":
				hint.At = math.NaN()
			case "unpaired":
				history[0].Received = at.Add(time.Second)
			case "few-inliers":
				hint.Inliers = 11
			case "bad-residual":
				hint.Residual = 6
			}
			result := pairedVisualHint(&hint, history, sitenav.Pose{Position: sitenav.Point{X: 1, Y: 0}, Yaw: .2}, now)
			if fault != "valid" {
				if result != nil {
					t.Fatal("invalid image evidence accepted")
				}
				return
			}
			if result == nil || math.Abs(result.Position.X-2) > 1e-6 || math.Abs(result.Position.Y-4) > 1e-6 || math.Abs(result.Yaw-(math.Pi/2+.2)) > 1e-6 {
				t.Fatalf("wrong compensated camera pose: %+v", result)
			}
			if hint != original {
				t.Fatal("modified original image pose")
			}
		})
	}
}

func TestFusionWaitsForFreshMeasurementsWithoutRetainingCandidates(t *testing.T) {
	for _, fault := range []string{"odometry-arrival", "odometry-capture", "lidar"} {
		t.Run(fault, func(t *testing.T) {
			r, commands := readySiteRobot()
			r.localizations = []siteRobotLocalization{{frame: "old"}}
			stale := time.Now().Add(-time.Second)
			switch fault {
			case "odometry-arrival":
				r.observed.Pose.Received = stale
			case "odometry-capture":
				r.observed.Pose.Captured = stale
			case "lidar":
				r.observed.CloudAt = stale
			}
			report, err := r.FuseLocalization(1, SiteFusionRequest{Frame: "site/revision"})
			if err != nil || !report.WaitingForObservations || report.Tracking.Selected != -1 || len(report.Candidates) != 0 {
				t.Fatalf("expected recoverable wait without pose: %+v, %v", report, err)
			}
			if report.Timing == nil || report.Timing.After != nil || report.Timing.RegistrationMS != nil {
				t.Fatalf("preflight failure claimed a registration: %+v", report.Timing)
			}
			if len(r.localizations) != 0 || len(commands.commands) != 0 || r.Snapshot().MeasurementsReady {
				t.Fatal("waiting retained a candidate, moved, or reported fresh measurements")
			}
			// Fresh readings can resume acquisition, even before there is enough
			// room structure to match. Timing must not hide a geometry failure.
			now := time.Now()
			r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
			if s := r.Snapshot(); !s.MeasurementsReady || s.ScanReady {
				t.Fatal("fresh sparse scan was confused with delayed measurements")
			}
			if report, err = r.FuseLocalization(2, SiteFusionRequest{Frame: "site/revision"}); err == nil || report.WaitingForObservations {
				t.Fatal("fresh insufficient geometry was reported as a timing wait")
			}
			// Waiting does not permit a stale request to supersede Stop.
			r.Stop(3)
			if _, err = r.FuseLocalization(2, SiteFusionRequest{Frame: "site/revision"}); err == nil {
				t.Fatal("superseded request resumed after Stop")
			}
		})
	}
}

func TestLocalizationTimingUsesSameClockForScanAndPose(t *testing.T) {
	now := time.Now()
	o := sitenav.Observations{Pose: sitenav.Pose{Captured: now.Add(-110 * time.Millisecond), Received: now.Add(-60 * time.Millisecond)}, CloudAt: now.Add(-80 * time.Millisecond)}
	for _, tc := range []struct {
		arrival bool
		skew    float64
	}{{false, 30}, {true, -20}} {
		o.UsingArrivalTime = tc.arrival
		v := localizationSampleTiming(o.Pose, o.CloudAt, o.UsingArrivalTime, now)
		if *v.PoseCaptureAgeMS != 110 || *v.PoseArrivalAgeMS != 60 || *v.ScanAgeMS != 80 || *v.ScanMinusPoseMS != tc.skew || v.ArrivalTiming != tc.arrival {
			t.Fatalf("wrong clocks: %+v", v)
		}
	}
	o.CloudAt = time.Time{}
	v := localizationSampleTiming(o.Pose, o.CloudAt, o.UsingArrivalTime, now)
	if v.ScanAgeMS != nil || v.ScanMinusPoseMS != nil {
		t.Fatal("missing scan reported as a zero-age scan")
	}
}

func TestStationaryLocalizationCameraWithBlockedFloor(t *testing.T) {
	r, commands := readySiteRobot()
	owner, err := r.BeginLocalizationSearch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	r.observed.FloorFault = "Insufficient measured floor."
	now := time.Now()
	r.observed.Pose.Received, r.observed.Pose.Captured, r.observed.CloudAt = now, now, now
	view, err := owner.LocalizationCameraView(now.UnixNano(), now.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.CheckSearchCameraView(view); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Second)); err == nil {
		t.Fatal("object search accepted missing floor")
	}
	if _, err := owner.FinishSearchCameraView(view, [4]float64{}); err == nil || owner.DiscoveryStep(1) == nil || len(commands.commands) != 0 {
		t.Fatal("a localization image authorized another action")
	}
	r.observed.CloudAt = now.Add(-2 * time.Second)
	if owner.CheckSearchCameraView(view) == nil {
		t.Fatal("accepted stale scan")
	}
}

func TestFusionRecordsTimingForCompletedRegistration(t *testing.T) {
	input, cloud := passiveLocalizationFixture(false)
	r, _ := readySiteRobot()
	r.observed.Surfaces = cloud
	r.observed.Grid = sitenav.Grid{}
	report, err := r.FuseLocalization(1, input)
	if err != nil {
		t.Fatal(err)
	}
	v := report.Timing
	if v == nil || v.RegistrationMS == nil || *v.RegistrationMS <= 0 || v.After == nil || v.After.ScanAgeMS == nil || v.Before.ScanAgeMS == nil {
		t.Fatalf("missing registration timing: %+v", v)
	}
	// No new scan arrived while the matcher ran.
	if *v.After.ScanAgeMS-*v.Before.ScanAgeMS+.01 < *v.RegistrationMS {
		t.Fatalf("scan ages exclude matching time: before %f after %f duration %f", *v.Before.ScanAgeMS, *v.After.ScanAgeMS, *v.RegistrationMS)
	}
}
