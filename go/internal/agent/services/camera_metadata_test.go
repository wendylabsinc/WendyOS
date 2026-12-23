package services

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func metadataFixture() *pb.CameraMetadata {
	now := time.Now().UnixMilli()
	return &pb.CameraMetadata{StableId: "sensorlink:device:0", CaptureMode: "640x480-full-sensor", CalibratedAtUnixMs: now,
		DistortionModel: "none", Intrinsics: &pb.CameraIntrinsics{Fx: 500, Fy: 500, Cx: 320, Cy: 240, Width: 640, Height: 480, Provenance: pb.CameraIntrinsics_PROVENANCE_MEASURED, Note: "test calibration"},
		SitePoses: []*pb.SiteCameraPose{{ModelRevision: "af2d6d4e-8ace-46ac-aaf2-98a9e93f1ff4", Position: []float64{1, 2, 3}, Rotation: []float64{0, 1, 0, 0}, Method: pb.SiteCameraPose_METHOD_REPORTED, Provenance: "test transform", ObservedAtUnixMs: now, ValidUntilUnixMs: now + 60000}}}
}

func TestCameraMetadataPersistenceCASAndRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.json")
	store, err := OpenCameraMetadataStore(path)
	if err != nil {
		t.Fatal(err)
	}
	svc := &CalibratedFrameService{metadata: store}
	ctx := context.Background()
	m := metadataFixture()
	first, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
	if err != nil {
		t.Fatal(err)
	}
	if m.Revision != 0 || first.Metadata.Revision != 1 {
		t.Fatal("request mutated or revision not assigned")
	}
	// Returned data must not mutate the store.
	first.Metadata.Intrinsics.Fx = 1
	store, err = OpenCameraMetadataStore(path)
	if err != nil {
		t.Fatal(err)
	}
	svc.metadata = store
	list, err := svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Cameras) != 1 || list.Cameras[0].Intrinsics.Fx != 500 {
		t.Fatal("calibration did not round-trip")
	}
	_, err = svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
	if status.Code(err) != codes.Aborted {
		t.Fatalf("stale write: %v", err)
	}
	unknown, _ := svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{"sensorlink:other:0"}})
	if len(unknown.Cameras) != 0 {
		t.Fatal("metadata leaked across stable IDs")
	}
	_, err = svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: m.StableId, ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	recreated, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
	if err != nil {
		t.Fatal(err)
	}
	if recreated.Metadata.Revision <= 1 {
		t.Fatal("delete/create reused a revision")
	}
	_, err = svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: m.StableId, ExpectedRevision: 1, Metadata: m})
	if status.Code(err) != codes.Aborted {
		t.Fatal("old writer overwrote recreated calibration")
	}
}

func TestCameraMetadataRejectsInvalidGeometry(t *testing.T) {
	// Foundation's UUID JSON representation is uppercase.
	uppercase := metadataFixture()
	uppercase.SitePoses[0].ModelRevision = strings.ToUpper(uppercase.SitePoses[0].ModelRevision)
	if err := validateCameraMetadata(uppercase); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*pb.CameraMetadata){
		"numeric identity":      func(m *pb.CameraMetadata) { m.StableId = "96" },
		"nan focal":             func(m *pb.CameraMetadata) { m.Intrinsics.Fx = float32(math.NaN()) },
		"unknown provenance":    func(m *pb.CameraMetadata) { m.Intrinsics.Provenance = 0 },
		"no mode":               func(m *pb.CameraMetadata) { m.CaptureMode = "" },
		"missing distortion":    func(m *pb.CameraMetadata) { m.DistortionModel = "" },
		"bad distortion":        func(m *pb.CameraMetadata) { m.DistortionModel = "brown_conrady"; m.Distortion = []float64{1} },
		"unnormalized rotation": func(m *pb.CameraMetadata) { m.SitePoses[0].Rotation[1] = 2 },
		"unknown frame":         func(m *pb.CameraMetadata) { m.SitePoses[0].ModelRevision = "map" },
		"duplicate frame": func(m *pb.CameraMetadata) {
			m.SitePoses = append(m.SitePoses, proto.Clone(m.SitePoses[0]).(*pb.SiteCameraPose))
		},
		"no expiry":               func(m *pb.CameraMetadata) { m.SitePoses[0].ValidUntilUnixMs = 0 },
		"unverified localization": func(m *pb.CameraMetadata) { m.SitePoses[0].Method = pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := metadataFixture()
			mutate(m)
			if validateCameraMetadata(m) == nil {
				t.Fatal("invalid metadata accepted")
			}
		})
	}
}

func TestCameraMetadataFailedSaveDoesNotPublishAndExpiryRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	store := &CameraMetadataStore{path: filepath.Join(path, "metadata.json"), state: cameraMetadataState{Cameras: map[string]*pb.CameraMetadata{}}}
	svc := &CalibratedFrameService{metadata: store}
	m := metadataFixture()
	_, err := svc.SetCameraMetadata(context.Background(), &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
	if status.Code(err) != codes.Internal || len(store.state.Cameras) != 0 || store.state.Revision != 0 {
		t.Fatal("failed disk write published in-memory data")
	}
	m.SitePoses[0].ObservedAtUnixMs = time.Now().Add(-time.Hour).UnixMilli()
	m.SitePoses[0].ValidUntilUnixMs = time.Now().Add(-90 * time.Second).UnixMilli()
	_, err = svc.SetCameraMetadata(context.Background(), &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expired pose accepted")
	}
}

// The caller's clock 30 s off either way is accepted, 90 s off refused (WDY-4643).
func TestCameraMetadataCallerClockSkew(t *testing.T) {
	for _, c := range []struct {
		off time.Duration
		ok  bool
	}{{30 * time.Second, true}, {-30 * time.Second, true}, {90 * time.Second, false}, {-150 * time.Second, false}} {
		store, err := OpenCameraMetadataStore(filepath.Join(t.TempDir(), "metadata.json"))
		if err != nil {
			t.Fatal(err)
		}
		m := metadataFixture()
		m.CalibratedAtUnixMs += c.off.Milliseconds()
		m.SitePoses[0].ObservedAtUnixMs += c.off.Milliseconds()
		m.SitePoses[0].ValidUntilUnixMs += c.off.Milliseconds()
		_, err = (&CalibratedFrameService{metadata: store}).SetCameraMetadata(context.Background(), &pb.SetCameraMetadataRequest{StableId: m.StableId, Metadata: m})
		if c.ok != (err == nil) || !c.ok && !strings.Contains(err.Error(), "clock") {
			t.Errorf("caller clock %s off: %v", c.off, err)
		}
	}
}

func TestCameraMetadataSparseEstimatedPose(t *testing.T) {
	for _, measured := range []bool{false, true} {
		for _, count := range []uint32{7, 8, 9, 10, 11, 12} {
			m := metadataFixture()
			if !measured {
				m.Intrinsics.Provenance = pb.CameraIntrinsics_PROVENANCE_ASSUMED
			}
			p := m.SitePoses[0]
			p.Method = pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION
			p.InlierCount = count
			rms := 1.0
			p.ReprojectionRmsPixels = &rms
			valid := count >= 12 || (!measured && count >= 8)
			if err := validateCameraMetadata(m); (err == nil) != valid {
				t.Fatalf("measured=%v count=%d valid=%v: %v", measured, count, valid, err)
			}
			p.ReprojectionRmsPixels = nil
			if err := validateCameraMetadata(m); err == nil {
				t.Fatal("accepted sparse pose without validation residual")
			}
		}
	}
}

func TestCameraMetadataRefusesANameTwoCamerasShare(t *testing.T) {
	// Calibration is keyed by the stable id and nothing else, so it describes
	// whichever camera that id means. A by-id name two connected cameras share
	// means neither: a lens measured on one twin must not be read back for, or
	// saved against, a name that may be answering for the other.
	store, err := OpenCameraMetadataStore(filepath.Join(t.TempDir(), "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := &CalibratedFrameService{metadata: store}
	ctx := context.Background()
	shared, port := "by-id:"+arducamByID, "by-path:"+twinPortA
	m := metadataFixture()
	m.StableId = shared

	// Calibrated while the camera was the only one of its model connected.
	svc.stableNames = func() map[string]stableNames {
		return map[string]stableNames{"/dev/video0": {byID: arducamByID, byPath: twinPortA}}
	}
	if _, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: shared, Metadata: m}); err != nil {
		t.Fatalf("a camera with no twin connected: %v", err)
	}

	// Then a second one with the same serial is plugged in.
	svc.stableNames = func() map[string]stableNames {
		return map[string]stableNames{
			"/dev/video0": {byPath: twinPortA, twin: "pair"},
			"/dev/video2": {byID: arducamByID, byPath: twinPortB, twin: "pair"},
		}
	}
	refused := func(what string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: code = %v, want FailedPrecondition (%v)", what, status.Code(err), err)
		}
		for _, want := range []string{port, "by-path:" + twinPortB} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal does not name %q: %v", what, want, err)
			}
		}
	}
	_, err = svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{shared}})
	refused("reading by the shared name", err)
	_, err = svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: shared, ExpectedRevision: 1, Metadata: m})
	refused("saving under the shared name", err)

	// Each twin is calibrated under the identity it is listed by.
	byPort := metadataFixture()
	byPort.StableId = port
	if _, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: port, Metadata: byPort}); err != nil {
		t.Fatalf("saving under the port: %v", err)
	}
	got, err := svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{port}})
	if err != nil || len(got.Cameras) != 1 {
		t.Fatalf("reading by the port: %v, %v", got, err)
	}

	// The old record is still listed, so it can be found, and still removable:
	// neither says which camera it belongs to.
	all, err := svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{})
	if err != nil || len(all.Cameras) != 2 {
		t.Fatalf("listing everything: %v, %v", all, err)
	}
	if _, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: shared, ExpectedRevision: 1}); err != nil {
		t.Fatalf("removing the record under the shared name: %v", err)
	}
}

func TestMountedLensAndMeasuredCalibration(t *testing.T) {
	ctx := context.Background()
	store, err := OpenCameraMetadataStore(filepath.Join(t.TempDir(), "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := &CalibratedFrameService{metadata: store}
	id := metadataFixture().StableId
	video := &sensorlinkpb.VideoFormat{Width: 2048, Height: 1536, Codec: sensorlinkpb.VideoFormat_MJPEG}
	list := func() []*pb.CameraMetadata {
		res, err := svc.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{id}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Cameras
	}
	svc.MountSensorLens(id, video)()
	if len(list()) != 0 {
		t.Fatal("older firmware should have no lens hint")
	}
	video.NominalHorizontalFovDeg = 85
	release := svc.MountSensorLens(id, video)
	replacement := svc.MountSensorLens(id, video)
	release()
	records := list()
	if len(records) != 1 {
		t.Fatalf("got %d camera records", len(records))
	}
	hint := records[0]
	k := hint.GetIntrinsics()
	if hint.Revision != 0 || hint.CaptureMode != "H.264 2048x1536" || len(hint.SitePoses) != 0 ||
		k.Provenance != pb.CameraIntrinsics_PROVENANCE_ASSUMED || k.Cx != 1024 || k.Cy != 768 ||
		math.Abs(2*math.Atan(1024/float64(k.Fx))*180/math.Pi-85) > 0.001 {
		t.Fatalf("unexpected nominal profile: %v", hint)
	}
	replacement()
	if len(list()) != 0 {
		t.Fatal("disconnected source still advertises a lens")
	}
	defer svc.MountSensorLens(id, video)()
	old := metadataFixture()
	old.Intrinsics.Provenance = pb.CameraIntrinsics_PROVENANCE_ASSUMED
	reported := old.SitePoses[0]
	localized := proto.Clone(reported).(*pb.SiteCameraPose)
	localized.ModelRevision = "af2d6d4e-8ace-46ac-aaf2-98a9e93f1ff5"
	localized.Method = pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION
	localized.Provenance = "test visual localization"
	localized.ReprojectionRmsPixels = proto.Float64(1)
	localized.InlierCount = 8
	old.SitePoses = append(old.SitePoses, localized)
	if _, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: id, Metadata: old}); err != nil {
		t.Fatal(err)
	}
	got := list()
	if len(got) != 1 || got[0].Revision != 1 || got[0].CaptureMode != hint.CaptureMode || !proto.Equal(got[0].Intrinsics, hint.Intrinsics) {
		t.Fatalf("reused old capture mode: %v", got)
	}
	if poses := got[0].SitePoses; len(poses) != 1 || !proto.Equal(poses[0], reported) {
		t.Fatalf("expected only the reported pose, got %v", poses)
	}
	measured := metadataFixture()
	measured.CaptureMode = "H264 640x480"
	_, err = svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: id, ExpectedRevision: 1, Metadata: measured})
	if err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != 1 || got[0].Revision != 2 || !proto.Equal(got[0].Intrinsics, hint.Intrinsics) {
		t.Fatalf("missing active-mode estimate: %v", got)
	}
	if _, err := svc.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: id, ExpectedRevision: 2, Metadata: old}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("estimated lens could replace saved measurement: %v", err)
	}
	video.Width, video.Height = 640, 480
	defer svc.MountSensorLens(id, video)()
	if got := list(); len(got) != 1 || got[0].Revision != 2 || !proto.Equal(got[0].Intrinsics, measured.Intrinsics) {
		t.Fatalf("lost measured calibration: %v", got)
	}
}
