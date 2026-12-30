package backend

import (
	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (b *Backend) CameraMetadata(session uint64) ([]*pb.CameraMetadata, error) {
	ctx, done := b.begin()
	defer done()
	if err := b.validSession(session); err != nil {
		return nil, err
	}
	if b.lite != nil {
		return nil, nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	if conn.CalibratedFrameService == nil {
		return nil, nil
	}
	return camera.Metadata(ctx, conn.CalibratedFrameService)
}

// SaveCameraAlignment preserves other model poses and uses the revision read
// before solving. A concurrent calibration must never be silently overwritten.
func (b *Backend) SaveCameraAlignment(session uint64, input *pb.CameraMetadata, expected uint64) error {
	return b.saveCameraCalibration(session, input, expected, true)
}
func (b *Backend) SaveCameraLens(session uint64, input *pb.CameraMetadata, expected uint64) error {
	return b.saveCameraCalibration(session, input, expected, false)
}
func (b *Backend) saveCameraCalibration(session uint64, input *pb.CameraMetadata, expected uint64, poseRequired bool) error {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	if conn.CalibratedFrameService == nil {
		return status.Error(codes.Unimplemented, "Update the gateway to save camera calibration")
	}
	if poseRequired {
		return camera.SaveAlignment(ctx, conn.CalibratedFrameService, input, expected)
	}
	return camera.SaveLens(ctx, conn.CalibratedFrameService, input, expected)
}
