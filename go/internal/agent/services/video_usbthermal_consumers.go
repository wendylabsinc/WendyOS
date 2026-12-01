package services

import (
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// USB camera sources name the physical port, never a transient V4L2 number.
// Numeric IDs remain accepted by the video RPCs for older clients.
func isCameraSourceID(sourceID string) bool {
	if _, ok := cameraDeviceID(sourceID); ok {
		return true
	}
	return strings.HasPrefix(sourceID, usbThermalHubKeyPrefix) && strings.TrimPrefix(sourceID, usbThermalHubKeyPrefix) != ""
}

func (s *VideoService) cameraSourceDeviceID(sourceID string) (uint32, bool) {
	if stableID, ok := strings.CutPrefix(sourceID, usbThermalHubKeyPrefix); ok {
		return s.resolveUSBThermalStableID(stableID)
	}
	return cameraDeviceID(sourceID)
}

// cameraConsumerKey selects the encoded producer used by viewing, episodes and
// model input. The USB manager remains the single owner of the actual camera.
func (s *VideoService) cameraConsumerKey(src videoSource, devID uint32) (string, error) {
	if src.kind != sourceUSBThermal {
		return src.key, nil
	}
	stableID := strings.TrimPrefix(src.key, usbThermalHubKeyPrefix)
	cam, ok := s.usbThermalInProcessCamera(stableID)
	if !ok {
		return "", status.Error(codes.Unavailable, fmt.Sprintf("camera %s has no encoded preview", src.key))
	}
	return cam.key, nil
}

// resolveCameraSource keeps a named USB source on its backend across numeric
// ID reassignment. The number is only a legacy request field, never identity.
func (s *VideoService) resolveCameraSource(sourceID string) (uint32, videoSource, error) {
	if stableID, ok := strings.CutPrefix(sourceID, usbThermalHubKeyPrefix); ok {
		listing, found := s.usbThermalListing(stableID)
		if !found {
			return 0, videoSource{}, status.Errorf(codes.NotFound, "camera %s is disconnected", sourceID)
		}
		return listing.ID, videoSource{kind: sourceUSBThermal, key: usbThermalHubKeyPrefix + listing.StableID}, nil
	}
	id, ok := cameraDeviceID(sourceID)
	if !ok {
		return 0, videoSource{}, status.Errorf(codes.NotFound, "source %q is not a camera", sourceID)
	}
	src, err := s.resolveSource(id)
	return id, src, err
}
