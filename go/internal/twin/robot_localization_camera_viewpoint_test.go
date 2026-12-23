package twin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
)

type parallelWallsCameraOwner struct {
	*localizationCameraTestOwner
	hint *sitenav.VisualHint
}

func (o *parallelWallsCameraOwner) FuseLocalization(_ uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.matches++
	if o.moves > 0 && input.Visual != nil {
		o.hint = input.Visual
		return o.report, nil
	}
	return twinrobot.SiteFusionReport{
		Message: "Only parallel surface directions match.",
		Tracking: sitenav.TrackingResult{Selected: -1, Fits: []sitenav.RegistrationFit{
			{Plausible: true, Directions: 1},
		}},
	}, nil
}

func TestActiveLocalizationVerifiesFreshCameraPairAtNewViewpoint(t *testing.T) {
	s, session, cameraOwner, q, frame := cameraLocalizationFixture(t)
	// Two captures share a name. Only the second has visual landmarks.
	firstRoom := saveLocalizeTestRoom(t, s.Store, "Robot room", true)
	if err := s.Store.SaveLocalizationGeometry(localizationGeometryFixture(frame)); err != nil {
		t.Fatal(err)
	}
	input, err := s.localizationInput(firstRoom.Site.Name, q.Serial)
	if err != nil || len(input.Alternatives) != 1 {
		t.Fatalf("expected both saved maps, got %v, %v", input.Frames(), err)
	}
	// The directory order depends on the generated room IDs. Exercise the
	// case where the first eligible map lacks camera landmarks.
	if input.Frame == frame {
		second := input
		second.Alternatives = nil
		input = input.Alternatives[0]
		input.Alternatives = []twinrobot.SiteFusionRequest{second}
	}
	input.Explore = true
	owner := &parallelWallsCameraOwner{localizationCameraTestOwner: cameraOwner}
	owner.report.Frame = frame
	owner.matchAfterMove = true
	session.searchRoot = 1
	record := &localizationDiagnostics{RequestID: q.RequestID, Frame: frame, Headings: []headingDiagnostics{{}}}
	session.diagnostics = record
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	owner.ctx = ctx
	var verifies []bool
	s.cameraSolver = func(_ context.Context, _ []byte, _ twinvision.Frame, _ [9]float64, _ int32, verify bool) (twinvision.Result, error) {
		verifies = append(verifies, verify)
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if owner.moves == 0 {
			return twinvision.Result{}, errors.New("no room landmarks in the initial camera view")
		}
		return cameraTestResult(), nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runActiveLocalization(ctx, cancel, session, q, 1, input, owner, record)
	}()
	initial, firstID := waitCameraDemand(t, session, "")
	submitCameraTestFrame(initial, time.Now())
	next, secondID := waitCameraDemand(t, session, firstID)
	if next == initial {
		t.Fatal("retried camera at original pose after missing landmarks")
	}
	submitCameraTestFrame(next, time.Now().Add(-time.Second))
	verify, _ := waitCameraDemand(t, session, secondID)
	if verify != next {
		t.Fatal("verification frame belongs to a different viewpoint")
	}
	captured := time.Now()
	submitCameraTestFrame(verify, captured)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("localization did not finish")
	}
	if record.State != "completed" || len(record.Headings) != 1 {
		t.Fatalf("search diagnostics %+v", record.Headings)
	}
	h := record.Headings[0]
	if h.Attempts != 1 || h.Registration == nil || h.Registration.Candidates != 1 || len(h.Camera) == 0 {
		t.Fatalf("missing per-view evidence: %+v", h)
	}
	pair := h.Camera[len(h.Camera)-1]
	if h.Camera[0].State != "unavailable" || pair.State != "verified" || len(pair.Frames) != 2 || !pair.Frames[1].Verification || pair.Frames[0].Inliers != cameraTestResult().Inliers {
		t.Fatalf("expected an unavailable first map and a verified pair: %+v", h.Camera)
	}
	result := activeReceipt(session, q.RequestID)
	if result.State != "completed" || !result.Snapshot.Aligned || result.Snapshot.Frame != frame || owner.confirms != 1 || owner.moves != 1 || owner.turns != 0 {
		t.Fatalf("receipt %s, alignment %t, confirms %d, moves %d, turns %d", result.State, result.Snapshot.Aligned, owner.confirms, owner.moves, owner.turns)
	}
	if len(verifies) != 3 || verifies[0] || verifies[1] || !verifies[2] || owner.hint == nil || owner.hint.Frame != frame || owner.hint.At != float64(captured.UnixNano())/1e9 {
		t.Fatalf("camera solve modes %v, fused hint %+v", verifies, owner.hint)
	}
}
