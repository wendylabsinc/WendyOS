package twin

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
)

// A viewer contributes decoded measurements only in response to a specific
// demand. Search and Stop share the existing desktop command sequence.
type roomCameraAttempt struct {
	ctx                context.Context
	root, next, demand uint64
	requestedAt        time.Time
	message            string
	samples            chan roomCameraDelivery
}

type roomCameraDelivery struct {
	sample   *twinrobot.RoomCameraSample
	earliest time.Time
	captured time.Time
	received time.Time
}

func (session *robotSession) deliverRoomCamera(q twinrobot.Request) error {
	session.searchMu.Lock()
	defer session.searchMu.Unlock()
	c := session.roomCamera
	if c == nil || c.ctx.Err() != nil || c.root != q.MatchSequence || session.searchRoot != c.root || q.View == 0 || c.demand != q.View || c.requestedAt.IsZero() {
		return errors.New("room camera frame is no longer requested")
	}
	delivery := roomCameraDelivery{sample: q.CameraSample}
	if sample := q.CameraSample; sample != nil {
		if err := sample.Frame.Validate(); err != nil {
			return err
		}
		delivery.received = time.Now()
		// Bracket the capture on the gateway clock using durations from the
		// viewer. Wall clocks can differ. Reject timing too uncertain to pair
		// with the 150 ms odometry window used by LiDAR fusion.
		elapsed := sample.AfterDemandMS
		if math.IsNaN(elapsed) || math.IsInf(elapsed, 0) || elapsed < 0 || elapsed > 4000 {
			return errors.New("invalid camera capture interval")
		}
		delivery.earliest = c.requestedAt.Add(time.Duration(elapsed * float64(time.Millisecond)))
		latest := delivery.received.Add(-time.Duration(sample.Frame.AgeMS * float64(time.Millisecond)))
		uncertainty := latest.Sub(delivery.earliest)
		if uncertainty < 0 || uncertainty > 300*time.Millisecond || delivery.received.Sub(delivery.earliest) > 1500*time.Millisecond {
			return errors.New("camera frame timing could not be paired with fresh odometry")
		}
		delivery.captured = delivery.earliest.Add(uncertainty / 2)
	}
	c.demand = 0
	c.samples <- delivery
	return nil
}

func (s *Server) startRoomLocalization(session *robotSession, q twinrobot.Request) (bool, error) {
	if q.Sequence == 0 {
		return false, errors.New("room localization requires an order sequence")
	}
	room, err := s.Store.Frame(q.Frame)
	if err != nil {
		return false, err
	}
	hasUpload := len(q.Fusion) > 0 && string(q.Fusion) != "null"
	if hasUpload {
		var mesh twinrobot.SiteFusionRequest
		if err := json.Unmarshal(q.Fusion, &mesh); err != nil {
			return false, err
		}
		if !strings.EqualFold(mesh.Frame, q.Frame) {
			return false, errors.New("room geometry frame mismatch")
		}
		if err := s.Store.saveRoomGeometry(mesh, q.ExcludedLandmarks); err != nil {
			return false, err
		}
		room, err = s.Store.Frame(q.Frame)
		if err != nil {
			return false, err
		}
	}
	g := room.LocalizationGeometry
	needsGeometry := g == nil || !strings.EqualFold(g.Frame, q.Frame) || !hasUpload && (q.ChairGeometryAvailable && g.Chairs == nil || q.CameraAvailable && room.HasVisualMap && g.ExcludedLandmarks == nil)
	if needsGeometry && (!q.ConfirmedFrameAvailable || room.HasModel) {
		return true, nil
	}
	var input twinrobot.SiteFusionRequest
	if q.ConfirmedFrameAvailable {
		if q.NativeLens != nil {
			if _, _, err := s.Store.nativeGo2Lens(session.serial, q.NativeLens); err != nil {
				return false, err
			}
		}
		input, err = s.localizationInput("", session.serial)
		if err != nil {
			return false, err
		}
		if err := input.PrepareGeometry(); err != nil {
			return false, err
		}
	} else {
		input = room.localizationMap(q.Frame, session.serial)
	}
	input.Explore = q.Explore
	input.GatewayConfirms = q.ConfirmedFrameAvailable
	// Geometry extraction/upload can overlap Stop, reconnect, or another order.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.robots[q.Handle] != session || session.lastReserved != q.Sequence+desktopSequenceStride-1 {
		return false, errors.New("room localization superseded")
	}
	session.searchMu.Lock()
	defer session.searchMu.Unlock()
	if q.Sequence <= session.searchRoot {
		return false, errors.New("room localization superseded")
	}
	if session.searchCancel != nil {
		session.searchCancel()
	}
	session.cancelFind()
	ctx, cancel := context.WithTimeout(s.Context, 5*time.Minute)
	session.searchCancel, session.searchRoot = cancel, q.Sequence
	session.searchFrames = input.Frames()
	session.searchState, session.searchPhase, session.searchMessage = "searching", "matching", "Checking robot observations"
	session.searchTurns, session.searchMoves, session.searchReport = 0, 0, nil
	session.roomCamera, session.localizationCamera = nil, nil
	var match func(context.Context, time.Time) (*sitenav.VisualHint, bool)
	if q.ConfirmedFrameAvailable {
		if source, ok := session.robot.(*twinrobot.SiteRobot); ok {
			camera, release := source.BeginViewerCamera()
			context.AfterFunc(ctx, release)
			match = s.gatewayCameraSearch(session, robotCommandRequest{}, input.Frames(), camera)
		}
	} else if q.CameraAvailable && room.HasVisualMap && g.ExcludedLandmarks != nil {
		camera := &roomCameraAttempt{ctx: ctx, root: q.Sequence}
		session.roomCamera = camera
		match = func(ctx context.Context, after time.Time) (*sitenav.VisualHint, bool) {
			hint, err := s.matchRoomCamera(ctx, session, camera, q.Frame, *g.ExcludedLandmarks, after)
			session.searchMu.Lock()
			camera.demand = 0
			camera.samples = nil
			if err != nil {
				camera.message = "Camera: " + err.Error()
			} else {
				camera.message = "Camera room match verified on two fresh frames."
			}
			session.searchMu.Unlock()
			return hint, true
		}
	}
	go s.runRoomSearch(ctx, cancel, session, q.Sequence, input, match, q.Operation == "match-room")
	return false, nil
}

func (c *roomCameraAttempt) frame(ctx context.Context, session *robotSession, after time.Time) (roomCameraDelivery, error) {
	session.searchMu.Lock()
	if session.searchRoot != c.root || ctx.Err() != nil {
		session.searchMu.Unlock()
		return roomCameraDelivery{}, context.Canceled
	}
	samples := make(chan roomCameraDelivery, 1)
	c.samples = samples
	c.requestedAt = time.Time{}
	c.next++
	c.demand = c.next
	c.message = "Waiting for a fresh Go2 camera frame."
	session.searchMu.Unlock()
	select {
	case <-ctx.Done():
		return roomCameraDelivery{}, ctx.Err()
	case <-time.After(4 * time.Second):
		return roomCameraDelivery{}, errors.New("fresh camera frame did not arrive")
	case frame := <-samples:
		if frame.sample == nil || !frame.captured.After(after) {
			return roomCameraDelivery{}, errors.New("fresh camera frame unavailable")
		}
		return frame, nil
	}
}

func (s *Server) matchRoomCamera(ctx context.Context, session *robotSession, c *roomCameraAttempt, frame string, excluded []int, after time.Time) (*sitenav.VisualHint, error) {
	room, err := s.Store.Get(strings.Split(frame, "/")[0])
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(room.Site.ID+"/"+room.Site.ModelRevision, frame) || room.Removed {
		return nil, ErrConflict
	}
	landmarks, err := twinvision.Landmarks(room.VisualMap, room.Model, room.Site.ModelRevision)
	if err != nil {
		return nil, err
	}
	landmarks, err = fixedRoomLandmarks(landmarks, excluded)
	if err != nil {
		return nil, err
	}
	initial := session.robot.Status()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := session.robot.Status()
		a, b := initial.Odometry, current.Odometry
		if initial.Moving || !initial.MeasurementsReady || current.Disconnected || current.Moving || !current.MeasurementsReady || current.OdometryEpoch != initial.OdometryEpoch ||
			a.Position.Distance(b.Position) > .03 || math.Abs(a.Height-b.Height) > .03 || math.Abs(math.Remainder(a.Yaw-b.Yaw, 2*math.Pi)) > .03 || math.Abs(a.Roll-b.Roll) > .03 || math.Abs(a.Pitch-b.Pitch) > .03 {
			return errors.New("Go2 moved or lost fresh measurements during camera matching")
		}
		return nil
	}
	first, err := c.frame(ctx, session, after)
	if err != nil {
		return nil, err
	}
	f := first.sample.Frame
	lens, provenance, err := roomCameraLens(first.sample)
	if err != nil {
		return nil, err
	}
	solve := func(sample roomCameraDelivery, k [9]float64, p int32, verify bool) (twinvision.Result, error) {
		if err := check(); err != nil {
			return twinvision.Result{}, err
		}
		image := sample.sample.Frame
		image.AgeMS = float64(time.Since(sample.earliest)) / float64(time.Millisecond)
		v, err := s.solveCamera(ctx, landmarks, image, k, p, verify)
		if err == nil {
			err = twinvision.Validate(v, image.Width, image.Height)
		}
		return v, err
	}
	// The Go2 preset is a fixed, assumed lens. Preserve that provenance on both frames.
	a, err := solve(first, lens, provenance, provenance == 2)
	if err != nil {
		return nil, err
	}
	verifyAfter := first.received.Add(500 * time.Millisecond)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Until(verifyAfter)):
	}
	second, err := c.frame(ctx, session, verifyAfter)
	if err != nil {
		return nil, err
	}
	if second.sample.Frame.Mode() != f.Mode() || second.sample.Frame.Sequence <= f.Sequence {
		return nil, errors.New("Go2 camera mode or frame sequence changed")
	}
	provenance = 1
	if a.FittedLens == 2 {
		provenance = 2
	}
	b, err := solve(second, a.Lens(), provenance, true)
	if err != nil {
		return nil, err
	}
	verified, err := verifyGo2CameraPair(a, b, f.Width, f.Height)
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	if _, err := s.Store.Frame(frame); err != nil {
		return nil, err
	}
	return localizationCameraHint(verified, second.captured, time.Now())
}

func fixedRoomLandmarks(landmarks []byte, excluded []int) ([]byte, error) {
	const stride = 131 * 4
	if len(excluded) > 0 {
		start := 0
		filtered := make([]byte, 0, len(landmarks))
		for _, idx := range excluded {
			if idx < start || idx >= len(landmarks)/stride {
				return nil, errors.New("excluded landmark outside room reference map")
			}
			filtered = append(filtered, landmarks[start*stride:idx*stride]...)
			start = idx + 1
		}
		landmarks = append(filtered, landmarks[start*stride:]...)
	}
	if len(landmarks) < 120*stride {
		return nil, errors.New("too few fixed room landmarks")
	}
	return landmarks, nil
}

func roomCameraLens(sample *twinrobot.RoomCameraSample) (lens [9]float64, provenance int32, err error) {
	frame := sample.Frame
	if sample.MeasuredLens != nil {
		if len(sample.MeasuredLens) != len(lens) {
			return lens, 0, errors.New("invalid measured Go2 lens")
		}
		copy(lens[:], sample.MeasuredLens)
		return lens, 1, twinvision.ValidateLens(lens, frame.Width, frame.Height)
	}
	if frame.Width == 1280 && frame.Height == 720 && frame.Codec == "H.264" {
		return go2PresetLens, 2, nil
	}
	return lens, 0, nil
}
