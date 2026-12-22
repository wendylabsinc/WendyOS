package camera

import (
	"context"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"slices"
	"strings"
	"time"
)

// Metadata lists the stored calibrations. Gateways without metadata return an empty list.
func Metadata(ctx context.Context, client pb.WendyCalibratedFrameServiceClient) ([]*pb.CameraMetadata, error) {
	response, err := client.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{})
	// Older gateways still provide video. They have no metadata, not a default FOV.
	if status.Code(err) == codes.Unimplemented {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return response.GetCameras(), nil
}

// SaveAlignment updates one model pose, retaining compatible poses for other
// models. expected is the revision read before computing the alignment.
func SaveAlignment(ctx context.Context, client pb.WendyCalibratedFrameServiceClient, input *pb.CameraMetadata, expected uint64) error {
	return saveCalibration(ctx, client, input, expected, true)
}

// SaveLens updates measured intrinsics without submitting a model pose.
func SaveLens(ctx context.Context, client pb.WendyCalibratedFrameServiceClient, input *pb.CameraMetadata, expected uint64) error {
	return saveCalibration(ctx, client, input, expected, false)
}
func saveCalibration(ctx context.Context, client pb.WendyCalibratedFrameServiceClient, input *pb.CameraMetadata, expected uint64, poseRequired bool) error {
	if input == nil || input.Intrinsics == nil || input.StableId == "" || (poseRequired && (len(input.SitePoses) != 1 || input.SitePoses[0] == nil)) || (!poseRequired && len(input.SitePoses) != 0) {
		return status.Error(codes.InvalidArgument, "one measured camera alignment is required")
	}
	input = proto.Clone(input).(*pb.CameraMetadata)
	response, err := client.ListCameraMetadata(ctx, &pb.ListCameraMetadataRequest{StableIds: []string{input.StableId}})
	if err != nil {
		return err
	}
	var current *pb.CameraMetadata
	for _, record := range response.GetCameras() {
		if record.GetStableId() == input.StableId {
			if current != nil {
				return status.Error(codes.FailedPrecondition, "Ambiguous camera metadata")
			}
			current = record
		}
	}
	if current.GetRevision() != expected {
		return status.Error(codes.Aborted, "Camera calibration changed. Run alignment again before saving.")
	}
	if current != nil {
		if current.GetIntrinsics().GetProvenance() == pb.CameraIntrinsics_PROVENANCE_MEASURED && input.Intrinsics.Provenance == pb.CameraIntrinsics_PROVENANCE_ASSUMED {
			return status.Error(codes.FailedPrecondition, "A measured lens is available. Use calibrated alignment instead of replacing it with an estimate.")
		}
		sameLens := proto.Equal(current.Intrinsics, input.Intrinsics) && current.DistortionModel == input.DistortionModel && slices.Equal(current.Distortion, input.Distortion) && current.CaptureMode == input.CaptureMode
		if sameLens {
			input.CalibratedAtUnixMs = current.CalibratedAtUnixMs
		}
		for _, pose := range current.SitePoses {
			if (sameLens || pose.GetMethod() == pb.SiteCameraPose_METHOD_REPORTED) && pose != nil && pose.ValidUntilUnixMs > time.Now().UnixMilli() && (!poseRequired || !strings.EqualFold(pose.ModelRevision, input.SitePoses[0].ModelRevision)) {
				input.SitePoses = append(input.SitePoses, pose)
			}
		}
	}
	_, err = client.SetCameraMetadata(ctx, &pb.SetCameraMetadataRequest{StableId: input.StableId, ExpectedRevision: expected, Metadata: input})
	return err
}
