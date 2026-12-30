package thermal

import pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

// StreamRequest returns a raw video request and the corresponding thermal
// profile for a listed camera. Both are nil if the camera is not recognized
// as thermal. The caller can override adaptive delivery before opening the
// stream.
func StreamRequest(device *pb.VideoDevice) (*pb.StreamVideoRequest, *pb.ThermalCamera) {
	profile := CameraProfile(device)
	if profile == nil {
		return nil, nil
	}
	req := &pb.StreamVideoRequest{
		DeviceId:          device.GetId(),
		StableId:          device.GetStableId(),
		Codec:             pb.VideoCodec_VIDEO_CODEC_RAW,
		AdaptiveFramerate: true,
	}
	// Agents advertising thermal capabilities choose the capture mode. Leaving
	// dimensions unset lets this subscription share an existing capture. Older
	// agents need the explicit mode for adapters such as the TC001.
	if device.GetThermal() == nil {
		req.Width, req.Height = profile.GetCaptureWidth(), profile.GetCaptureHeight()
	}
	return req, profile
}
