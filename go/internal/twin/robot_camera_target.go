package twin

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type cameraTargetView struct {
	source, frame string
	record        *pb.CameraMetadata
	width, height int
	expires       time.Time
}
type cameraFloorTarget struct {
	view    cameraTargetView
	point   RoomObject
	expires time.Time
}
type cameraTargetRequest struct {
	Frame     string  `json:"frame,omitempty"`
	Operation string  `json:"operation"`
	Handle    string  `json:"handle"`
	Source    string  `json:"source,omitempty"`
	View      string  `json:"view,omitempty"`
	U         float64 `json:"u,omitempty"`
	V         float64 `json:"v,omitempty"`
}

func (s *Server) cameraRecord(ctx context.Context, source string) (*pb.CameraMetadata, error) {
	if s.Conn == nil {
		return nil, errors.New("Camera service is unavailable.")
	}
	records, err := pb.NewWendyCalibratedFrameServiceClient(s.Conn).ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{source}})
	if err != nil {
		return nil, err
	}
	var record *pb.CameraMetadata
	for _, r := range records.Cameras {
		if r.StableId == source {
			if record != nil {
				return nil, errors.New("Ambiguous camera metadata.")
			}
			record = r
		}
	}
	if record == nil {
		return nil, errors.New("Align this camera with the room first.")
	}
	return record, nil
}

func (s *Server) cameraTargetRead(w http.ResponseWriter, r *http.Request) {
	s.cameraTargetRequest(w, r, true)
}

func (s *Server) robotCameraTarget(w http.ResponseWriter, r *http.Request) {
	s.cameraTargetRequest(w, r, false)
}

func (s *Server) cameraTargetRequest(w http.ResponseWriter, r *http.Request, readOnly bool) {
	var q cameraTargetRequest
	if !decode(w, r, &q, 4096) {
		return
	}
	if readOnly && q.Operation != "sources" && q.Operation != "snapshot" {
		http.Error(w, "Use the digital twin robot_camera_target MCP tool to select a target.", http.StatusGone)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	session := s.robots[q.Handle]
	s.mu.Unlock()
	if q.Handle == "g1" && s.G1 != nil {
		session = s.g1CameraSession()
	}
	if session == nil {
		respond(w, nil, actionFailure("session_expired", "Robot session expired."))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	state := twinrobot.SiteRobotSnapshot{Frame: q.Frame}
	if q.Handle != "g1" {
		state = session.robot.Status()
	}
	room, err := s.Store.Frame(state.Frame)
	if err != nil {
		respond(w, nil, err)
		return
	}
	room, err = s.Store.State(room.Site.ID)
	if err != nil || room.Site.ID+"/"+room.Site.ModelRevision != state.Frame {
		respond(w, nil, actionFailure("room_changed", "Room revision changed."))
		return
	}
	if s.Conn == nil {
		respond(w, nil, errors.New("Camera service is unavailable."))
		return
	}
	switch q.Operation {
	case "sources":
		sources, err := pb.NewWendyCalibratedFrameServiceClient(s.Conn).ListCalibratedSources(ctx, &pb.ListCalibratedSourcesRequest{})
		respond(w, sources, err)
	case "snapshot":
		record, err := s.cameraRecord(ctx, q.Source)
		if err != nil {
			respond(w, nil, err)
			return
		}
		stream, err := pb.NewWendyCalibratedFrameServiceClient(s.Conn).StreamCalibratedFrames(ctx, &pb.StreamCalibratedFramesRequest{Source: q.Source, MaxFrameBytes: 16 << 20}, grpc.MaxCallRecvMsgSize(16<<20))
		if err != nil {
			respond(w, nil, err)
			return
		}
		frame, err := stream.Recv()
		if err != nil {
			respond(w, nil, err)
			return
		}
		captured := time.Unix(0, int64(frame.CapturedAtNs))
		if frame.Source != q.Source || time.Since(captured) > 3*time.Second || captured.After(time.Now().Add(time.Second)) {
			respond(w, nil, errors.New("Camera frame is stale or has a different source."))
			return
		}
		data, err := cameraJPEG(frame)
		if err != nil {
			respond(w, nil, err)
			return
		}
		view := cameraTargetView{source: q.Source, frame: state.Frame, record: record, width: int(frame.ColourFormat.Width), height: int(frame.ColourFormat.Height), expires: time.Now().Add(10 * time.Second)}
		// Reject calibration from a different capture mode, even at the same size.
		if _, _, err = cameraLens(record, twinvision.Frame{Codec: frame.ColourFormat.Fourcc, Width: view.width, Height: view.height}); err != nil {
			respond(w, nil, err)
			return
		}
		if _, _, err = cameraFloorRay(view, float64(view.width)/2, float64(view.height)/2, room.Site.ModelRevision); err != nil {
			respond(w, nil, err)
			return
		}
		after, err := s.cameraRecord(ctx, q.Source)
		if err != nil || after.Revision != record.Revision {
			respond(w, nil, errors.New("Camera calibration changed during capture."))
			return
		}
		token := uuid.NewString()
		session.cameraTargetMu.Lock()
		session.cameraViews = map[string]cameraTargetView{token: view}
		session.cameraTargetMu.Unlock()
		respond(w, map[string]any{"view": token, "jpeg": data, "width": view.width, "height": view.height, "expires_unix_ms": view.expires.UnixMilli()}, nil)
	case "target":
		session.cameraTargetMu.Lock()
		view, ok := session.cameraViews[q.View]
		session.cameraTargetMu.Unlock()
		if !ok || time.Now().After(view.expires) || view.frame != state.Frame {
			respond(w, nil, errors.New("Refresh the camera before choosing a destination."))
			return
		}
		origin, ray, err := cameraFloorRay(view, q.U, q.V, room.Site.ModelRevision)
		if err != nil {
			respond(w, nil, err)
			return
		}
		point, err := intersectMeasuredFloor(origin, ray, room.FloorTiles)
		if err != nil {
			respond(w, nil, err)
			return
		}
		token := uuid.NewString()
		session.cameraTargetMu.Lock()
		if session.cameraTargets == nil {
			session.cameraTargets = map[string]cameraFloorTarget{}
		}
		for k, v := range session.cameraTargets {
			if time.Now().After(v.expires) {
				delete(session.cameraTargets, k)
			}
		}
		if len(session.cameraTargets) >= 16 {
			session.cameraTargetMu.Unlock()
			respond(w, nil, errors.New("Too many camera targets. Wait for old previews to expire."))
			return
		}
		session.cameraTargets[token] = cameraFloorTarget{view, point, time.Now().Add(30 * time.Second)}
		session.cameraTargetMu.Unlock()
		respond(w, map[string]any{"camera_target": token, "x": point.X, "z": point.Z}, nil)
	default:
		respond(w, nil, errors.New("Unknown camera operation."))
	}
}

func (s *Server) cameraTargetCommand(ctx context.Context, session *robotSession, frame, id string) (twinrobot.Command, error) {
	session.cameraTargetMu.Lock()
	target, ok := session.cameraTargets[id]
	session.cameraTargetMu.Unlock()
	if !ok || target.view.frame != frame || time.Now().After(target.expires) {
		return twinrobot.Command{}, errors.New("Camera target expired. Choose the destination again.")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if target.view.source == "" {
		return twinrobot.Command{Action: "navigate", Frame: frame, X: target.point.X, Z: target.point.Z, MeasuredFloor: true}, nil
	}
	record, err := s.cameraRecord(ctx, target.view.source)
	if err != nil {
		return twinrobot.Command{}, err
	}
	if record.Revision != target.view.record.Revision {
		return twinrobot.Command{}, errors.New("Camera calibration changed. Choose the destination again.")
	}
	room, err := s.Store.Frame(frame)
	if err != nil {
		return twinrobot.Command{}, err
	}
	view := target.view
	view.record = record
	if _, _, err = cameraFloorRay(view, float64(view.width)/2, float64(view.height)/2, room.Site.ModelRevision); err != nil {
		return twinrobot.Command{}, err
	}
	return twinrobot.Command{Action: "navigate", Frame: frame, X: target.point.X, Z: target.point.Z, MeasuredFloor: true}, nil
}

func cameraFloorRay(view cameraTargetView, u, v float64, revision string) (origin, ray [3]float64, err error) {
	fail := func(message string) ([3]float64, [3]float64, error) { return origin, ray, errors.New(message) }
	if math.IsNaN(u) || math.IsNaN(v) || u < 0 || v < 0 || u >= float64(view.width) || v >= float64(view.height) {
		return fail("Choose a pixel inside the camera image.")
	}
	i := view.record.GetIntrinsics()
	if i == nil || int(i.Width) != view.width || int(i.Height) != view.height || i.Provenance != pb.CameraIntrinsics_PROVENANCE_MEASURED {
		return fail("The camera needs measured intrinsics at this resolution.")
	}
	lens := [9]float64{float64(i.Fx), float64(i.Fy), float64(i.Cx), float64(i.Cy)}
	switch view.record.DistortionModel {
	case "none":
		if len(view.record.Distortion) != 0 {
			return fail("Invalid camera distortion.")
		}
	case "brown_conrady":
		if len(view.record.Distortion) != 5 {
			return fail("Invalid camera distortion.")
		}
		copy(lens[4:], view.record.Distortion)
	default:
		return fail("Unsupported camera distortion.")
	}
	if err := twinvision.ValidateLens(lens, view.width, view.height); err != nil {
		return origin, ray, err
	}
	var pose *pb.SiteCameraPose
	for _, p := range view.record.SitePoses {
		if p.ModelRevision == revision && p.ValidUntilUnixMs > time.Now().UnixMilli() && p.Method == pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION {
			if pose != nil {
				return fail("Ambiguous room camera pose.")
			}
			pose = p
		}
	}
	if pose == nil || len(pose.Position) != 3 || len(pose.Rotation) != 4 {
		return fail("The camera needs a verified pose in this room revision.")
	}
	xd, yd := (u-lens[2])/lens[0], (v-lens[3])/lens[1]
	x, y := xd, yd
	distort := func(x, y float64) (float64, float64) {
		r2 := x*x + y*y
		radial := 1 + lens[4]*r2 + lens[5]*r2*r2 + lens[8]*r2*r2*r2
		return x*radial + 2*lens[6]*x*y + lens[7]*(r2+2*x*x), y*radial + lens[6]*(r2+2*y*y) + 2*lens[7]*x*y
	}
	for n := 0; n < 20; n++ {
		dx, dy := distort(x, y)
		x += xd - dx
		y += yd - dy
	}
	dx, dy := distort(x, y)
	if math.IsNaN(x) || math.IsNaN(y) || math.Hypot(dx-xd, dy-yd) > 1e-6 {
		return fail("Camera distortion did not converge.")
	}
	q := pose.Rotation
	norm := 0.
	for _, a := range q {
		norm += a * a
	}
	if math.Abs(norm-1) > .001 {
		return fail("Invalid camera rotation.")
	}
	// Unit quaternion rotates optical right/down/forward into room X/Y/Z.
	a := [3]float64{x, y, 1}
	cross := [3]float64{q[1]*a[2] - q[2]*a[1], q[2]*a[0] - q[0]*a[2], q[0]*a[1] - q[1]*a[0]}
	cross2 := [3]float64{q[1]*cross[2] - q[2]*cross[1], q[2]*cross[0] - q[0]*cross[2], q[0]*cross[1] - q[1]*cross[0]}
	for n := range 3 {
		origin[n] = pose.Position[n]
		ray[n] = a[n] + 2*q[3]*cross[n] + 2*cross2[n]
		if math.IsNaN(ray[n]) || math.IsInf(ray[n], 0) || math.IsNaN(origin[n]) || math.IsInf(origin[n], 0) {
			return fail("Invalid camera pose.")
		}
	}
	return origin, ray, nil
}

func intersectMeasuredFloor(origin, ray [3]float64, floor []Point) (RoomObject, error) {
	best := math.Inf(1)
	var target RoomObject
	if ray[1] >= -.02 {
		return target, errors.New("Choose visible floor below the camera horizon.")
	}
	for _, p := range floor {
		t := (p.Y - origin[1]) / ray[1]
		x, z := origin[0]+t*ray[0], origin[2]+t*ray[2]
		if t > 0 && t < best && math.Hypot(x-origin[0], z-origin[2]) <= 20 && math.Abs(x-p.X) <= .075 && math.Abs(z-p.Z) <= .075 {
			best = t
			target = RoomObject{X: x, Z: z}
		}
	}
	if math.IsInf(best, 1) {
		return target, errors.New("This pixel does not intersect measured room floor.")
	}
	return target, nil
}

func cameraJPEG(frame *pb.CalibratedFrame) ([]byte, error) {
	f := frame.ColourFormat
	if f == nil || f.Width == 0 || f.Height == 0 || f.Width > 4096 || f.Height > 4096 {
		return nil, errors.New("Invalid camera dimensions.")
	}
	width, height, stride := int(f.Width), int(f.Height), int(f.BytesPerLine)
	bpp := 3
	switch f.Fourcc {
	case "RGB3", "BGR3":
	case "YUYV", "UYVY":
		bpp = 2
		if width%2 != 0 {
			return nil, errors.New("Invalid packed camera width.")
		}
	default:
		return nil, errors.New("Unsupported camera colour format.")
	}
	if stride < width*bpp || len(frame.Colour) != stride*height {
		return nil, errors.New("Invalid camera frame length.")
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		row := frame.Colour[y*stride:]
		for x := 0; x < width; x++ {
			var r, g, b byte
			if bpp == 3 {
				at := x * 3
				r, g, b = row[at], row[at+1], row[at+2]
				if f.Fourcc == "BGR3" {
					r, b = b, r
				}
			} else {
				at := x / 2 * 4
				var yy, cb, cr byte
				if f.Fourcc == "YUYV" {
					yy, cb, cr = row[at+x%2*2], row[at+1], row[at+3]
				} else {
					yy, cb, cr = row[at+1+x%2*2], row[at], row[at+2]
				}
				r, g, b = color.YCbCrToRGB(yy, cb, cr)
			}
			img.SetRGBA(x, y, color.RGBA{r, g, b, 255})
		}
	}
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	return buf.Bytes(), err
}
