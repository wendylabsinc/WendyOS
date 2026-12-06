package twin

import (
	"math"
	"testing"
	"time"

	oldpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func targetCamera() cameraTargetView {
	return cameraTargetView{width: 640, height: 480, record: &pb.CameraMetadata{Intrinsics: &pb.CameraIntrinsics{Fx: 500, Fy: 500, Cx: 320, Cy: 240, Width: 640, Height: 480, Provenance: pb.CameraIntrinsics_PROVENANCE_MEASURED}, DistortionModel: "none", SitePoses: []*pb.SiteCameraPose{{ModelRevision: "room", Position: []float64{1, 2, 3}, Rotation: []float64{math.Sqrt(.5), 0, 0, math.Sqrt(.5)}, Method: pb.SiteCameraPose_METHOD_VISUAL_LOCALIZATION, ValidUntilUnixMs: time.Now().Add(time.Hour).UnixMilli()}}}}
}
func TestCameraTargetUsesMeasuredFloorAndPose(t *testing.T) {
	view := targetCamera()
	origin, ray, err := cameraFloorRay(view, 320, 240, "room")
	if err != nil {
		t.Fatal(err)
	}
	point, err := intersectMeasuredFloor(origin, ray, []Point{{X: 1, Y: 0, Z: 3}})
	if err != nil || math.Abs(point.X-1) > .0001 || math.Abs(point.Z-3) > .0001 {
		t.Fatal(point, err)
	}
	if _, err = intersectMeasuredFloor(origin, ray, nil); err == nil {
		t.Fatal("unmeasured floor accepted")
	}
	if _, err = intersectMeasuredFloor(origin, [3]float64{0, 0, 1}, []Point{{}}); err == nil {
		t.Fatal("horizon accepted")
	}
	for _, fault := range []string{"revision", "expired", "reported", "assumed", "bounds", "size", "rotation", "distortion"} {
		t.Run(fault, func(t *testing.T) {
			view := targetCamera()
			u := 320.
			revision := "room"
			switch fault {
			case "revision":
				revision = "other"
			case "expired":
				view.record.SitePoses[0].ValidUntilUnixMs = 1
			case "reported":
				view.record.SitePoses[0].Method = pb.SiteCameraPose_METHOD_REPORTED
			case "assumed":
				view.record.Intrinsics.Provenance = pb.CameraIntrinsics_PROVENANCE_ASSUMED
			case "bounds":
				u = 640
			case "size":
				view.width = 1280
			case "rotation":
				view.record.SitePoses[0].Rotation[0] = 4
			case "distortion":
				view.record.DistortionModel = "unknown"
			}
			if _, _, err := cameraFloorRay(view, u, 240, revision); err == nil {
				t.Fatal("invalid camera accepted")
			}
		})
	}
}
func TestCameraTargetUndistortsPixels(t *testing.T) {
	view := targetCamera()
	view.record.DistortionModel = "brown_conrady"
	view.record.Distortion = []float64{.1, 0, 0, 0, 0}
	x, y := .2, .1
	radial := 1 + .1*(x*x+y*y)
	_, ray, err := cameraFloorRay(view, 320+500*x*radial, 240+500*y*radial, "room")
	if err != nil || math.Abs(ray[0]-x) > 1e-6 || math.Abs(ray[2]-y) > 1e-6 {
		t.Fatal(ray, err)
	}
}
func TestCameraJPEGRejectsBadPayloads(t *testing.T) {
	f := &pb.CalibratedFrame{Colour: []byte{255, 0, 0, 0, 255, 0}, ColourFormat: &oldpb.RawFormat{Width: 2, Height: 1, Fourcc: "RGB3", BytesPerLine: 6}}
	if data, err := cameraJPEG(f); err != nil || len(data) == 0 {
		t.Fatal(err)
	}
	f.Colour = f.Colour[:5]
	if _, err := cameraJPEG(f); err == nil {
		t.Fatal("short frame accepted")
	}
}
