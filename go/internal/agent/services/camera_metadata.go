package services

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The store uses a gateway-local stable identity, with a separate pose for each
// model revision. A persisted lens calibration alone never implies a site pose.
type CameraMetadataStore struct {
	mu            sync.Mutex
	path          string
	state         cameraMetadataState
	mountedLenses map[string]*pb.CameraMetadata // advertised by active SensorLink cameras, never written to disk
}
type cameraMetadataState struct {
	Revision uint64                        `json:"revision"`
	Cameras  map[string]*pb.CameraMetadata `json:"cameras"`
}

func OpenCameraMetadataStore(path string) (*CameraMetadataStore, error) {
	s := &CameraMetadataStore{path: path, state: cameraMetadataState{Cameras: map[string]*pb.CameraMetadata{}}}
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > 4<<20 {
		return nil, fmt.Errorf("camera metadata exceeds 4 MiB")
	}
	if err := json.NewDecoder(file).Decode(&s.state); err != nil {
		return nil, err
	}
	if s.state.Cameras == nil || len(s.state.Cameras) > 256 {
		return nil, fmt.Errorf("invalid camera metadata store")
	}
	for id, m := range s.state.Cameras {
		if m == nil || id != m.StableId || m.Revision == 0 || m.Revision > s.state.Revision {
			return nil, fmt.Errorf("invalid camera metadata revision")
		}
		if err := validateCameraMetadata(m); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *CalibratedFrameService) SetMetadataStore(store *CameraMetadataStore) { s.metadata = store }

// MountSensorLens converts a manufacturer's horizontal FOV into a centred
// pinhole estimate for this stream. It has revision zero until a client saves a
// calibration through the usual compare-and-set API.
func (s *CalibratedFrameService) MountSensorLens(id string, video *sensorlinkpb.VideoFormat) func() {
	store := s.metadata
	degrees := float64(video.GetNominalHorizontalFovDeg())
	if store == nil || !strings.HasPrefix(id, "sensorlink:") || !(degrees > 0 && degrees < 180) ||
		video.GetCodec() != sensorlinkpb.VideoFormat_MJPEG {
		return func() {}
	}
	w, h := video.GetWidth(), video.GetHeight()
	fx := float32(float64(w) / (2 * math.Tan(degrees*math.Pi/360)))
	// streamSensorLinkCamera feeds the native JPEG dimensions to the H.264
	// encoder. The twin matches metadata to the delivered codec and dimensions.
	record := &pb.CameraMetadata{StableId: id, CaptureMode: fmt.Sprintf("H.264 %dx%d", w, h),
		CalibratedAtUnixMs: time.Now().UnixMilli(), DistortionModel: "none",
		Intrinsics: &pb.CameraIntrinsics{Width: w, Height: h, Fx: fx, Fy: fx,
			Cx: float32(w) / 2, Cy: float32(h) / 2, Provenance: pb.CameraIntrinsics_PROVENANCE_ASSUMED,
			Note: fmt.Sprintf("Stock lens, nominal horizontal FOV %.2f degrees from SensorLink. Centred pinhole estimate.", degrees)}}
	if validateCameraMetadata(record) != nil {
		return func() {}
	}
	store.mu.Lock()
	if store.mountedLenses == nil {
		store.mountedLenses = make(map[string]*pb.CameraMetadata)
	}
	store.mountedLenses[id] = record
	store.mu.Unlock()
	return func() {
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.mountedLenses[id] == record {
			delete(store.mountedLenses, id)
		}
	}
}

// refuseSharedByID refuses a "by-id:" identity that two connected cameras
// share, with the error StreamVideo gives for it (see video_stable_id.go).
//
// The store never resolves an identity to a camera: a record is a calibration
// filed under a name, and it describes whichever camera a client takes that
// name to mean. While the name means two cameras, a lens measured on one must
// not be read back for it or saved against it. Listing everything and removing
// a record stay possible, since neither says which camera the record is for.
func (s *CalibratedFrameService) refuseSharedByID(ids ...string) error {
	if s.stableNames == nil {
		return nil
	}
	var names map[string]stableNames
	for _, id := range ids {
		if !strings.HasPrefix(id, schemeByID+":") {
			continue
		}
		if names == nil {
			names = s.stableNames()
		}
		if err := sharedByIDRefusal(names, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *CalibratedFrameService) ListCameraMetadata(_ context.Context, req *pb.ListCameraMetadataRequest) (*pb.ListCameraMetadataResponse, error) {
	if s.metadata == nil {
		return nil, status.Error(codes.FailedPrecondition, "camera metadata store unavailable")
	}
	if len(req.GetStableIds()) > 256 {
		return nil, status.Error(codes.InvalidArgument, "at most 256 camera identities")
	}
	if err := s.refuseSharedByID(req.GetStableIds()...); err != nil {
		return nil, err
	}
	store := s.metadata
	store.mu.Lock()
	defer store.mu.Unlock()
	result := &pb.ListCameraMetadataResponse{}
	keys := make([]string, 0, len(store.state.Cameras))
	for key := range store.state.Cameras {
		keys = append(keys, key)
	}
	for id := range store.mountedLenses {
		if store.state.Cameras[id] == nil {
			keys = append(keys, id)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		if len(req.StableIds) != 0 && !slices.Contains(req.StableIds, key) {
			continue
		}
		saved := store.state.Cameras[key]
		hint := store.mountedLenses[key]
		k := saved.GetIntrinsics()
		// A saved calibration applies only to the capture mode it describes.
		// Overlay the mounted estimate without changing the stored measurement.
		if hint == nil || k != nil && strings.ReplaceAll(saved.CaptureMode, "H264 ", "H.264 ") == hint.CaptureMode &&
			k.Width == hint.Intrinsics.Width && k.Height == hint.Intrinsics.Height {
			result.Cameras = append(result.Cameras, proto.Clone(saved).(*pb.CameraMetadata))
			continue
		}
		m := proto.Clone(hint).(*pb.CameraMetadata)
		m.Revision = saved.GetRevision()
		// A reported transform is independent of the lens calibration.
		for _, pose := range saved.GetSitePoses() {
			if k == nil || pose.Method == pb.SiteCameraPose_METHOD_REPORTED {
				m.SitePoses = append(m.SitePoses, proto.Clone(pose).(*pb.SiteCameraPose))
			}
		}
		result.Cameras = append(result.Cameras, m)
	}
	return result, nil
}

func (s *CalibratedFrameService) SetCameraMetadata(ctx context.Context, req *pb.SetCameraMetadataRequest) (*pb.SetCameraMetadataResponse, error) {
	if s.metadata == nil {
		return nil, status.Error(codes.FailedPrecondition, "camera metadata store unavailable")
	}
	if !validMetadataIdentity(req.GetStableId()) {
		return nil, status.Error(codes.InvalidArgument, "exact stable camera identity required")
	}
	var next *pb.CameraMetadata
	if req.Metadata != nil {
		next = proto.Clone(req.Metadata).(*pb.CameraMetadata)
		if next.StableId != req.StableId {
			return nil, status.Error(codes.InvalidArgument, "camera identity mismatch")
		}
		if err := s.refuseSharedByID(req.StableId); err != nil {
			return nil, err
		}
		if err := validateCameraMetadata(next); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		// These times are the caller's clock.
		now := time.Now()
		if err := clockskew.NotBefore("calibration timestamp", time.UnixMilli(next.CalibratedAtUnixMs), now); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		for _, pose := range next.SitePoses {
			if err := clockskew.Window("pose", time.UnixMilli(pose.ObservedAtUnixMs), time.UnixMilli(pose.ValidUntilUnixMs), now); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
	}
	store := s.metadata
	store.mu.Lock()
	defer store.mu.Unlock()
	current := store.state.Cameras[req.StableId]
	if current.GetRevision() != req.ExpectedRevision {
		return nil, status.Error(codes.Aborted, "camera metadata changed; read the current revision before replacing it")
	}
	if current.GetIntrinsics().GetProvenance() == pb.CameraIntrinsics_PROVENANCE_MEASURED &&
		next.GetIntrinsics().GetProvenance() == pb.CameraIntrinsics_PROVENANCE_ASSUMED && store.mountedLenses[req.StableId] != nil {
		return nil, status.Error(codes.FailedPrecondition, "a measured lens is saved; calibrate the active mode before replacing it")
	}
	if next == nil && current == nil {
		return nil, status.Error(codes.NotFound, "camera metadata not found")
	}
	if next != nil && current == nil && len(store.state.Cameras) >= 256 {
		return nil, status.Error(codes.ResourceExhausted, "camera metadata limit reached")
	}
	if store.state.Revision == math.MaxUint64 {
		return nil, status.Error(codes.ResourceExhausted, "metadata revision exhausted")
	}
	state := cameraMetadataState{Revision: store.state.Revision + 1, Cameras: make(map[string]*pb.CameraMetadata, len(store.state.Cameras)+1)}
	for id, m := range store.state.Cameras {
		state.Cameras[id] = m
	}
	if next == nil {
		delete(state.Cameras, req.StableId)
	} else {
		next.Revision = state.Revision
		state.Cameras[req.StableId] = next
	}
	data, err := json.Marshal(state)
	if err != nil || len(data) > 4<<20 {
		return nil, status.Error(codes.ResourceExhausted, "camera metadata limit reached")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if err := os.MkdirAll(filepath.Dir(store.path), 0700); err != nil {
		return nil, status.Error(codes.Internal, "cannot create metadata directory")
	}
	file, err := os.CreateTemp(filepath.Dir(store.path), ".camera-metadata-*")
	if err != nil {
		return nil, status.Error(codes.Internal, "cannot write camera metadata")
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), store.path)
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "cannot persist camera metadata")
	}
	store.state = state // Commit in-memory state only after the atomic replacement.
	if next == nil {
		return &pb.SetCameraMetadataResponse{}, nil
	}
	return &pb.SetCameraMetadataResponse{Metadata: proto.Clone(next).(*pb.CameraMetadata)}, nil
}

func validMetadataIdentity(id string) bool {
	prefix, suffix, ok := strings.Cut(id, ":")
	return ok && suffix != "" && len(id) <= 1024 && strings.TrimSpace(id) == id &&
		slices.Contains([]string{"by-id", "by-path", "sensorlink", "ip-mac", "ros2"}, prefix)
}
func finite(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func validateCameraMetadata(m *pb.CameraMetadata) error {
	bad := func() error { return fmt.Errorf("invalid camera calibration or site pose") }
	if !validMetadataIdentity(m.StableId) || len(m.CaptureMode) > 200 || len(m.SitePoses) > 16 || (m.Intrinsics == nil && len(m.SitePoses) == 0) {
		return bad()
	}
	if k := m.Intrinsics; k != nil {
		if k.Width == 0 || k.Width > 8192 || k.Height == 0 || k.Height > 8192 ||
			!finite(float64(k.Fx), float64(k.Fy), float64(k.Cx), float64(k.Cy)) || k.Fx <= 0 || k.Fy <= 0 || k.Fx > 1e7 || k.Fy > 1e7 ||
			k.Cx < 0 || k.Cx > float32(k.Width) || k.Cy < 0 || k.Cy > float32(k.Height) ||
			(k.Provenance != pb.CameraIntrinsics_PROVENANCE_MEASURED && k.Provenance != pb.CameraIntrinsics_PROVENANCE_ASSUMED) ||
			len(k.Note) == 0 || len(k.Note) > 1024 || m.CalibratedAtUnixMs <= 0 || m.CaptureMode == "" {
			return bad()
		}
		if !(m.DistortionModel == "none" && len(m.Distortion) == 0 || m.DistortionModel == "brown_conrady" && len(m.Distortion) == 5) {
			return bad()
		}
		for _, d := range m.Distortion {
			if !finite(d) || math.Abs(d) > 100 {
				return bad()
			}
		}
	} else if m.DistortionModel != "" || len(m.Distortion) != 0 {
		return bad()
	}
	seen := map[string]bool{}
	for _, p := range m.SitePoses {
		if p == nil {
			return bad()
		}
		id, err := uuid.Parse(p.ModelRevision)
		if err != nil || id == uuid.Nil || seen[id.String()] {
			return bad()
		}
		seen[id.String()] = true
		if !strings.EqualFold(p.ModelRevision, id.String()) || len(p.Position) != 3 || len(p.Rotation) != 4 || !finite(p.Position...) || !finite(p.Rotation...) {
			return bad()
		}
		for _, v := range p.Position {
			if math.Abs(v) > 1e6 {
				return bad()
			}
		}
		norm := 0.0
		for _, v := range p.Rotation {
			norm += v * v
		}
		if math.Abs(norm-1) > 0.001 {
			return bad()
		}
		if p.Method != pb.SiteCameraPose_METHOD_REPORTED && p.Method != pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION {
			return bad()
		}
		if len(p.Provenance) == 0 || len(p.Provenance) > 1024 || p.ObservedAtUnixMs <= 0 || p.ValidUntilUnixMs <= p.ObservedAtUnixMs || p.ValidUntilUnixMs-p.ObservedAtUnixMs > 7*24*60*60*1000 {
			return bad()
		}
		if p.ReprojectionRmsPixels != nil && (!finite(*p.ReprojectionRmsPixels) || *p.ReprojectionRmsPixels < 0 || *p.ReprojectionRmsPixels > 1000) {
			return bad()
		}
		if p.Method == pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION {
			minimum := uint32(12)
			if m.GetIntrinsics().GetProvenance() == pb.CameraIntrinsics_PROVENANCE_ASSUMED {
				minimum = 8
			}
			if p.ReprojectionRmsPixels == nil || p.InlierCount < minimum {
				return bad()
			}
		}
	}
	return nil
}
